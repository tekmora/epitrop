"""Remote branch publication and hosted pull-request check evaluation."""

import json
import os
import re
from pathlib import Path
from urllib.parse import urlsplit

from checkpoint_base import (
    DRAFT_GATE_MESSAGE,
    DRAFT_GATE_QUERY,
    DRAFT_GATE_TITLE,
    MAX_CHECKS,
    MAX_DRAFT_ANNOTATIONS,
    MAX_DRAFT_RUNS,
    MAX_DRAFT_SUITES,
    POSIX,
    PR_ACTION,
    PUSH_ACTION,
    REPO_PART,
    START_TIME,
    CheckpointError,
    _config_value,
    _git,
    _git_flag,
    _git_numbers,
    _git_oid,
    _remote_url,
    _run,
)

try:
    import shlex
except ModuleNotFoundError:
    # Minimal Python lacks shlex. Keep the refusal without a repair command.
    shlex = None


def _ssh_transport_disabled(url):
    """Recognize an explicitly disabled SSH transport."""
    if not (url.startswith("git@") or urlsplit(url).scheme == "ssh"):
        return False
    # A plain split, not shlex: the adopted bundle runs under the owner overlay's Python, which has
    # no shlex module, and only the first word (a program named false) matters here.
    words = os.environ.get("GIT_SSH_COMMAND", "").split()
    return bool(words) and Path(words[0]).name == "false"


def _push_transport_disabled(root, cfg):
    """Determine whether the selected remote's push transport is disabled."""
    try:
        url = _remote_url(root, cfg["remote"])
    except CheckpointError:
        return False
    if url.startswith(("git@", "ssh://")) or urlsplit(url).scheme == "ssh":
        return _ssh_transport_disabled(url)
    if urlsplit(url).scheme != "https" or os.environ.get("GIT_TERMINAL_PROMPT") != "0":
        return False
    return not _config_value(
        _git(root, "config", "--null", "--get", "credential.helper", ref_check=True)
    )


def _forge_token_absent():
    """Determine whether the job lacks explicit forge authentication configuration."""
    if os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN"):
        return False
    config = os.environ.get("GH_CONFIG_DIR")
    return not config or not (Path(config) / "hosts.yml").is_file()


def _detached_job_deferral(root, cfg):
    """Explain deferral when a detached job cannot publish its checkpoint."""
    label = os.environ.get("PRAETOR_DETACHED_JOB")
    if (
        not label
        or not _push_transport_disabled(root, cfg)
        or not _forge_token_absent()
    ):
        return None
    return (
        f"detached job {label}: no push transport, no forge token; "
        "the launching session commits"
    )


def _validate_remote(url, repository, remote="origin"):
    """Require the remote URL to identify the configured repository."""
    mismatch = "configured remote does not match repository"
    if url.startswith("git@github.com:"):
        actual = url.removeprefix("git@github.com:")
        if actual.removesuffix(".git") == repository:
            return
    else:
        parsed = urlsplit(url)
        if (
            parsed.scheme not in {"https", "ssh"}
            or parsed.hostname != "github.com"
            or (parsed.scheme == "https" and parsed.username is not None)
            or parsed.password is not None
            or parsed.port is not None
            or parsed.query
            or parsed.fragment
            or (parsed.scheme == "ssh" and parsed.username != "git")
        ):
            raise CheckpointError(mismatch)
        if parsed.path in {f"/{repository}", f"/{repository}.git"}:
            return
        actual = parsed.path.removeprefix("/")
    owner, _, name = actual.partition("/")
    expected_owner, expected_name = repository.split("/", 1)
    if (
        owner not in {expected_owner, ".", ".."}
        and REPO_PART.fullmatch(owner)
        and name in {expected_name, f"{expected_name}.git"}
    ):
        mismatch += _remote_repair(remote, repository)
    raise CheckpointError(mismatch)


def _remote_repair(remote, repository):
    """Offer the repair only where Python can quote both shell arguments."""
    if shlex is None:
        return ""
    target = shlex.quote(f"git@github.com:{repository}.git")
    name = shlex.quote(remote)
    # shlex quotes for a POSIX shell only; cmd expands %NAME% even inside quotes.
    if not POSIX and not re.fullmatch(r"[A-Za-z0-9._/-]+", remote):
        return ""
    return f"; update {name} with: git remote set-url {name} {target}"


