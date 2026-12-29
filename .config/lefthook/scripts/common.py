"""Bounded process execution and isolated Git snapshots for local checks."""

import contextlib
import os
import shutil
import stat
import sys
import tempfile
import threading
import time
from pathlib import Path

from common_gitenv import (
    MAX_PROCESS_ENV_ENTRIES,
    TRANSIENT_GIT_CONFIG_KEYS,
    TRANSIENT_GIT_CONFIG_PREFIXES,
    clean_env,
    index_env,
)
from common_process import (
    KILL_REAP_TIMEOUT,
    KILL_TREE_TIMEOUT,
    MANAGED_PROCESS_ENV,
    PIPE_THREADS,
    READER_JOIN_TIMEOUT,
    STOP_GRACE,
    STOP_POLL,
    TASKKILL_NOT_FOUND,
    ProcessResult,
    git,
    run,
    run_bounded,
    stop_process_group,
)
from common_session import (
    CHECKPOINT_GRACE,
    LIST_ATTEMPTS,
    LIST_PAUSE,
    MAX_ACTION_LENGTH,
    MAX_CHECKPOINT_ACTIONS,
    MAX_EXTRACT_NODES,
    MAX_RECORD_BYTES,
    MAX_WORKTREES,
    PENDING_PREFIX,
    PROBE_PREFIX,
    SESSION_ENV,
    SESSION_GIT_GRACE,
    SESSION_GIT_OUTPUT,
    SESSION_GIT_TIMEOUT,
    SESSION_INPUT_LIMIT,
    WorktreeListing,
    _write_session_record,
    extract_session_id,
    list_for_other_checkout,
    listed_worktrees,
    paths,
    prepare_checkpoint_session,
    record_tool_worktrees,
    resolved_relative_to,
    session_hash_for,
    session_worktrees,
)
from common_tools import (
    LEFTHOOK,
    LEFTHOOK_MODULE,
    TOOL_RESTORES,
    HookError,
    missing_tool_line,
    require_tool,
)

__all__ = [
    "CHECKPOINT_GRACE",
    "GIT_FATAL",
    "KILL_REAP_TIMEOUT",
    "KILL_TREE_TIMEOUT",
    "LEFTHOOK",
    "LEFTHOOK_MODULE",
    "LIST_ATTEMPTS",
    "LIST_PAUSE",
    "MANAGED_PROCESS_ENV",
    "MAX_ACTION_LENGTH",
    "MAX_CHECKPOINT_ACTIONS",
    "MAX_EXTRACT_NODES",
    "MAX_PROCESS_ENV_ENTRIES",
    "MAX_RECORD_BYTES",
    "MAX_SNAPSHOT_REFS",
    "MAX_STALE_SNAPSHOTS",
    "MAX_WORKTREES",
    "PENDING_PREFIX",
    "PIPE_THREADS",
    "PROBE_PREFIX",
    "READER_JOIN_TIMEOUT",
    "SESSION_ENV",
    "SESSION_GIT_GRACE",
    "SESSION_GIT_OUTPUT",
    "SESSION_GIT_TIMEOUT",
    "SESSION_INPUT_LIMIT",
    "SNAPSHOT_CLONE",
    "SNAPSHOT_GIT_CONFIG",
    "SNAPSHOT_PREFIX",
    "SNAPSHOT_STALE_S",
    "STOP_GRACE",
    "STOP_POLL",
    "TASKKILL_NOT_FOUND",
    "TOOL_RESTORES",
    "TRANSIENT_GIT_CONFIG_KEYS",
    "TRANSIENT_GIT_CONFIG_PREFIXES",
    "HookBudget",
    "HookError",
    "ProcessResult",
    "WorktreeListing",
    "_write_session_record",
    "changed",
    "clean_env",
    "extract_session_id",
    "git",
    "index_env",
    "list_for_other_checkout",
    "listed_worktrees",
    "missing_tool_line",
    "paths",
    "prepare_checkpoint_session",
    "present_files",
    "record_tool_worktrees",
    "refuse_after",
    "require_tool",
    "resolved_relative_to",
    "run",
    "run_bounded",
    "session_hash_for",
    "session_root",
    "session_worktrees",
    "snapshot",
    "stop_process_group",
    "sweep_stale_snapshots",
    "unresolved_relative_to",
]

