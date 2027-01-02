"""Native checkpoint session worktree tracking and path decoding."""

import contextlib
import hashlib
import json
import os
import re
import tempfile
import time
from pathlib import Path

from common_gitenv import clean_env
from common_process import run_bounded

# One `git rev-parse` per checkout identity: two absolute paths, answered from local metadata.
# Both calls run inside a native hook's budget (see HookBudget), so each is capped low and
# stopped with a short grace: nothing they start holds a lock that needs time to release.
SESSION_GIT_TIMEOUT = 2
SESSION_GIT_GRACE = 0.5
SESSION_GIT_OUTPUT = 16 * 1024


def resolved_relative_to(path, root):
    """Return ``path`` relative to ``root``, resolving both to their real filesystem form first.

    macOS presents ``/var`` and ``/tmp`` as symlinks to ``/private/var`` and ``/private/tmp``;
    Python's own ``tempfile`` module, ``go list``'s reported package directories, and a test
    fixture's own temp root each pick a side of that symlink independently. Comparing one
    resolved operand against one unresolved operand with ``Path.relative_to`` then raises
    ``ValueError`` for two paths that name the same directory. Every subpath/containment check
    in this package shares this one resolution instead of each call site deciding for itself
    whether to call ``Path.resolve()`` -- mirrors the Go-side collapse onto
    ``internal/util.ResolveExistingPath`` (#282, #135); a caller that needs a custom error
    message catches the ``ValueError`` this raises (identical to ``Path.relative_to``).
    """
    return Path(path).resolve().relative_to(Path(root).resolve())


def paths(raw):
    """Decode nonempty filesystem paths from NUL-separated Git output."""
    return [os.fsdecode(item) for item in raw.split(b"\0") if item]


# Shared native checkpoint session records: Python adapters and the Go hook caller.
SESSION_ENV = "PRAETOR_CHECKPOINT_SESSION"
SESSION_INPUT_LIMIT = 1024 * 1024
MAX_WORKTREES = 1024
MAX_CHECKPOINT_ACTIONS = 16
MAX_ACTION_LENGTH = 1024
# Without process groups each stop starts taskkill.exe, which needs longer than a signal. A
# shorter limit would end the killer and leave the grandchildren running.
CHECKPOINT_GRACE = 0.05 if hasattr(os, "killpg") else 0.5
MAX_RECORD_BYTES = 512 * 1024
PENDING_PREFIX = "pending-"
PROBE_PREFIX = "probe-"
LIST_ATTEMPTS = 20
LIST_PAUSE = 0.025


def extract_session_id(payload):
    """Read session ID from agent payload without guessing."""
    if not isinstance(payload, dict):
        return None
    session_id = payload.get("session_id")
    if isinstance(session_id, str) and session_id.strip():
        return session_id.strip()
    conv_id = payload.get("conversationId")
    if isinstance(conv_id, str) and conv_id.strip():
        return conv_id.strip()
    return None


def session_hash_for(session_id):
    """Return first 16 hex chars of SHA256 of session ID. Never store raw ID."""
    return hashlib.sha256(session_id.encode("utf-8")).hexdigest()[:16]


def _git_common_dir(root, budget, *, cap=SESSION_GIT_TIMEOUT):
    """Resolve repository common Git directory."""
    raw = run_bounded(
        ["git", "rev-parse", "--path-format=absolute", "--git-common-dir"],
        cwd=root,
        env=clean_env(),
        timeout=budget.timeout(cap),
        max_output=SESSION_GIT_OUTPUT,
        grace=CHECKPOINT_GRACE,
    )
    budget.timeout(cap)
    return Path(raw.decode().strip()).resolve()


def _record_worktree_field(entry, field):
    """Record one porcelain line."""
    key, sep, val = field.partition(" ")
    if sep and key == "worktree":
        entry["path"] = val
    elif sep and key in {"HEAD", "branch"}:
        entry[key] = val
    elif key in {"bare", "prunable", "detached"}:
        entry[key] = True


class WorktreeListing(list):
    """Bounded entries plus names beyond the judgement limit, within the same byte cap."""

    def __init__(self):
        """Keep overflow paths separate so they cannot silently count as checked."""
        super().__init__()
        self.unread = []

    def record(self, entry):
        """Retain the directory name even when the entry cannot be judged."""
        if len(self) < MAX_WORKTREES:
            self.append(entry)
        else:
            self.unread.append(entry)