def _remote_refs(root, cfg, branch):
    """Read the remote branch and base object IDs within observation bounds."""
    branch_ref = f"refs/heads/{branch}"
    base_ref = f"refs/heads/{cfg['base']}"
    raw = _git(
        root, "ls-remote", "--heads", cfg["remote"], branch_ref, base_ref, network=True
    )
    expected = {os.fsencode(ref): ref for ref in (branch_ref, base_ref)}
    lines = raw.split(b"\n")
    if lines.pop():  # A nonempty tail is a truncated record.
        raise CheckpointError("git ls-remote branch/base response is malformed")
    refs = {}
    for line in lines:
        raw_oid, tab, name = line.partition(b"\t")
        oid = _git_oid("ls-remote", raw_oid + b"\n")
        if not tab or name not in expected:
            tail = tab and b"\t" not in name
            if tail and name.endswith(tuple(b"/" + ref for ref in expected)):
                continue  # ls-remote matches the tail of a ref name, too.
            raise CheckpointError("git ls-remote branch/base response is malformed")
        ref = expected[name]
        if ref in refs:
            raise CheckpointError(
                "git ls-remote branch/base response contains duplicate refs"
            )
        refs[ref] = oid
    return refs, branch_ref, base_ref


def _branch_publication(root, head, remote_oid):
    """Classify whether the remote branch contains the local checkpoint head."""
    if remote_oid == head:
        return "pushed", []
    if not remote_oid:
        return "due_push", [PUSH_ACTION]
    try:
        _git(root, "cat-file", "-e", f"{remote_oid}^{{commit}}")
    except CheckpointError as error:
        raise CheckpointError(
            "live branch object is unavailable locally; fetch the configured remote"
        ) from error
    if _git_flag("rev-parse", _git(root, "rev-parse", "--is-shallow-repository")):
        raise CheckpointError(
            "branch ancestry is unverified in shallow history; fetch missing history and review"
        )
    counts = _git(root, "rev-list", "--left-right", "--count", f"{head}...{remote_oid}")
    local_only, remote_only = _git_numbers("rev-list", counts, count=2)
    if remote_only == 0:
        return "due_push", [PUSH_ACTION]
    if local_only == 0:
        return "remote_ahead", [
            "Review and reconcile the live remote branch ahead of local HEAD before publication."
        ]
    return "diverged", [
        "Review and reconcile divergent local and live remote commits before publication."
    ]


def _publication(root, cfg, branch, head, observation=None):
    """Observe remote references and the branch's pull request publication state."""
    _validate_remote(_remote_url(root, cfg["remote"]), cfg["repository"], cfg["remote"])
    refs, branch_ref, base_ref = _remote_refs(root, cfg, branch)
    base_oid = refs.get(base_ref)
    if not base_oid:
        raise CheckpointError("configured remote base branch is missing")
    if observation is not None:
        observation.update(remote_head=refs.get(branch_ref, ""), base_head=base_oid)
    try:
        _git(root, "cat-file", "-e", f"{base_oid}^{{commit}}")
    except CheckpointError as error:
        raise CheckpointError(
            "live base object is unavailable locally; fetch the configured remote"
        ) from error
    status, actions = _branch_publication(root, head, refs.get(branch_ref))
    if status in {"remote_ahead", "diverged"}:
        return status, actions
    ahead = _git_numbers(
        "rev-list", _git(root, "rev-list", "--count", f"{base_oid}..{head}")
    )[0]
    if ahead <= 0:
        return "not_ahead", []
    if status == "due_push":
        return status, actions
    if not cfg["require_pr"]:
        return "pushed", []
    return _pull_request(root, cfg, branch, head, observation)


def _open_pull_requests(root, cfg, branch):
    """Read the bounded set of open pull requests for the checkpoint branch."""
    fields = "number,url,isDraft,headRefOid,headRefName,baseRefName"
    if cfg.get("require_checks", False):
        fields += ",statusCheckRollup"
    command = ["gh", "pr", "list", "--repo", cfg["repository"], "--base", cfg["base"]]
    command += ["--head", branch, "--state", "open", "--limit", "2", "--json", fields]
    raw = _run(command, root, network=True)
    try:
        return json.loads(raw)
    except json.JSONDecodeError as error:
        raise CheckpointError(
            f"gh returned malformed pull request data: {error}"
        ) from error


