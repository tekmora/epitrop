"""Public worktree diffing, OPEN ledger matching, and candidate discovery."""

import os
import re
import time
from pathlib import Path

import common
from checkpoint_base import (
    MAX_PATHS,
    OPEN_ITEMS_LIMIT,
    WORKTREE_ACTIVITY_WINDOW,
    WORKTREE_CHECK_BUDGET,
    WORKTREE_DIFF,
    CheckpointError,
    _branch,
    _git,
    _git_text,
    _paths,
    _resolve_ref,
    _rev_list_count,
    _step,
    _unmoved,
)

try:
    import ctypes
except ModuleNotFoundError:
    # Minimal Python lacks ctypes. Only Windows reads a command line through it.
    ctypes = None


def _public(path):
    """Report whether a path belongs to the public checkpoint batch."""
    return path not in (
        ".standards-receipt.json",
        ".workingdir",
    ) and not path.startswith(".workingdir/")


NAME_ONLY = ("--name-only", "-z", "--no-renames")


def _diff_names(root, *options, **limits):
    """Read changed paths with external diff and text conversion disabled."""
    return _paths(_git(root, "diff", *WORKTREE_DIFF, *options, **limits))


def _worktree(root, budget=None):
    """Collect tracked and untracked public worktree changes."""
    limits = {"budget": budget}
    tracked = _diff_names(root, *NAME_ONLY, "--", **limits)
    untracked = _paths(
        _git(root, "ls-files", "--others", "--exclude-standard", "-z", "--", **limits)
    )
    staged = _diff_names(root, "--cached", *NAME_ONLY, "--", **limits)
    private_writes = _diff_names(
        root, "--cached", *NAME_ONLY, "--diff-filter=ACMRTUXB", "--", **limits
    )
    conflicts = _paths(_git(root, "ls-files", "-u", "-z", **limits))
    public = {name for name in tracked | staged | untracked if _public(name)}
    if len(public) > MAX_PATHS:
        raise CheckpointError(f"changed public path count exceeds {MAX_PATHS}")
    if any(
        name == ".workingdir" or name.startswith(".workingdir/")
        for name in private_writes
    ):
        raise CheckpointError("private .workingdir content is staged")
    if conflicts:
        raise CheckpointError("unresolved merge conflict in worktree")
    return public


def _gitdir(path, common_dir):
    """Resolve a worktree's admin directory from its .git directory or pointer file."""
    marker = path / ".git"
    try:
        if marker.is_dir():
            return marker.resolve()
        raw = marker.read_text(encoding="utf-8", errors="strict")
    except (OSError, UnicodeError):
        return common_dir if path.resolve() == Path(common_dir).parent else None
    if len(raw) > 4096 or not raw.startswith("gitdir: "):
        return None
    target = Path(raw[8:].strip())
    return (target if target.is_absolute() else marker.parent / target).resolve()


def _worktree_recent(path, common_dir):
    """Use admin-directory and selected state-file mtimes as bounded activity evidence."""
    directory = _gitdir(path, common_dir)
    if directory is None:
        return False
    candidates = (
        directory,
        directory / "HEAD",
        directory / "index",
        directory / "logs" / "HEAD",
    )
    newest = 0
    for candidate in candidates:
        try:
            newest = max(newest, candidate.stat().st_mtime)
        except OSError:
            continue
    age = time.time() - newest
    return newest > 0 and 0 <= age <= WORKTREE_ACTIVITY_WINDOW


# Characters that continue a name, a dot aside: a branch may hold "/", a directory name may not,
# and a whole path is bounded by white space. A dot continues a name only when a name character
# follows it, so a name that ends a sentence still counts. OPEN.md holds a name when nothing on
# either side continues it: "branch=feat/x" and ".../worktrees/x." name the worktree, while
# "feat/x2", "old-x" and "x.old" do not.
BRANCH_NAME_CHARS = "A-Za-z0-9_/-"
DIRECTORY_NAME_CHARS = "A-Za-z0-9_-"


def _name_tokens(chars):
    """Match complete names, including internal dots, in the bounded ledger."""
    return re.compile(rf"(?<![.{chars}])[{chars}]+(?:\.[{chars}]+)*")


NAME_SPECS = {
    "branches": (_name_tokens(BRANCH_NAME_CHARS), BRANCH_NAME_CHARS),
    "directories": (_name_tokens(DIRECTORY_NAME_CHARS), DIRECTORY_NAME_CHARS),
}