def listed_worktrees(root, budget, *, cap=SESSION_GIT_TIMEOUT):
    """Read NUL-delimited worktrees within the caller's remaining time."""
    env = clean_env()
    env.pop("GIT_EXTERNAL_DIFF", None)
    env.pop("GIT_DIFF_OPTS", None)
    raw = run_bounded(
        ["git", "worktree", "list", "--porcelain", "-z"],
        cwd=root,
        env=env,
        timeout=budget.timeout(cap),
        max_output=SESSION_INPUT_LIMIT,
        grace=CHECKPOINT_GRACE,
    )
    entries, entry = WorktreeListing(), {}
    for part in (raw + b"\0").split(b"\0", SESSION_INPUT_LIMIT + 1):
        field = os.fsdecode(part)
        if field:
            _record_worktree_field(entry, field)
            continue
        if "path" in entry:
            entries.record(entry)
        entry = {}
    return entries


# Keep the original module entry point for callers using the session cap.
_listed_worktrees = listed_worktrees


MAX_EXTRACT_NODES = 256


def _extract_strings(data):
    """Extract string values iteratively from tool input under a scalar bound."""
    result = []
    stack = [data]
    for _ in range(MAX_EXTRACT_NODES):
        if not stack:
            break
        item = stack.pop()
        if isinstance(item, str):
            result.append(item)
        elif isinstance(item, dict):
            stack.extend(item.values())
        elif isinstance(item, (list, tuple)):
            stack.extend(item)
    return result


def _extract_tool_info(payload):
    """Extract tool name and tool input from payload."""
    tool_name = payload.get("tool_name")
    tool_input = payload.get("tool_input")
    if not tool_name and isinstance(payload.get("toolCall"), dict):
        call = payload["toolCall"]
        tool_name = call.get("name")
        tool_input = call.get("args")
    return str(tool_name or ""), tool_input


def _path_matches(resolved_path_str, text):
    """Compare literal paths in tool text after resolving both filesystem spellings."""
    # Keep quoted paths with spaces intact; also find absolute operands embedded
    # in shell commands or scripts. Never execute or expand the command text.
    pattern = r"""(?<![\w./\\-])(?:"[^"]+"|'[^']+'|(?:[A-Za-z]:[/\\]|/|\\\\)[^\s'";&|<>()]+)"""
    candidates = [
        text,
        *(match.group().strip("\"'") for match in re.finditer(pattern, text)),
    ]
    for candidate in candidates:
        if not Path(candidate).is_absolute():
            continue
        try:
            resolved_relative_to(candidate, resolved_path_str)
            return True
        except (OSError, RuntimeError, ValueError):
            continue
    return False


def _is_worktree_touched(resolved, tool_name, tool_input, strings):
    """Whether worktree was touched by tool invocation."""
    if tool_name == "EnterWorktree" and isinstance(tool_input, dict):
        target = tool_input.get("name") or tool_input.get("path")
        if isinstance(target, str) and target.strip() in (resolved.name, str(resolved)):
            return True
    path_str = str(resolved)
    return any(_path_matches(path_str, s) for s in strings)


def _read_session_record(record_file):
    """No record means no tools. A failed read or another content means unknown."""
    try:
        stream = record_file.open("rb")
    except FileNotFoundError:
        return None if record_file.is_symlink() else set()
    except OSError:
        return None
    try:
        with stream:
            raw = stream.read(MAX_RECORD_BYTES + 1)
        if len(raw) > MAX_RECORD_BYTES:
            return None
        data = json.loads(raw)
        if isinstance(data, list) and all(isinstance(p, str) for p in data):
            return {str(Path(p).resolve()) for p in data}
    except (OSError, ValueError, RuntimeError):
        return None
    return None