SNAPSHOT_GIT_CONFIG = ("-c", "core.autocrlf=false")
# A commit snapshot clones without checkout or hardlinks; the source keeps a remote name of
# its own so the adopter's origin can be restored under "origin".
SNAPSHOT_CLONE = (
    "git",
    "clone",
    "--quiet",
    "--no-hardlinks",
    "--no-checkout",
    "--origin",
    "praetor-snapshot",
)
# Git exits 128 from die(): no repository it can open from that directory.
GIT_FATAL = 128


def unresolved_relative_to(path, root):
    """Return absolute ``path`` relative to ``root``, preserving spellings below ``root``.

    ``resolved_relative_to`` follows all symlinks. Callers like checkpoint_scope.py need
    to see un-resolved paths within ``root`` to detect symlink traversals. But spelling
    matches fail above ``root`` off-Linux (macOS /var vs /private/var, Windows 8.3 names).
    Both broke when tests began sending absolute paths during due checkpoints (#461).

    We match ``root`` by filesystem identity (``os.path.samestat``) against the outermost
    ancestor of ``path`` that is that directory, returning the unresolved remainder.
    """
    candidate = Path(path)
    if not candidate.is_absolute():
        raise ValueError(f"{os.fspath(path)!r} is not an absolute path")
    if os.pardir in candidate.parts:
        raise ValueError(f"{os.fspath(path)!r} contains a parent traversal")
    try:
        target = os.stat(root)
    except OSError as err:
        raise ValueError(f"{os.fspath(root)!r} cannot be inspected") from err
    for ancestor in (*reversed(candidate.parents), candidate):
        try:
            found = os.path.samestat(os.stat(ancestor), target)
        except OSError:
            # A component that cannot be inspected is not ``root``: a file not written
            # yet, or one below a directory this user may not search. The walk goes on.
            continue
        if found:
            return candidate.relative_to(ancestor)
    raise ValueError(f"{os.fspath(path)!r} is not below {os.fspath(root)!r}")


class HookBudget:
    """One deadline every process a native hook starts takes its timeout from.

    A client cancels a command hook at its registered timeout and then lets the call through:
    Claude Code ("A timed-out command ... hook doesn't block the tool call", hooks reference,
    "Timeouts"), Gemini CLI (a timed-out hook resolves unsuccessful with no decision,
    ``HookRunner`` in packages/core/src/hooks/hookRunner.ts) and Codex (a timed-out run is an
    error, never ``should_block``, codex-rs/hooks/src/events/pre_tool_use.rs). Timeouts that
    each fit on their own can add up past that, so each step draws from one budget instead,
    and a step that finds it spent refuses rather than starting.
    """

    def __init__(self, seconds):
        """Set the monotonic deadline shared by this hook's commands."""
        self.expires = time.monotonic() + seconds

    def timeout(self, cap):
        """Seconds the next process may run: ``cap``, or what is left of the budget if less."""
        left = self.expires - time.monotonic()
        if left <= 0:
            raise HookError("native hook budget spent before the check could run")
        return min(cap, left)


def refuse_after(seconds, refuse):
    """Start a timer that ends this process with ``refuse()``'s exit code after ``seconds``.

    A budget bounds each process a hook starts, not every wait the hook makes: a child in
    uninterruptible sleep on a stalled file system outlives SIGKILL, and reaping it blocks, as
    can a ``stat`` of the session directory. The timer thread answers for the hook meanwhile
    and exits without unwinding the blocked thread, so a stalled host still fails closed.
    ``refuse`` returns None when the hook has already answered; the hook then exits itself.
    The caller cancels the timer once it has answered.
    """

    def expire():
        """Refuse the hook when its wall-clock watchdog expires."""
        code = refuse()
        if code is not None:
            os._exit(code)

    timer = threading.Timer(seconds, expire)
    timer.daemon = True
    timer.start()
    return timer