def _held_paths(open_text):
    """Collect whitespace-bounded words and sentence-dot stems from OPEN.md."""
    paths = set()
    for word in open_text.split():
        paths.add(word)
        stem = word.removesuffix(".")
        if stem:
            paths.add(stem)
    return paths


def _open_worktrees(open_text):
    """Scan bounded OPEN.md text once for held branch, directory, and path tokens."""
    names = {"paths": _held_paths(open_text), "text": open_text}
    for key, (pattern, _) in NAME_SPECS.items():
        names[key] = {match.group() for match in pattern.finditer(open_text)}
    return names


def _held_name(open_names, key, name):
    """Whether OPEN.md holds name with no name or dot-name character around it."""
    if not name:
        return False
    tokens, chars = NAME_SPECS[key]
    if tokens.fullmatch(name):
        return name in open_names[key]
    text = open_names["text"]
    if name not in text:
        return False
    pattern = f"(?<![.{chars}])" + re.escape(name) + f"(?![{chars}]|\\.[{chars}])"
    return re.search(pattern, text) is not None


def _held_path(open_names, path):
    """Whether OPEN.md holds path bounded by white space, sentence dot allowed."""
    if not path:
        return False
    if not any(char.isspace() for char in path):
        return path in open_names["paths"]
    text = open_names["text"]
    if path not in text:
        return False
    pattern = r"(?<!\S)" + re.escape(path) + r"(?![^\s.]|\.\S)"
    return re.search(pattern, text) is not None


def _named_worktree(open_names, entry):
    """Match branch, directory name, or whole path in precomputed OPEN.md sets."""
    branch = entry.get("branch", "").removeprefix("refs/heads/")
    directory = Path(entry["path"]).name
    return (
        _held_name(open_names, "branches", branch)
        or _held_name(open_names, "directories", directory)
        or _held_path(open_names, entry["path"])
    )


def _open_worktree_text(root):
    """Read only the bounded OPEN ledger; a missing ledger names no worktrees."""
    try:
        with (Path(root) / ".workingdir" / "OPEN.md").open("rb") as stream:
            raw = stream.read(OPEN_ITEMS_LIMIT + 1)
    except FileNotFoundError:
        return ""
    if len(raw) > OPEN_ITEMS_LIMIT:
        raise CheckpointError(".workingdir/OPEN.md exceeds 1 MiB")
    return raw.decode("utf-8", errors="replace")


def _worktree_base_ahead(path, cfg, budget):
    """Return whether this branch is pushed to its configured remote and ahead of base."""
    branch = _branch(path, budget=budget)
    if not branch:
        return False
    tracking = f"refs/remotes/{cfg['remote']}/"
    tip = _resolve_ref(path, tracking + branch, budget)
    if not tip:
        return False
    base = _resolve_ref(path, tracking + cfg["base"], budget)
    ahead = (
        bool(base)
        and _rev_list_count(path, tip, budget=budget) == 0
        and _rev_list_count(path, base, budget=budget) > 0
    )
    used = {tracking + branch: tip, tracking + cfg["base"]: base}
    if not _unmoved(path, used, budget):
        raise CheckpointError("a tracking ref moved during the worktree check")
    return ahead


GATE_SCRATCH_RE = re.compile(r"gate-([1-9][0-9]{0,9})-([0-9]{1,20})")
MAX_GATE_CMDLINE = 16 * 1024
# The command's two names: a gate started with `go run ./cmd/standardsctl` has the second.
GATE_PROGRAMS = ("praetorctl", "standardsctl")
# OpenProcess access right and NtQueryInformationProcess class for reading a command line.
PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
PROCESS_COMMAND_LINE = 60
# 1970 in the 100 ns steps since 1601 that Windows counts.
WINDOWS_UNIX_EPOCH = 116444736000000000
# How far the clock behind a process's start may lie from the one that named its worktree. Linux
# reckons a start from the time of boot, which moves when the clock is set. Windows keeps the start
# as it was, and gives the number of an ended process out again soon, so it has no slack.
GATE_START_SLACK_NS = 0 if os.name == "nt" else 2 * 10**9


def _gate_scratch_owner(resolved, worktree_paths=None):
    """Read pid and creation time from a gate path beneath a listed checkout, or beneath any."""
    for candidate in (resolved, *resolved.parents)[:256]:
        match = GATE_SCRATCH_RE.fullmatch(candidate.name)
        if match is None:
            continue
        parent = candidate.parent
        if (
            parent.name == "worktrees"
            and parent.parent.name == ".standards"
            and (worktree_paths is None or parent.parent.parent in worktree_paths)
        ):
            return int(match[1]), int(match[2])
    return None


