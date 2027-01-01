"""Bounded child-process execution, output collection, and tree cleanup."""

import contextlib
import math
import os
import selectors
import signal
import subprocess
import sys
import threading
import time
from pathlib import Path
from typing import NamedTuple

from common_tools import HookError, missing_tool_line

try:
    import ctypes
except ModuleNotFoundError:
    # Minimal Python lacks ctypes. Only Windows holds a child in a job object through it.
    ctypes = None


class ProcessResult(NamedTuple):
    """Exit status and both bounded streams of a finished child (``capture_result``)."""

    returncode: int
    stdout: bytes
    stderr: bytes


KILL_TREE_TIMEOUT = 10
KILL_REAP_TIMEOUT = 0.5
READER_JOIN_TIMEOUT = 0.2
TASKKILL_NOT_FOUND = 128
# The praetor CLI runs each git or go command in a process group of its own. Asked to stop by a
# catchable signal, it forwards that signal to each command's group, waits up to its
# util.CommandWaitDelay (5 s) for them, and kills the rest
# (internal/util/command_interrupt_unix.go). STOP_GRACE outlasts that before the whole
# group is killed.
STOP_GRACE = 10
STOP_POLL = 0.05
MANAGED_PROCESS_ENV = {
    "CI": "true",
    "GOFLAGS": "-mod=readonly",
    "GOWORK": "off",
    "PYTHONDONTWRITEBYTECODE": "1",
}


def _kill_bounded(process, sig=signal.SIGTERM, grace=None):
    """Stop a bounded child and everything it started.

    ``run`` and ``run_bounded`` start children with ``start_new_session=True``, so on POSIX the
    whole process group is stopped -- a bounded command that forks must not leave orphans behind.
    ``stop_process_group`` asks it with ``sig`` first and kills it only after ``STOP_GRACE``.
    That call is POSIX-only: on Windows ``os.killpg`` does not exist, and the timeout path
    raised ``AttributeError`` instead of reporting that a process had exceeded its bound.

    Windows has no process group to signal, and ``Popen.kill`` terminates the direct child
    alone, so a grandchild outlived its bound (#135). ``_kill_process_tree`` runs
    ``SystemRoot\\System32\\taskkill.exe /F /T`` (never ``PATH``), ends the job object the child
    is in, always kills the direct child, and raises ``HookError`` if the system tree killer is
    missing or fails. ``grace`` bounds the wait in place of ``STOP_GRACE`` and
    ``KILL_TREE_TIMEOUT``.
    """
    try:
        if hasattr(os, "killpg"):
            stop_process_group(process, sig, grace)
        else:
            _kill_process_tree(process, KILL_TREE_TIMEOUT if grace is None else grace)
    except (ProcessLookupError, PermissionError):
        pass  # The process or group already exited.


def stop_process_group(process, sig=signal.SIGTERM, grace=None):
    """Ask the process group ``process`` leads to stop with ``sig``; kill it after ``grace``.

    SIGKILL on the group of a praetor CLI ends the CLI, which cannot catch it, and misses the
    commands it runs in process groups of their own: they run on, with git's index lock held. A
    catchable signal lets the CLI forward it, so git removes its locks and the CLI waits for its
    commands before it exits. The group is killed once ``process`` and every other member have
    not exited within ``grace``, or at once when the wait itself is interrupted (a second
    Ctrl-C). ``grace`` defaults to ``STOP_GRACE``. POSIX-only.
    """
    if not _signal_group(process.pid, sig):
        return
    try:
        stopped = _await_group_exit(process, STOP_GRACE if grace is None else grace)
    except BaseException:
        _signal_group(process.pid, signal.SIGKILL)
        raise
    if not stopped:
        _signal_group(process.pid, signal.SIGKILL)


def _signal_group(pgid, sig):
    """Send ``sig`` to group ``pgid``; False once no process of ours is left in it."""
    if (
        not isinstance(pgid, int)
        or isinstance(pgid, bool)
        or pgid <= 1
        or pgid == os.getpgrp()
    ):
        return False
    try:
        os.killpg(pgid, sig)
    except (ProcessLookupError, PermissionError):
        return False
    return True