def _checkout_identity(directory, budget):
    """Return the resolved toplevel and Git common directory of the checkout holding a path.

    None when Git exits fatally there: the directory is in no repository Git can open.
    """
    raw = run_bounded(
        [
            "git",
            "rev-parse",
            "--path-format=absolute",
            "--show-toplevel",
            "--git-common-dir",
        ],
        cwd=directory,
        timeout=budget.timeout(SESSION_GIT_TIMEOUT),
        max_output=SESSION_GIT_OUTPUT,
        env=clean_env(),
        allowed=(0, GIT_FATAL),
        grace=SESSION_GIT_GRACE,
    )
    lines = os.fsdecode(raw).splitlines()
    if not lines:
        return None
    if len(lines) != 2 or not all(lines):
        raise HookError("git reported no checkout identity")
    try:
        return Path(lines[0]).resolve(), Path(lines[1]).resolve()
    except (OSError, RuntimeError) as error:
        raise HookError(
            f"checkout identity does not resolve ({type(error).__name__})"
        ) from error


def _session_directory(root, cwd):
    """The payload cwd as a directory worth asking Git about, or None to keep ``root``."""
    if not isinstance(cwd, str) or not cwd or "\0" in cwd:
        return None
    directory = Path(cwd)
    try:
        if (
            not directory.is_absolute()
            or not directory.is_dir()
            or directory.resolve() == Path(root).resolve()
        ):
            return None
    except (OSError, RuntimeError, ValueError):
        return None
    return directory


def session_root(root, cwd, budget):
    """Return the checkout whose policy, ledger and batch judge a native call made from ``cwd``.

    Claude Code keeps ${CLAUDE_PROJECT_DIR} on the checkout a session started in after the
    session enters a linked worktree, while the payload's ``cwd`` follows it there (hooks
    reference, "Worktrees are different"). A linked worktree of the same repository shares
    ``root``'s Git common directory, and its own toplevel is the checkout the call works in.
    A ``cwd`` Git proves is anything else -- missing, not an absolute directory, outside any
    repository, in a submodule or another repository -- keeps ``root``, so the caller's own
    checks decide it. When Git cannot answer inside ``budget`` (a timeout, a spent budget,
    output that is no checkout identity) this raises ``HookError``, and the caller refuses the
    call instead of guessing which checkout judges it.
    """
    directory = _session_directory(root, cwd)
    if directory is None:
        return root
    own = _checkout_identity(root, budget)
    other = _checkout_identity(directory, budget)
    if own is None or other is None or other[1] != own[1] or other[0] == own[0]:
        return root
    return other[0]


def changed(base, head="HEAD"):
    """List paths changed between the selected Git revisions."""
    return paths(git("diff", "--name-only", "-z", "--no-renames", base, head, "--"))


# A snapshot whose hook was killed (a timeout, a cancelled push) keeps its directory: a commit
# snapshot holds a full clone, 0.6-0.7 GB. Before a new snapshot, the directories of this prefix
# that this user owns and nobody touched for SNAPSHOT_STALE_S are removed; no hook runs that long.
SNAPSHOT_PREFIX = "praetor-hook-"
SNAPSHOT_STALE_S = 3 * 60 * 60
MAX_STALE_SNAPSHOTS = 256
MAX_SNAPSHOT_REFS = 4096


def _writable_retry(function, path, _exc):
    """rmtree onexc: make the parent and the entry writable, then retry the removal once."""
    for target in (os.path.dirname(path), path):
        with contextlib.suppress(OSError):
            os.chmod(target, os.stat(target).st_mode | stat.S_IWUSR | stat.S_IXUSR)
    function(path)


