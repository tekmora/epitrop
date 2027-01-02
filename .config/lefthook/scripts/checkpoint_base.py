"""Shared checkpoint bounds, stop budget state, and bounded Git primitives."""

import math
import os
import re
import sys
import threading
import time
from pathlib import Path

import common
from common import HookBudget, HookError, run_bounded

MAX_OUTPUT = 1024 * 1024
MAX_PATHS = 10000
MAX_UNFINISHED_WORKTREES = 20
MAX_WORKTREE_ACTIONS = 10
OPEN_ITEMS_LIMIT = 1024 * 1024
SESSION_ENV = "PRAETOR_CHECKPOINT_SESSION"
OWNERSHIP_UNKNOWN_REASON = "worktree ownership unknown: judged by recent activity"
SESSION_HASH_RE = re.compile(r"^[0-9a-f]{16}$")
# The hook has no session-start timestamp; recent Git admin-file activity stands in for
# "created or changed by this session" and deliberately excludes older inventory worktrees.
WORKTREE_ACTIVITY_WINDOW = 24 * 60 * 60
WORKTREE_CHECK_BUDGET = 22
WORKTREE_CHECK_WORKERS = 8
BUDGET_ENV = "PRAETOR_CHECKPOINT_BUDGET"
DEADLINE_ENV = "PRAETOR_CHECKPOINT_DEADLINE_MS"
STOP_SECONDS = 30
REPORT_MARGIN = 0.5
STABILITY_RESERVE = 0.5
UNREAD_REASON = "worktree unread (listing limit or scan deadline reached)"
# Seconds per Git call of the landed-by-content check, which diffs and applies a whole branch.
LANDED_CHECK_TIMEOUT = 5
# Seconds for git check-ref-format, the judge of a remote or base name.
REF_CHECK_TIMEOUT = 5
PULL_REQUEST_TIMEOUT = 2
# gh 2.100.0 requests the first 100 contexts for pr list; equality is incomplete.
MAX_CHECKS = 100
# GitHub reports check-run start times in UTC with second precision.
START_TIME = re.compile(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z")
TIMEOUT = 5
PUBLIC_ACTIONS = [
    "Review the owned public paths and run the required verification gates.",
    "Create a normal signed-off commit after review: git commit -s.",
]
PUSH_ACTION = "Push the reviewed checkpoint with normal git push after verification."
PR_ACTION = "Create a draft PR with an explicit head and base after review."
# The hosted gates Praetor emits fail on a draft by design: their first step prints an error
# annotation with exactly this title and message and exits 1, and the gate runs once the pull
# request is marked ready (internal/ghworkflow/hostedgate.go; a Go test holds both lines to it).
DRAFT_GATE_TITLE = "Gate not run on a draft"
DRAFT_GATE_MESSAGE = (
    "The gate did not run because the pull request is a draft."
    " It runs when the pull request is marked ready for review."
)
# Bounds of the one annotation read on a draft: check suites, failed runs per suite, and
# annotations per run. The draft annotation is the first one a refused job writes.
MAX_DRAFT_SUITES = 50
MAX_DRAFT_RUNS = 50
MAX_DRAFT_ANNOTATIONS = 10
DRAFT_GATE_QUERY = (
    "query($owner: String!, $name: String!, $oid: GitObjectID!) {"
    " repository(owner: $owner, name: $name) { object(oid: $oid) { ... on Commit {"
    f" checkSuites(first: {MAX_DRAFT_SUITES}) {{ nodes {{"
    f" checkRuns(first: {MAX_DRAFT_RUNS},"
    " filterBy: {checkType: LATEST, conclusions: [FAILURE]}) {"
    f" nodes {{ name annotations(first: {MAX_DRAFT_ANNOTATIONS})"
    " { nodes { title message } } }"
    " } } } } } } }"
)
OID = re.compile(r"^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
REPO_PART = re.compile(r"^[A-Za-z0-9_.-]{1,100}$")
REF_NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$")


class CheckpointError(Exception):
    """A bounded, actionable planner failure."""


class _BudgetExhausted(Exception):
    """Stop the whole judgement, including checks that recover from Git errors."""


BUDGET_REASON = "pull request state not verified (worktree check budget exhausted)"


class _Evaluation(threading.local):
    """Keep the caller's budget local to this thread. Workers receive it explicitly."""

    budget = None


_STOP = _Evaluation()


class _StopBudget(HookBudget):
    """Track the active phase for the caller even if it has to kill the evaluator."""

    phase = "configuration"

    def charge_startup(self, grant, reserve):
        """Translate the caller's wall deadline once, keeping the monotonic cap."""
        raw = os.environ.get(DEADLINE_ENV)
        if raw is None:
            return
        if not re.fullmatch(r"[0-9]{1,19}", raw):
            raise CheckpointError(f"invalid {DEADLINE_ENV}")
        now = time.monotonic()
        remaining = (int(raw) * 1_000_000 - time.time_ns()) / 1_000_000_000
        if remaining <= reserve or remaining > grant:
            raise CheckpointError(f"invalid or spent {DEADLINE_ENV}")
        self.expires = min(self.expires, now + remaining - reserve)


def _stop_budget():
    """Reserve time to report before the Go hook cancels its child."""
    if not hasattr(common, "listed_worktrees") or not hasattr(
        common, "CHECKPOINT_GRACE"
    ):
        raise CheckpointError(
            "common.py lacks bounded listed_worktrees. Restore the checkpoint "
            "scripts and their modules from the same reviewed checkout."
        )
    raw = os.environ.get(BUDGET_ENV, str(STOP_SECONDS))
    try:
        seconds = float(raw)
    except ValueError as error:
        raise CheckpointError(f"invalid {BUDGET_ENV}") from error
    reserve = REPORT_MARGIN + 2 * common.CHECKPOINT_GRACE
    if not math.isfinite(seconds) or seconds <= reserve:
        raise CheckpointError(f"invalid or spent {BUDGET_ENV}")
    grant = min(seconds, STOP_SECONDS)
    budget = _StopBudget(grant - reserve)
    budget.charge_startup(grant, reserve)
    return budget


def _step(name):
    """Flush the phase before a potentially blocking stop read."""
    active = _STOP.budget
    if active is not None:
        active.phase = name
        print("checkpoint step: " + name, file=sys.stderr, flush=True)


def _command_env(index, argv):
    """Isolate repository selection and keep Git trace output out of ref diagnostics."""
    env = dict(os.environ)
    for key in (
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_COMMON_DIR",
        "GIT_EXTERNAL_DIFF",
        "GIT_DIFF_OPTS",
    ):
        env.pop(key, None)
    env.update(
        GIT_TERMINAL_PROMPT="0", GH_PROMPT_DISABLED="1", PYTHONDONTWRITEBYTECODE="1"
    )
    if index is not None:
        env["GIT_INDEX_FILE"] = str(index)
    if argv[0] == "git" and argv[1] in {
        "check-ref-format",
        "rev-parse",
        "symbolic-ref",
        "show-ref",
        "config",
        "ls-remote",
        "merge-base",
    }:
        env = {k: v for k, v in env.items() if not k.startswith("GIT_TRACE")}
        if argv[1] == "show-ref":
            env["LC_ALL"] = "C"  # Match Git's untranslated ref diagnostics.
    return env


def _require_capture_result():
    """Reject partial adoptions with an older common.py before starting a command."""
    if "capture_result" not in (run_bounded.__kwdefaults__ or {}):
        raise HookError(
            "common.py lacks run_bounded capture_result. Restore the checkpoint "
            "scripts and their modules from the same reviewed checkout before "
            "running praetorctl adopt."
        )


def _run(
    argv,
    root,
    *,
    allowed=(0,),
    network=False,
    timeout=None,
    index=None,
    ref_check=False,
    budget=None,
):
    """Run a bounded command, retaining exit status and stderr for ref checks."""
    active = budget or _STOP.budget
    try:
        _require_capture_result()
        limit = timeout if timeout is not None else (15 if network else TIMEOUT)
        result = run_bounded(
            argv,
            cwd=root,
            env=_command_env(index, argv),
            timeout=active.timeout(limit) if active else limit,
            max_output=MAX_OUTPUT,
            allowed=allowed,
            capture_result=ref_check,
            grace=common.CHECKPOINT_GRACE if active else None,
        )
        if active:
            active.timeout(limit)
        return result
    except HookError as error:
        if budget and time.monotonic() >= budget.expires:
            raise _BudgetExhausted(BUDGET_REASON) from error
        if argv[:2] == ["git", "check-ref-format"]:
            raise CheckpointError(f"Git name check failed: {error}") from error
        raise CheckpointError(str(error)) from error


def _git(root, *args, **kwargs):
    """Run Git through the checkpoint command boundary."""
    return _run(["git", *args], root, **kwargs)


def _git_text(command, raw, *, path=False, allow_empty=False):
    """Remove exactly Git's record LF. Only a filesystem path can contain another LF."""
    value = raw[:-1]
    if (
        not raw.endswith(b"\n")
        or (not value and not allow_empty)
        or b"\0" in value
        or (not path and b"\n" in value)
    ):
        raise CheckpointError(f"git {command} returned malformed text")
    try:
        return os.fsdecode(value)
    except UnicodeError as error:
        raise CheckpointError(f"git {command} returned undecodable text") from error


def _optional_git_text(command, result, *, allow_empty=False):
    """Distinguish a missing value (status 1) from a truncated successful answer."""
    if result.returncode == 1 and not result.stdout and not result.stderr:
        return None
    if result.returncode:
        raise CheckpointError(f"git {command} exited {result.returncode}")
    return _git_text(command, result.stdout, allow_empty=allow_empty)


def _config_value(result):
    """Read one `git config --null` value, which may hold line feeds; None when it is unset."""
    if result.returncode == 1 and not result.stdout and not result.stderr:
        return None
    value = result.stdout[:-1]
    if result.returncode or not result.stdout.endswith(b"\0") or b"\0" in value:
        raise CheckpointError("git config returned a malformed value")
    return value


def _git_oid(command, raw):
    """Require one full lowercase SHA-1 or SHA-256 object ID and its LF."""
    oid = _git_text(command, raw)
    if not raw.isascii() or not OID.fullmatch(oid):
        raise CheckpointError(f"git {command} returned a malformed object ID")
    return oid


def _git_numbers(command, raw, count=1):
    """Read Git's unsigned decimal fields, tab-separated in left/right counts."""
    fields = _git_text(command, raw).split("\t")
    if (
        not raw.isascii()
        or len(fields) != count
        or any(not re.fullmatch("[0-9]{1,20}", field) for field in fields)
    ):
        raise CheckpointError(f"git {command} returned a malformed count")
    return tuple(map(int, fields))


def _git_flag(command, raw):
    """Read a literal Git boolean."""
    if raw not in (b"true\n", b"false\n"):
        raise CheckpointError(f"git {command} returned a malformed flag")
    return raw == b"true\n"


# Windows has no raw byte names: it would replace a byte escape and ask Git about another ref.
POSIX = os.name == "posix"


def _valid_ref_argument(name):
    """Keep option-like names and unrepresentable arguments out of Git calls."""
    if (
        not isinstance(name, str)
        or not 1 <= len(name) <= 200
        or name.startswith("-")
        or "\0" in name
    ):
        return False
    try:
        # Restrict surrogates to byte escapes even where fsencode uses surrogatepass.
        name.encode("utf-8", "surrogateescape" if POSIX else "strict")
        os.fsencode(name)
    except UnicodeEncodeError:
        return False
    return True


def _valid_ref_name(name, *, remote=False, budget=None):
    """Check a literal full ref without expanding branch shorthand."""
    if not _valid_ref_argument(name) or (not remote and name == "HEAD"):
        return False
    ref = f"refs/remotes/{name}/x" if remote else f"refs/heads/{name}"
    result = _git(
        Path(__file__).resolve().parent,
        "check-ref-format",
        ref,
        timeout=REF_CHECK_TIMEOUT,
        ref_check=True,
        budget=budget,
    )
    if result.returncode in (0, 1) and not result.stdout and not result.stderr:
        return result.returncode == 0
    diagnostic = result.stderr[:512].partition(b"\n")[0]
    detail = diagnostic.decode("utf-8", "replace")
    raise CheckpointError(
        f"Git name check failed: git check-ref-format exited {result.returncode}"
        + (f": {detail}" if detail else "")
    )


def _paths(raw):
    """Decode nonempty paths from Git's NUL-separated output."""
    return {os.fsdecode(item) for item in raw.split(b"\0") if item}


WORKTREE_DIFF = ("--no-ext-diff", "--no-textconv", "--ignore-submodules=all")


def _resolve_ref(path, ref, budget=None):
    """Resolve HEAD or a full ref exactly, returning empty only for a missing ref."""
    result = _git(
        path,
        "show-ref",
        "--verify",
        "--hash",
        ref,
        budget=budget,
        ref_check=True,
    )
    if result.returncode == 0:
        return _git_oid("show-ref", result.stdout)
    # Without --quiet Git can die (128) for a missing ref. Match only that diagnostic.
    missing = b"fatal: '%s' - not a valid ref\n" % os.fsencode(ref)
    if not result.stdout and (
        (result.returncode == 1 and not result.stderr)
        or (result.returncode == 128 and result.stderr == missing)
    ):
        return ""
    raise CheckpointError(f"git show-ref exited {result.returncode}")


def _unmoved(path, refs, budget):
    """Whether every ref still names the commit a judgement used.

    A commit or fetch made while the check runs is not part of what it proved.
    """
    return all(_resolve_ref(path, ref, budget) == oid for ref, oid in refs.items())


def _rev_list_count(path, *refs, budget=None):
    """Count HEAD commits outside refs, with a bounded Git call."""
    raw = _git(
        path,
        "rev-list",
        "--count",
        "HEAD",
        "--not",
        *refs,
        "--",
        budget=budget,
    )
    return _git_numbers("rev-list", raw)[0]


def _branch(root, budget=None):
    """Read the full symbolic target. Shortening can add heads/ for an ambiguous name."""
    result = _git(
        root,
        "symbolic-ref",
        "--quiet",
        "HEAD",
        budget=budget,
        ref_check=True,
    )
    ref = _optional_git_text("symbolic-ref", result)
    if ref is None:
        return ""
    prefix = "refs/heads/"
    if not ref.startswith(prefix) or ref == prefix:
        raise CheckpointError("git symbolic-ref returned a malformed branch")
    return ref.removeprefix(prefix)


def _remote_url(root, remote):
    """Read the configured URL of the selected Git remote."""
    return _git_text("remote get-url", _git(root, "remote", "get-url", remote))