def _await_group_exit(process, grace):
    """Wait up to ``grace`` seconds for ``process`` and the rest of its group to exit.

    The group outlives ``process`` when ``process`` is ``go run`` and the CLI it started is
    still stopping its commands. ``process`` is reaped here; other members are reaped by the
    process they are reparented to.
    """
    deadline = time.monotonic() + grace
    for _ in range(math.ceil(grace / STOP_POLL) + 1):
        if process.poll() is not None and not _signal_group(process.pid, 0):
            return True
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return False
        time.sleep(min(STOP_POLL, remaining))
    return False


def _start(args, **options):
    """Start a validated non-empty argv for the checkpoint bundle scripts.

    Every process started by the checkpoint bundle scripts (common*.py and checkpoint*.py)
    runs here as an argument sequence with no shell, so the one call below waives ruff S603 and
    the Semgrep subprocess audit rule; the engine's exceptions list holds a dated entry for each.
    Both rules pass some further starts, such as a plain call that lists literals alone with the
    full path of its program; the engine's hook lint refuses a second subprocess call written in
    these scripts. The noqa also lists E501, because the Semgrep rule id alone is longer than a
    line, and RUF100.
    """
    if isinstance(args, (str, bytes, bytearray)):
        raise HookError(
            "checkpoint process argv must be an argument sequence, not str or bytes"
        )
    argv = list(args)
    if not argv:
        raise HookError("checkpoint process argv must not be empty")
    return subprocess.Popen(  # noqa: S603, E501, RUF100 2026-12-19  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit.dangerous-subprocess-use-audit - 2026-12-24 argv from tracked hook code without a shell
        argv, shell=False, **options
    )


def _kernel32():
    """Load kernel32 with the job calls declared, so no 64-bit handle is cut to 32 bits."""
    kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel32.CreateJobObjectW.argtypes = [ctypes.c_void_p, ctypes.c_wchar_p]
    kernel32.CreateJobObjectW.restype = ctypes.c_void_p
    kernel32.AssignProcessToJobObject.argtypes = [ctypes.c_void_p, ctypes.c_void_p]
    kernel32.TerminateJobObject.argtypes = [ctypes.c_void_p, ctypes.c_uint]
    kernel32.CloseHandle.argtypes = [ctypes.c_void_p]
    return kernel32


def _join_job(process, held):
    """Put ``process`` in a job object, which every process it starts from now on inherits.

    The job, or the Windows error that left the child without one, is kept on ``process`` for
    ``_end_job``; ``held`` closes its handle. Closing ends nothing: a daemon a finished command
    left behind runs on.
    """
    if os.name != "nt" or ctypes is None:
        if os.name == "nt":
            process.job = OSError("this Python lacks ctypes")
        return
    kernel32 = _kernel32()
    job = process.job = kernel32.CreateJobObjectW(None, None)
    if job:
        held.callback(kernel32.CloseHandle, job)
    if not job or not kernel32.AssignProcessToJobObject(job, int(process._handle)):
        process.job = ctypes.WinError(ctypes.get_last_error())


def _end_job(process, primary=None):
    """End all in the job of the child, orphans too; report a failure beside ``primary``."""
    job = vars(process).get("job")
    if job is None:
        return
    if not isinstance(job, OSError):
        if _kernel32().TerminateJobObject(job, 1):
            return
        job = ctypes.WinError(ctypes.get_last_error())
    failure = HookError(
        f"job object of PID {process.pid} failed ({job}); "
        "a process it started may still run"
    )
    _report_stop_failure(primary, failure)


def _system_taskkill():
    """Return SystemRoot\\System32\\taskkill.exe, refusing an unset or unsafe SystemRoot."""
    root = os.environ.get("SystemRoot", "")
    if not root or not root.isprintable():
        raise HookError(
            "SystemRoot is unset or invalid, so system taskkill.exe cannot be located"
        )
    candidate = Path(root)
    if not candidate.is_absolute() or os.pardir in candidate.parts:
        raise HookError(
            "SystemRoot is not a clean absolute path, so system taskkill.exe cannot be located"
        )
    return str(candidate / "System32" / "taskkill.exe")


def _valid_tree_pid(pid):
    """Return True when pid is an integer above 1 and neither this process nor its group."""
    if not isinstance(pid, int) or isinstance(pid, bool) or pid <= 1:
        return False
    return pid != os.getpid() and not (hasattr(os, "getpgrp") and pid == os.getpgrp())