def sweep_stale_snapshots(root=None, now=None):
    """Remove leaked snapshot directories in root (the temporary directory); the count removed."""
    root = Path(root or tempfile.gettempdir())
    now = time.time() if now is None else now
    removed = 0
    for entry in sorted(root.glob(SNAPSHOT_PREFIX + "*"))[:MAX_STALE_SNAPSHOTS]:
        with contextlib.suppress(OSError):
            info = entry.lstat()
            if (
                not stat.S_ISDIR(info.st_mode)
                or now - info.st_mtime < SNAPSHOT_STALE_S
                or (hasattr(os, "getuid") and info.st_uid != os.getuid())
            ):
                continue
            if sys.version_info >= (3, 12):
                shutil.rmtree(entry, onexc=_writable_retry)
            else:  # Python 3.10 and 3.11 (the hooks' floor) name the callback onerror
                shutil.rmtree(
                    entry, onerror=_writable_retry
                )  # pylint: disable=deprecated-argument
            removed += 1
    return removed


@contextlib.contextmanager
def snapshot(ref=None):
    """Export the exact index or commit; never stash, stage, or edit the source. Leaked snapshots of
    killed hooks are swept first (sweep_stale_snapshots)."""
    sweep_stale_snapshots()
    with tempfile.TemporaryDirectory(prefix=SNAPSHOT_PREFIX) as directory:
        dest = Path(directory)
        env = clean_env()
        if ref is None:
            _export_index(dest, env)
        else:
            _export_commit(dest, ref, env)
        yield dest


def _export_index(dest, env):
    """Write the index the commit will record into dest, as a repository of its own."""
    # Snapshot checks consume repository bytes, not the operator's checkout
    # preference. Without this pin, Windows' core.autocrlf=true rewrites LF
    # shell/YAML blobs to CRLF and the isolated gate rejects bytes absent from
    # the index it claims to inspect. The export reads the index the commit will
    # record (index_env), never the stale .git/index clean_env would select.
    git(
        *SNAPSHOT_GIT_CONFIG,
        "checkout-index",
        "--all",
        "--force",
        f"--prefix={dest}/",
        env=index_env(),
    )
    # Lefthook's validator requires a repository even though it only
    # validates configuration. This metadata belongs solely to the export.
    run(["git", "init", "--quiet", str(dest)], env=env)


def _snapshot_ref_updates(refs):
    """Build one Git stdin transaction, refusing remote refs beyond the snapshot bound."""
    entries = refs.decode().splitlines()
    if len(entries) > MAX_SNAPSHOT_REFS:
        raise HookError(f"origin exceeds {MAX_SNAPSHOT_REFS} remote-tracking refs")
    updates = []
    for line in entries[:MAX_SNAPSHOT_REFS]:
        fields = line.split(maxsplit=2)
        if len(fields) != 2:
            raise HookError(
                f"origin snapshot (limit {MAX_SNAPSHOT_REFS} remote-tracking refs): "
                f"malformed ref line {line[:200]!r}"
            )
        oid, name = fields
        updates.append(f"update {name} {oid}\n")
    return "".join(updates).encode()


def _export_commit(dest, ref, env):
    """Clone this repository into dest with origin and its refs, detached at ref."""
    source = git("rev-parse", "--show-toplevel", env=env).decode().strip()
    origin = (
        run(
            ["git", "config", "--get", "remote.origin.url"],
            env=env,
            allowed=(0, 1),
        )
        .decode()
        .strip()
    )
    refs = git(
        "for-each-ref",
        "--format=%(objectname) %(refname)",
        "refs/remotes/origin/",
        env=env,
    )
    updates = _snapshot_ref_updates(refs)
    run([*SNAPSHOT_CLONE, source, str(dest)], env=env)
    if origin:
        run(["git", "remote", "add", "origin", origin], cwd=dest, env=env)
    if updates:
        run(["git", "update-ref", "--stdin"], cwd=dest, env=env, data=updates)
    run(
        ["git", *SNAPSHOT_GIT_CONFIG, "checkout", "--quiet", "--detach", ref],
        cwd=dest,
        env=env,
    )


def present_files(directory, names):
    """Select existing regular files while refusing changed symbolic links."""
    files = []
    for name in names:
        path = directory / name
        if path.is_symlink():
            raise HookError(f"{name}: changed symlinks require explicit review")
        if path.is_file():
            files.append(name)
    return files