def _write_session_json(sessions_dir, target, value):
    """Atomically write one bounded JSON value below the session records."""
    target.parent.mkdir(parents=True, exist_ok=True)
    payload = json.dumps(value).encode("utf-8")
    if len(payload) > MAX_RECORD_BYTES:
        raise ValueError("checkpoint session record exceeds byte bound")
    tmp = None
    try:
        with tempfile.NamedTemporaryFile(dir=sessions_dir, delete=False) as handle:
            tmp = Path(handle.name)
            handle.write(payload)
        os.replace(tmp, target)
        tmp = None
    finally:
        if tmp is not None:
            # Best-effort cleanup must preserve the original atomic-write failure.
            with contextlib.suppress(OSError):
                tmp.unlink(missing_ok=True)


def _write_session_record(sessions_dir, record_file, paths):
    """Atomically write sorted bounded worktree paths to session record."""
    _write_session_json(sessions_dir, record_file, sorted(paths)[:MAX_WORKTREES])


def _marks_of(record_file):
    """The folder beside the record: a file per owned worktree and per unfinished observation."""
    return record_file.with_suffix(".d")


def _marked_path(marker):
    """The worktree one marker names. OSError or ValueError when it cannot be read."""
    with marker.open("rb") as stream:
        raw = stream.read(MAX_RECORD_BYTES + 1)
    path = json.loads(raw) if len(raw) <= MAX_RECORD_BYTES else None
    if not isinstance(path, str):
        raise ValueError(f"{marker.name}: the marker names no worktree")
    return path


def _mark_worktrees(sessions_dir, record_file, paths):
    """Name each worktree in a file of its own.

    Tool calls of one session can end together. Two recorders that rewrite one shared list
    lose what the other has added. A marker has one possible content, so it needs no lock.
    """
    for path in sorted(paths):
        name = hashlib.sha256(path.encode("utf-8", "surrogateescape")).hexdigest()[:32]
        marker = _marks_of(record_file) / f"{name}.json"
        try:
            if _marked_path(marker) == path:
                continue
        except (OSError, ValueError):
            pass  # Absent or damaged: the write below replaces it.
        try:
            _write_session_json(sessions_dir, marker, path)
        except PermissionError:
            # Windows replaces no file that another recorder has just written and still reads.
            if _marked_path(marker) != path:
                raise


def _records_writable(marks):
    """Whether a recorder can name itself in marks, or in the nearest folder that is there.

    One that cannot leaves no trace, and its session would read as one that owns nothing. A link
    is there even when its target is not. The file is tried once: tempfile repeats a refused one
    for as long as the hook may run on Windows.
    """
    chain = (marks, *marks.parents)
    folder = next((path for path in chain if path.is_symlink() or path.exists()), marks)
    probe = folder / f"{PROBE_PREFIX}{os.getpid()}-{time.monotonic_ns()}"
    try:
        os.close(os.open(probe, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600))
    except OSError:
        return False
    with contextlib.suppress(OSError):
        probe.unlink()  # One that stays is not read as a mark.
    return True


def session_worktrees(record_file):
    """The worktrees a session owns; None for an unfinished observation or an unreadable file.

    Without a list None as well while the records cannot be written, since a recorder that could
    not start left no trace. A list that is there is read from a read-only store too.
    """
    paths, marks = _read_session_record(record_file), _marks_of(record_file)
    if paths is None or not (record_file.exists() or _records_writable(marks)):
        return None
    try:
        with os.scandir(marks) as entries:
            bound = range(MAX_WORKTREES + 1)
            read = (e.name for e in entries if not e.name.startswith(PROBE_PREFIX))
            names = [name for _, name in zip(bound, read, strict=False)]
        if len(names) > MAX_WORKTREES or any(
            name.startswith(PENDING_PREFIX) for name in names
        ):
            return None
        return paths | {
            str(Path(_marked_path(marks / name)).resolve()) for name in names
        }
    except FileNotFoundError:
        return None if marks.is_symlink() or marks.exists() else paths
    except (OSError, ValueError, RuntimeError):
        return None