def _gate_scratch_pid(resolved, worktree_paths=None):
    """Recognize a gate path and name the process that made it."""
    owner = _gate_scratch_owner(resolved, worktree_paths)
    return owner and owner[0]


def _proc_argv(pid):
    """Read a process's arguments from /proc; none when unreadable or over the bound."""
    try:
        with Path(f"/proc/{pid}/cmdline").open("rb") as stream:
            raw = stream.read(MAX_GATE_CMDLINE + 1)
    except OSError:
        return []
    if not raw or len(raw) > MAX_GATE_CMDLINE:
        return []
    return [os.fsdecode(word) for word in raw.rstrip(b"\0").split(b"\0")]


def _proc_start_ns(pid):
    """Read when a process started, in Unix nanoseconds, from /proc; 0 when unreadable."""
    try:
        with Path(f"/proc/{pid}/stat").open("rb") as stream:
            # The name in parentheses may hold spaces; the start is the 20th field after it.
            ticks = int(stream.read(MAX_GATE_CMDLINE).rpartition(b")")[2].split()[19])
        boot = time.time_ns() - time.clock_gettime_ns(time.CLOCK_BOOTTIME)
        return boot + ticks * 10**9 // os.sysconf("SC_CLK_TCK")
    except (AttributeError, IndexError, OSError, ValueError):
        return 0


def _read_windows_process(pid, read):
    """Give read a handle to a process Windows lets this user query; None without one."""
    if ctypes is None:
        return None
    kernel32 = ctypes.WinDLL("kernel32")
    kernel32.OpenProcess.restype = ctypes.c_void_p
    kernel32.CloseHandle.argtypes = (ctypes.c_void_p,)
    handle = kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid)
    if not handle:
        return None
    try:
        return read(handle)
    finally:
        kernel32.CloseHandle(handle)


def _windows_command_line(handle):
    """Read a process's command line from Windows, which has no /proc; empty when unreadable."""
    query = ctypes.WinDLL("ntdll").NtQueryInformationProcess
    query.argtypes = (
        ctypes.c_void_p,
        ctypes.c_int,
        ctypes.c_void_p,
        ctypes.c_ulong,
        ctypes.c_void_p,
    )
    # A UNICODE_STRING, whose first field is the text's length in bytes, then the text.
    header = 2 * ctypes.sizeof(ctypes.c_void_p)
    answer = ctypes.create_string_buffer(header + MAX_GATE_CMDLINE)
    if query(handle, PROCESS_COMMAND_LINE, answer, len(answer), None) != 0:
        return ""
    end = header + int.from_bytes(answer.raw[:2], "little")
    return answer.raw[header:end].decode("utf-16-le", "replace")


def _windows_start_ns(handle):
    """Read when a process started, in Unix nanoseconds, from Windows; 0 when unreadable."""
    times = ctypes.WinDLL("kernel32").GetProcessTimes
    times.argtypes = (ctypes.c_void_p,) * 5
    # Start, exit, kernel and user time, 64 bits each.
    values = [ctypes.c_ulonglong() for _ in range(4)]
    if not times(handle, *(ctypes.byref(value) for value in values)):
        return 0
    return (values[0].value - WINDOWS_UNIX_EPOCH) * 100


def _windows_argv(pid):
    """Split a process's command line as Windows itself does."""
    line = _read_windows_process(pid, _windows_command_line)
    if not line:
        return []
    split = ctypes.WinDLL("shell32").CommandLineToArgvW
    split.argtypes = (ctypes.c_wchar_p, ctypes.c_void_p)
    split.restype = ctypes.POINTER(ctypes.c_wchar_p)
    count = ctypes.c_int()
    words = split(line, ctypes.byref(count))
    if not words:
        return []
    try:
        return words[: count.value]
    finally:
        free = ctypes.WinDLL("kernel32").LocalFree
        free.argtypes = (ctypes.c_void_p,)
        free(words)


def _live_gate_pid(pid):
    """Require bounded command identity; a reused or unreadable PID fails closed."""
    argv = _windows_argv(pid) if os.name == "nt" else _proc_argv(pid)
    if len(argv) < 2 or argv[1] != "gate":
        return False
    program = Path(argv[0]).name
    if os.name == "nt":  # which finds a program whatever the case of its name
        program = program.lower()
    return program.removesuffix(".exe") in GATE_PROGRAMS