def _pull_request(root, cfg, branch, head, observation=None):
    """Classify the branch's open pull request and required follow-up actions."""
    repo = cfg["repository"]
    prs = _open_pull_requests(root, cfg, branch)
    if not isinstance(prs, list) or len(prs) > 1:
        raise CheckpointError("pull request result is ambiguous")
    if not prs:
        return "due_draft_pr", [PR_ACTION]
    pr = prs[0]
    if (
        not isinstance(pr, dict)
        or type(pr.get("number")) is not int
        or pr["number"] <= 0
        or type(pr.get("isDraft")) is not bool
        or pr.get("headRefOid") != head
        or pr.get("headRefName") != branch
        or pr.get("baseRefName") != cfg["base"]
        or pr.get("url") != f"https://github.com/{repo}/pull/{pr['number']}"
    ):
        raise CheckpointError("pull request does not match the exact branch head/base")
    actions = _review_checks(
        root, pr, cfg, observation if observation is not None else {}
    )
    return "present", actions


def _check_run_state(check):
    """Validate a hosted check run and normalize its conclusion."""
    status, conclusion = check.get("status"), check.get("conclusion")
    if not isinstance(status, str) or (
        conclusion is not None and not isinstance(conclusion, str)
    ):
        raise CheckpointError("hosted check status and conclusion must be strings")
    if status in {"QUEUED", "IN_PROGRESS", "WAITING", "PENDING", "REQUESTED"}:
        if conclusion not in {None, ""}:
            raise CheckpointError("unfinished hosted check has a terminal conclusion")
        return "pending"
    states = {
        "SUCCESS": "passed",
        "FAILURE": "failed",
        "CANCELLED": "failed",
        "TIMED_OUT": "failed",
        "ACTION_REQUIRED": "failed",
        "STARTUP_FAILURE": "failed",
        "STALE": "failed",
        "SKIPPED": "skipped",
        "NEUTRAL": "skipped",
    }
    if status != "COMPLETED" or conclusion not in states:
        raise CheckpointError("hosted check has an unknown status or conclusion")
    return states[conclusion]


def _check_observation(check):
    """Normalize a hosted check run or status context into a named state."""
    if not isinstance(check, dict):
        raise CheckpointError("hosted check must be an object")
    if check.get("__typename") == "CheckRun":
        name, state = check.get("name"), _check_run_state(check)
    elif check.get("__typename") == "StatusContext":
        name = check.get("context")
        if not isinstance(check.get("state"), str):
            raise CheckpointError("hosted status context state must be a string")
        state = {
            "SUCCESS": "passed",
            "FAILURE": "failed",
            "ERROR": "failed",
            "PENDING": "pending",
            "EXPECTED": "pending",
        }.get(check.get("state"))
    else:
        raise CheckpointError("hosted check has an unknown type")
    if (
        not isinstance(name, str)
        or not 1 <= len(name) <= 200
        or any(ord(char) < 32 for char in name)
        or state is None
    ):
        raise CheckpointError("hosted check has an invalid name or state")
    return name, state


def _rerun_key(check):
    """Return (workflow, job, start) for a check run a later run of the same job can supersede.

    GitHub judges a job by its latest run on a head, so a re-run in the same workflow replaces
    an earlier run of the same job; two workflows that share a job name never hide each other.
    A status context, or a run without a workflow name or a valid start time, has no key and is
    always judged.
    """
    workflow, started = check.get("workflowName"), check.get("startedAt")
    if (
        check.get("__typename") != "CheckRun"
        or not isinstance(workflow, str)
        or not workflow
        or not isinstance(started, str)
        or not START_TIME.fullmatch(started)
        or started.startswith("0001-")
    ):
        return None
    return workflow, check.get("name"), started


def _latest_runs(checks):
    """Drop each check run that a later run of the same job in the same workflow supersedes."""
    latest = {}
    for check in checks[:MAX_CHECKS]:
        key = _rerun_key(check) if isinstance(check, dict) else None
        if key is not None:
            latest[key[:2]] = max(latest.get(key[:2], key[2]), key[2])
    kept = []
    for check in checks[:MAX_CHECKS]:
        key = _rerun_key(check) if isinstance(check, dict) else None
        if key is None or key[2] == latest[key[:2]]:
            kept.append(check)
    return kept


def _failed_check_runs(checks):
    """Return the names of the latest check runs that concluded FAILURE."""
    if not isinstance(checks, list):
        return set()
    return {
        check.get("name")
        for check in _latest_runs(checks)
        if isinstance(check, dict)
        and check.get("__typename") == "CheckRun"
        and check.get("status") == "COMPLETED"
        and check.get("conclusion") == "FAILURE"
        and isinstance(check.get("name"), str)
    }


def _nodes(value, key, bound):
    """Return the nodes list of the connection value[key], at most bound long."""
    connection = value.get(key) if isinstance(value, dict) else None
    nodes = connection.get("nodes") if isinstance(connection, dict) else None
    if not isinstance(nodes, list) or len(nodes) > bound:
        raise CheckpointError("gh returned malformed check annotation data")
    return nodes