def _touched_paths(payload, root, budget):
    """Only a complete tool listing can establish a session's ownership."""
    tool_name, tool_input = _extract_tool_info(payload)
    strings = _extract_strings(tool_input)
    worktrees = listed_worktrees(root, budget)
    touched = set()
    # The limit bounds what a stop judges, not what a call records. The listing is complete up
    # to its byte bound, and a call that gave up at the limit left a gap no later call can close.
    for entry in (*worktrees, *worktrees.unread):
        budget.timeout(SESSION_GIT_TIMEOUT)
        try:
            resolved = Path(entry["path"]).resolve(strict=True)
        except (OSError, RuntimeError):
            continue
        if resolved == root:
            continue
        if _is_worktree_touched(resolved, tool_name, tool_input, strings):
            touched.add(str(resolved))
    budget.timeout(SESSION_GIT_TIMEOUT)
    return touched


def _list_marked_worktrees(sessions_dir, record_file, touched):
    """Carry the marked worktrees into the list that an earlier checkpoint.py reads.

    A checkout of an older commit shares these records. The markers decide; two recorders
    can still overwrite each other here, and a list nobody could read stays as it is.
    """
    listed = _read_session_record(record_file)
    if listed is None:
        return
    wanted = listed | touched
    markers = _marks_of(record_file).glob("*.json")
    for _, marker in zip(range(MAX_WORKTREES), markers, strict=False):
        with contextlib.suppress(OSError, ValueError):
            wanted.add(_marked_path(marker))
    if wanted == listed and record_file.exists():
        return
    # Windows refuses to replace a list that another process reads at this moment. One that stays
    # refused fails the caller. The markers still name every worktree, so this checkout loses
    # nothing; an earlier checkpoint.py gets no session until the list is written again.
    for attempt in range(LIST_ATTEMPTS):
        try:
            return _write_session_record(sessions_dir, record_file, wanted)
        except PermissionError:
            if attempt + 1 == LIST_ATTEMPTS:
                raise
            time.sleep(LIST_PAUSE)


def record_tool_worktrees(payload, root, budget):
    """Record touched paths. An observation that does not end leaves the history unknown."""
    session_id = extract_session_id(payload)
    if not session_id or not _extract_tool_info(payload)[1]:
        return
    session_hash = session_hash_for(session_id)
    common_dir = _git_common_dir(root, budget)
    sessions_dir = common_dir / "praetor-checkpoint" / "sessions"
    record_file = sessions_dir / f"{session_hash}.json"
    marks = _marks_of(record_file)
    marks.mkdir(parents=True, exist_ok=True)
    # A killed recorder cannot run an exception handler. Each one names itself before listing,
    # and removes only its own name, once every worktree it found has its marker and it writes no
    # list any more. Two recorders can overwrite each other's list, so a stop takes the list for
    # complete only while nobody writes it. A list that could not be written leaves no gap: it is
    # a copy of the markers.
    handle, pending = tempfile.mkstemp(prefix=PENDING_PREFIX, dir=marks)
    os.close(handle)
    touched = _touched_paths(payload, root, budget)
    _mark_worktrees(sessions_dir, record_file, touched)
    try:
        _list_marked_worktrees(sessions_dir, record_file, touched)
    finally:
        Path(pending).unlink()


def list_for_other_checkout(root, session_hash, budget):
    """Whether the list alone names every worktree the session owns; False withholds the session.

    An earlier checkpoint.py reads no markers and takes the list for all the session owns. A stop
    never replaces a list: an earlier recorder rewrites it without a marker, so what it adds
    between a read and a replace here would be lost without trace. A session that owns nothing
    gets an empty list where none is, since the earlier evaluator reads a missing one as unknown.
    """
    sessions_dir = _git_common_dir(root, budget) / "praetor-checkpoint" / "sessions"
    record_file = sessions_dir / f"{session_hash}.json"
    owned = session_worktrees(record_file)
    if owned is None:
        return False
    if not owned:
        sessions_dir.mkdir(parents=True, exist_ok=True)
        # Exclusive: a list that is there, or that a recorder writes meanwhile, stays as it is.
        with (
            contextlib.suppress(FileExistsError),
            record_file.open("x", encoding="utf-8") as stream,
        ):
            json.dump([], stream)
    listed = _read_session_record(record_file)
    return listed is not None and owned <= listed


def prepare_checkpoint_session(payload, root, budget, stopping):
    """Prepare one shared ownership record and return its hashed identity."""
    session_id = extract_session_id(payload)
    if not session_id:
        return ""
    if not stopping:
        record_tool_worktrees(payload, root, budget)
    return session_hash_for(session_id)