def _started_by(pid, moment):
    """Report whether a process already ran at a moment; an unknown start proves nothing."""
    if os.name == "nt":
        start = _read_windows_process(pid, _windows_start_ns) or 0
    else:
        start = _proc_start_ns(pid)
    return 0 < start <= moment + GATE_START_SLACK_NS


def _is_gate_scratch(resolved, worktree_paths):
    """Only a scratch checkout whose owning praetorctl gate is live can be skipped."""
    owner = _gate_scratch_owner(resolved, worktree_paths)
    if owner is None:
        return False
    pid, created = owner
    # A later gate can get the number of the one that left the worktree behind.
    return _live_gate_pid(pid) and _started_by(pid, created)


def _existing_worktree(entry):
    """Resolve only present checkout directories; broken paths remain unselected."""
    try:
        path = Path(entry.get("path", "")).resolve(strict=True)
        return path if path.is_dir() else None
    except (OSError, RuntimeError):
        return None


def _unfinished_candidate(entry, path, *, common_dir, open_names, owned, paths):
    """Keep dead gate owners independently of session ownership and recent activity."""
    if _is_gate_scratch(path, paths):
        return False
    pid = _gate_scratch_pid(path, paths)
    if pid is not None:
        entry["gate_reason"] = f"gate owner pid {pid} is not a live praetorctl gate run"
        return True
    if not _worktree_recent(path, common_dir) or (
        owned is not None and str(path) not in owned
    ):
        return False
    return not _named_worktree(open_names, entry)


def _resolve_worktrees(listed, budget):
    """Stop directory reads at the scan deadline, retaining the unvisited suffix."""
    entries = []
    for entry in listed:
        if time.monotonic() >= budget.expires:
            break
        entries.append((entry, _existing_worktree(entry)))
    return entries


def _is_other_checkout(entry, resolved, root_path):
    """Report whether a listed worktree is there, has files and is not this checkout."""
    if resolved is None or resolved == root_path:
        return False
    return not (entry.get("bare") or entry.get("prunable"))


def _recent_unnamed_worktrees(root, common_dir, open_names, budget, owned=None):
    """Select session worktrees, retaining abandoned gate scratch regardless of ownership."""
    _step("worktree listing")
    raw = _git(root, "rev-parse", "--show-toplevel")
    root_path = Path(_git_text("rev-parse", raw, path=True)).resolve()
    listed = common.listed_worktrees(root, budget, cap=WORKTREE_CHECK_BUDGET)
    _step("worktree activity")
    entries = _resolve_worktrees(listed, budget)
    paths = {path for _entry, path in entries if path is not None}
    candidates = []
    checked = 0
    for entry, resolved in entries:
        if time.monotonic() >= budget.expires:
            break
        checked += 1
        if not _is_other_checkout(entry, resolved, root_path):
            continue
        entry["path"] = str(resolved)
        entry["branch"] = entry.get("branch", "").removeprefix("refs/heads/")
        if _unfinished_candidate(
            entry,
            resolved,
            common_dir=common_dir,
            open_names=open_names,
            owned=owned,
            paths=paths,
        ):
            candidates.append((entry, resolved))
    judged = {str(path) for _entry, path in entries[:checked] if path is not None}
    left = _unread_checkouts(listed, checked, root_path)
    left = _possibly_owned(left, judged, owned)
    return candidates, [e["path"] for e in left if not _named_worktree(open_names, e)]


def _unread_checkouts(listed, checked, root_path):
    """The listed worktrees that no one looked at, without this checkout and those without files.

    The listing alone decides, for the time to read directories is over.
    """
    left = listed[checked:] + listed.unread
    return [e for e in left if _is_other_checkout(e, Path(e["path"]), root_path)]


def _possibly_owned(entries, judged, owned):
    """Drop unread worktrees that cannot be this session's; keep each gate scratch checkout.

    Their paths are not resolved, so a comparison with the record proves nothing. Once every
    owned worktree is among the judged ones, the rest belongs to other sessions. The name alone
    tells a gate checkout: Git can list the checkout above it by another path, as after a move.
    """
    if owned is None or not owned <= judged:
        return entries
    return [e for e in entries if _gate_scratch_pid(Path(e["path"])) is not None]


def _git_common_dir(root):
    """Resolve repository common Git directory."""
    raw = _git(
        root,
        "rev-parse",
        "--path-format=absolute",
        "--git-common-dir",
    )
    return Path(_git_text("rev-parse", raw, path=True)).resolve()