def _run_tree_killer(killer, pid, timeout, *, poll=None):
    """Check taskkill's status before the direct kill can change the child's state."""
    try:
        tree = _start(
            [killer, "/F", "/T", "/PID", str(pid)],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        try:
            code = tree.wait(timeout=timeout)
        except BaseException:
            reap = min(timeout / 2, KILL_REAP_TIMEOUT)
            with contextlib.suppress(OSError):
                tree.kill()
            with contextlib.suppress(OSError, subprocess.TimeoutExpired):
                tree.wait(timeout=reap)
            raise
        if code == TASKKILL_NOT_FOUND and poll is not None and poll() is not None:
            return
    except FileNotFoundError as error:
        raise HookError(
            f"missing system taskkill.exe at {killer}; "
            "child process tree could not be stopped"
        ) from error
    except (OSError, subprocess.SubprocessError) as error:
        raise HookError(
            f"system taskkill.exe at {killer} failed ({type(error).__name__}); "
            "child process tree could not be stopped"
        ) from error
    if code:
        raise HookError(
            f"system taskkill.exe exited {code} for PID {pid}; "
            "child process tree could not be stopped"
        )


def _kill_process_tree(process, timeout=KILL_TREE_TIMEOUT):
    """Stop a child and descendants via SystemRoot\\System32\\taskkill.exe, then end its job.

    taskkill follows parent process IDs. Git Bash starts a command through a helper that exits at
    once, so that command has no living parent and only the job still names it (#2388).
    """
    pid = process.pid
    if not _valid_tree_pid(pid):
        raise HookError(
            f"invalid target PID {pid!r}; child process tree could not be stopped"
        )

    def finish(_kind, primary, _trace):
        """Kill the child and end its job after taskkill, beside whatever error taskkill raised."""
        with contextlib.suppress(OSError):
            process.kill()
        _end_job(process, primary)

    with contextlib.ExitStack() as cleanup:
        cleanup.push(finish)
        _run_tree_killer(_system_taskkill(), pid, timeout, poll=process.poll)


def _note_stop_failure(primary, failure):
    """Attach a cleanup failure to an interrupt or exit that must stay the error."""
    # Python 3.10 has no exception notes, and no interpreter prints those of a SystemExit.
    if hasattr(primary, "add_note") and not isinstance(primary, SystemExit):
        primary.add_note(f"hook cleanup failed: {failure}")
        return
    with contextlib.suppress(OSError, ValueError):
        print(f"hook cleanup failed: {failure}", file=sys.stderr)


def _report_stop_failure(primary, failure):
    """Raise a cleanup failure behind its cause; never replace an interrupt or exit."""
    if primary is None:
        raise failure
    if not isinstance(primary, Exception):
        _note_stop_failure(primary, failure)
        return
    if isinstance(primary, subprocess.TimeoutExpired):
        command = [primary.cmd] if isinstance(primary.cmd, str) else list(primary.cmd)
        primary = _command_timeout(command, primary.timeout)
    raise HookError(f"{primary}; {failure}") from primary


def _stop_bounded(process, grace=None):
    """Stop and reap within twice the grace, preserving the exception that triggered cleanup."""
    primary = sys.exc_info()[1]
    sig = signal.SIGINT if isinstance(primary, KeyboardInterrupt) else signal.SIGTERM
    deadline = None if grace is None else time.monotonic() + 2 * grace
    failure = None
    try:
        _kill_bounded(process, sig, grace=grace)
    except (HookError, OSError, subprocess.SubprocessError) as error:
        failure = error
    finally:
        limit = (
            5 if deadline is None else max(0, min(grace, deadline - time.monotonic()))
        )
        reap_error = None
        try:
            process.wait(timeout=limit)
        except (OSError, subprocess.TimeoutExpired) as error:
            reap_error = error
        except BaseException as interrupt:
            if failure is not None:
                _note_stop_failure(interrupt, failure)
            raise
    if reap_error is not None:
        prefix = f"{failure}; " if failure else ""
        failure = HookError(
            f"{prefix}could not reap child PID {process.pid} ({type(reap_error).__name__})"
        )
    if failure is not None:
        _report_stop_failure(primary, failure)


# The thread that may still wait on a pipe of a child. ``Popen.communicate`` starts these on
# Windows. From 3.13.10 and 3.14.1 on it writes stdin from one as well, named with an underscore.
# The collector below uses the same two names for output.
PIPE_THREADS = (
    ("stdin", "_stdin_thread"),
    ("stdout", "stdout_thread"),
    ("stderr", "stderr_thread"),
)


def _close_pipes(process):
    """Close the child's pipes, except one whose thread still waits in a read or a write.

    On Windows the C runtime locks a descriptor for the whole of a blocking read or write and
    close takes the same lock, so closing here would last until the last holder of the pipe
    ends, a grandchild that inherited stdout for example. Such a pipe is left to its thread: a
    daemon that keeps the stream referenced, so neither this process nor its exit waits for it.
    """
    deadline = time.monotonic() + READER_JOIN_TIMEOUT
    for name, thread in PIPE_THREADS:
        stream = getattr(process, name)
        reader = getattr(process, thread, None)
        if stream is None:
            continue
        # A thread without an identity was never started: an interrupt came in between.
        if isinstance(reader, threading.Thread) and reader.ident is not None:
            reader.join(max(0.0, deadline - time.monotonic()))
            if reader.is_alive():
                continue
        with contextlib.suppress(OSError):
            stream.close()


@contextlib.contextmanager
def _managed_child(process, grace=None):
    """Collectors reap on success. Close pipes without Popen.__exit__'s untimed wait."""
    try:
        with contextlib.ExitStack() as held:
            try:
                _join_job(process, held)
                yield process
            except BaseException:
                _stop_bounded(process, grace)
                raise
    finally:
        _close_pipes(process)


class _SharedBound:
    """Output two reader threads collect under one byte limit."""

    def __init__(self, maximum):
        """Initialize the shared output buffers and reader synchronization state."""
        self.maximum = maximum
        self.output = {"stdout": bytearray(), "stderr": bytearray()}
        self.total = 0
        self.exceeded = False
        self.finished = 0
        self.changed = threading.Condition()

    def add(self, key, chunk):
        """Record a chunk; False once the limit is passed and reading must stop."""
        with self.changed:
            self.total += len(chunk)
            if self.total > self.maximum:
                self.exceeded = True
                self.changed.notify_all()
                return False
            self.output[key].extend(chunk)
            return True

    def finish(self):
        """Record a completed reader and wake the output collector."""
        with self.changed:
            self.finished += 1
            self.changed.notify_all()


def _drain(stream, key, bound):
    """Drain one process stream into the shared bounded output buffer."""
    # Every read consumes at least one byte or observes EOF, so maximum + 2 reads is enough.
    try:
        for _ in range(bound.maximum + 2):
            chunk = os.read(stream.fileno(), min(65536, bound.maximum + 1))
            if not chunk or not bound.add(key, chunk):
                return
    except OSError:
        return  # The pipe closed because the process was stopped.
    finally:
        bound.finish()


def _command_timeout(args, timeout):
    """Name the original limit and bounded command words, excluding directory paths."""
    words = [str(word).replace("\\", "/").rsplit("/", 1)[-1][:80] for word in args[:4]]
    command = " ".join(words)[:240]
    return HookError(f"checkpoint command timed out after {timeout:g} s: {command}")


def _wait_rest(process, deadline, timeout):
    """Reap a child whose output ended, in the time left; an error names the whole limit."""
    try:
        process.wait(timeout=max(0.001, deadline - time.monotonic()))
    except subprocess.TimeoutExpired as error:
        error.timeout = timeout
        raise


def _bounded_output_threaded(process, timeout, maximum):
    """Collect both bounded output streams where select() cannot wait on pipes.

    On Windows ``selectors`` accepts only sockets, so registering a child's pipes raised
    ``OSError`` and every bounded command failed before it produced a byte -- including each git
    call the checkpoint planner makes. Each pipe is drained by its own thread instead, under the
    same shared byte limit and deadline; a reader never blocks the process on a full pipe, and a
    limit or deadline breach is raised for the caller to stop the process, as on POSIX.
    """
    deadline = time.monotonic() + timeout
    bound = _SharedBound(maximum)
    for stream, key in ((process.stdout, "stdout"), (process.stderr, "stderr")):
        reader = threading.Thread(target=_drain, args=(stream, key, bound), daemon=True)
        setattr(
            process, f"{key}_thread", reader
        )  # _close_pipes leaves a pipe to a live reader
        reader.start()
    with bound.changed:
        done = bound.changed.wait_for(
            lambda: bound.exceeded or bound.finished == 2,
            timeout=max(0.0, deadline - time.monotonic()),
        )
        if bound.exceeded:
            raise HookError("checkpoint command output exceeded its byte limit")
        if not done:
            raise _command_timeout(process.args, timeout)
    _wait_rest(process, deadline, timeout)
    return bytes(bound.output["stdout"]), bytes(bound.output["stderr"])


def _bounded_output(process, timeout, maximum):
    """Collect both streams under a shared limit and deadline using a selector."""
    deadline = time.monotonic() + timeout
    output = {"stdout": bytearray(), "stderr": bytearray()}
    total = 0
    with selectors.DefaultSelector() as selector:
        selector.register(process.stdout, selectors.EVENT_READ, "stdout")
        selector.register(process.stderr, selectors.EVENT_READ, "stderr")
        # Every iteration either consumes a byte, observes EOF, or waits to deadline.
        for _ in range(maximum + 3):
            if not selector.get_map():
                _wait_rest(process, deadline, timeout)
                return bytes(output["stdout"]), bytes(output["stderr"])
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise _command_timeout(process.args, timeout)
            events = selector.select(remaining)
            if not events:
                raise _command_timeout(process.args, timeout)
            for key, _mask in events:
                chunk = os.read(key.fileobj.fileno(), min(65536, maximum - total + 1))
                if not chunk:
                    selector.unregister(key.fileobj)
                    continue
                total += len(chunk)
                if total > maximum:
                    raise HookError("checkpoint command output exceeded its byte limit")
                output[key.data].extend(chunk)
    raise HookError("checkpoint command exceeded its read bound")


def _spawn_bounded(args, cwd, env):
    """Start args in a session of its own, stdin closed and both streams piped."""
    return _start(
        args,
        cwd=cwd,
        env=env,
        start_new_session=True,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )


def run_bounded(
    args,
    cwd=None,
    *,
    timeout=10,
    max_output=1024 * 1024,
    env=None,
    allowed=(0,),
    grace=None,
    capture_result=False,
):
    """Return bounded stdout and enforce allowed statuses by default.

    ``capture_result`` exposes status and both streams for local checks with safe stderr.
    ``grace`` bounds cleanup when a child overruns.
    """
    if not 0 < timeout <= 60 or not 0 < max_output <= 1024 * 1024:
        raise HookError("invalid checkpoint process bounds")
    collect = _bounded_output_threaded if os.name == "nt" else _bounded_output
    try:
        with _managed_child(_spawn_bounded(args, cwd, env), grace) as process:
            stdout, stderr = collect(process, timeout, max_output)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise _process_error(args, timeout, error) from error
    status = process.returncode
    if capture_result:
        return ProcessResult(status, stdout, stderr)
    if status not in allowed:
        raise HookError(f"{args[0]} exited {status}; checkpoint unverified")
    return stdout


def _process_error(args, timeout, error):
    """The HookError run_bounded raises for a spawn or wait failure of args."""
    if isinstance(error, subprocess.TimeoutExpired):
        return _command_timeout(args, timeout)
    if isinstance(error, FileNotFoundError) and error.filename == "lefthook":
        return HookError(missing_tool_line("lefthook"))
    return HookError(f"{args[0]} checkpoint process failed ({type(error).__name__})")


def run(
    args, cwd=None, *, data=None, timeout=180, capture=True, env=None, allowed=(0,)
):
    """Execute argv without a shell; preserve failures and bound every process."""
    settings = dict(os.environ if env is None else env)
    settings["PYTHONDONTWRITEBYTECODE"] = MANAGED_PROCESS_ENV["PYTHONDONTWRITEBYTECODE"]
    try:
        process = _start(
            args,
            cwd=cwd,
            env=settings,
            start_new_session=True,
            # Windows communicate() readers can still hold a buffered pipe lock on timeout.
            bufsize=0 if os.name == "nt" else -1,
            stdin=subprocess.PIPE if data is not None else None,
            stdout=subprocess.PIPE if capture else None,
            stderr=subprocess.PIPE if capture else None,
        )
        with _managed_child(process):
            stdout, stderr = process.communicate(input=data, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise HookError(f"{args[0]}: {error}") from error
    if process.returncode not in allowed:
        output = (stdout or b"") + (stderr or b"")
        raise HookError(
            f"{' '.join(map(str, args))} exited {process.returncode}\n"
            + output.decode(errors="replace")
        )
    return stdout or b""


def git(*args, cwd=None, env=None, allowed=(0,)):
    """Run git with args; allowed lists the exit codes that are not failures."""
    return run(["git", *args], cwd=cwd, env=env, allowed=allowed)