def _draft_marked_names(data):
    """Return the check names whose every failed run carries exactly the draft annotation."""
    try:
        commit = data["data"]["repository"]["object"]
    except (KeyError, TypeError) as error:
        raise CheckpointError("gh returned malformed check annotation data") from error
    marked = {}
    for suite in _nodes(commit, "checkSuites", MAX_DRAFT_SUITES):
        for run in _nodes(suite, "checkRuns", MAX_DRAFT_RUNS):
            name = run.get("name") if isinstance(run, dict) else None
            if not isinstance(name, str):
                raise CheckpointError("gh returned malformed check annotation data")
            carries = _carries_draft_marker(
                _nodes(run, "annotations", MAX_DRAFT_ANNOTATIONS)
            )
            marked[name] = marked.get(name, True) and carries
    return {name for name, carries in marked.items() if carries}


def _carries_draft_marker(notes):
    """Report whether an annotation of notes has exactly the draft title and message."""
    return any(
        isinstance(note, dict)
        and note.get("title") == DRAFT_GATE_TITLE
        and note.get("message") == DRAFT_GATE_MESSAGE
        for note in notes
    )


def _draft_gate_checks(root, cfg, pr, checks):
    """Return the failed checks of a draft that are a hosted gate refusing to run on it.

    Only a draft pull request is read, only check runs that concluded FAILURE, and only a name
    whose every failed run on the head carries exactly the draft annotation (DRAFT_GATE_TITLE,
    DRAFT_GATE_MESSAGE). A ready pull request, any other conclusion, another annotation, or one
    unmarked run of the name keeps the failure.
    """
    failed = _failed_check_runs(checks) if pr.get("isDraft") is True else set()
    if not failed:
        return frozenset()
    owner, name = cfg["repository"].split("/", 1)
    variables = {"owner": owner, "name": name, "oid": pr["headRefOid"]}
    command = ["gh", "api", "graphql", "-f", "query=" + DRAFT_GATE_QUERY]
    for key, value in variables.items():
        command += ["-f", f"{key}={value}"]
    raw = _run(command, root, network=True)
    try:
        data = json.loads(raw)
    except json.JSONDecodeError as error:
        raise CheckpointError(
            f"gh returned malformed check annotation data: {error}"
        ) from error
    return frozenset(_draft_marked_names(data) & failed)


def _review_state(checks, required, draft_gates=frozenset()):
    """Classify required check coverage, including deliberate draft gate refusals."""
    if not isinstance(checks, list) or len(checks) >= MAX_CHECKS:
        raise CheckpointError(
            "hosted check coverage is invalid or reaches its observation bound"
        )
    states = ("passed", "failed", "pending", "draft_pending", "skipped")
    counts = {name: 0 for name in states}
    passed = set()
    for check in _latest_runs(checks):
        name, state = _check_observation(check)
        if (
            state == "failed"
            and name in draft_gates
            and check.get("__typename") == "CheckRun"
            and check.get("conclusion") == "FAILURE"
        ):
            state = "draft_pending"
        counts[state] += 1
        if state == "passed":
            passed.add(name)
    missing = sorted(set(required) - passed)
    for status in ("failed", "pending", "draft_pending"):
        if counts[status]:
            return status, counts, missing
    if missing or not counts["passed"]:
        return "missing", counts, missing
    return "passed", counts, missing


def _review_checks(root, pr, cfg, result):
    """Record required check observations and return pending review actions."""
    if not cfg.get("require_checks", False):
        return []
    checks = pr.get("statusCheckRollup")
    status, counts, missing = _review_state(
        checks,
        cfg.get("required_checks", []),
        _draft_gate_checks(root, cfg, pr, checks),
    )
    result.update(
        review_status=status,
        check_counts=counts,
        required_checks_unpassed=missing,
        review_url=pr["url"],
        review_head=pr["headRefOid"],
    )
    actions = {
        "failed": (
            "Inspect and repair failed hosted checks; "
            "record blockers before claiming completion."
        ),
        "pending": (
            "Recheck pending hosted checks for this exact head before claiming completion."
        ),
        "draft_pending": (
            "Hosted gates do not run on a draft; mark it ready for review when the work is "
            "complete and recheck its hosted checks for this exact head before claiming completion."
        ),
        "missing": (
            "Verify missing required hosted checks; "
            "absent or skipped checks do not prove acceptance."
        ),
    }
    return [actions[status]] if status in actions else []
