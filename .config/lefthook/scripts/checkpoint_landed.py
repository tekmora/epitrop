"""Worktree landing checks and pull-request state resolution."""

import json
import tempfile
import threading
import time
from pathlib import Path

from checkpoint_base import (
    BUDGET_REASON,
    LANDED_CHECK_TIMEOUT,
    PULL_REQUEST_TIMEOUT,
    WORKTREE_CHECK_WORKERS,
    WORKTREE_DIFF,
    CheckpointError,
    _BudgetExhausted,
    _git,
    _git_oid,
    _optional_git_text,
    _resolve_ref,
    _rev_list_count,
    _run,
    _step,
    _unmoved,
    _valid_ref_name,
)
from checkpoint_tree import _worktree, _worktree_base_ahead


def _pull_request_argv(cfg, branch=None):
    """Build the bounded repository listing or one explicit-head PR probe."""
    argv = ["gh", "pr", "list", "--repo", cfg["repository"], "--state", "all"]
    if branch:
        argv.extend(("--head", branch))
    return [
        *argv,
        "--limit",
        "200",
        "--json",
        "headRefName,state,headRefOid,baseRefName",
    ]


def _pull_request_rows(raw, kind):
    """Decode a bounded PR listing and reject unknown row shapes or states."""
    rows = json.loads(raw)
    if not isinstance(rows, list) or len(rows) > 200:
        raise CheckpointError(f"pull request {kind} is malformed")
    if any(
        not isinstance(row, dict)
        or not isinstance(row.get("headRefName"), str)
        or row.get("state") not in {"OPEN", "CLOSED", "MERGED"}
        or not isinstance(row.get("headRefOid", ""), str)
        or not isinstance(row.get("baseRefName", ""), str)
        for row in rows
    ):
        raise CheckpointError(f"pull request {kind} is malformed")
    return rows


def _row_marks(row):
    """A row's state; a merged row also names the head it carried and the base it landed on."""
    if row["state"] != "MERGED":
        return {row["state"]}
    return {"MERGED", ("MERGED", row.get("headRefOid", ""), row.get("baseRefName", ""))}


def _list_pull_requests(root, cfg, deadline):
    """Return validated states from repository PR listing with bounded retry."""
    last_error = ""
    backoffs = (1, 2)
    for attempt in range(3):
        if time.monotonic() >= deadline:
            break
        try:
            raw = _run(
                _pull_request_argv(cfg),
                root,
                network=True,
                allowed=(0,),
                timeout=PULL_REQUEST_TIMEOUT,
            )
            rows = _pull_request_rows(raw, "listing")
            states = {}
            for row in rows:
                states.setdefault(row["headRefName"], set()).update(_row_marks(row))
            return states, ""
        except (CheckpointError, ValueError, TypeError) as error:
            last_error = str(error)
            if attempt < len(backoffs):
                delay = backoffs[attempt]
                if time.monotonic() + delay > deadline:
                    break
                time.sleep(delay)
    return None, last_error or "worktree check budget exhausted"


def _probe_one_pull_request(root, cfg, branch):
    """Return the validated states for one explicit branch-head query."""
    raw = _run(
        _pull_request_argv(cfg, branch),
        root,
        network=True,
        allowed=(0,),
        timeout=PULL_REQUEST_TIMEOUT,
    )
    rows = _pull_request_rows(raw, "probe")
    return set().union(
        *(_row_marks(row) for row in rows if row["headRefName"] == branch)
    )


def _probe_pull_requests(root, cfg, branches, states, deadline):
    """Probe at most three absent branches; unavailable state stays explicitly unverified."""
    probes = 0
    for branch in branches:
        if branch in states or probes >= 3 or time.monotonic() >= deadline:
            continue
        if not probes:
            _step("pull request probes")
        probes += 1
        try:
            states[branch] = _probe_one_pull_request(root, cfg, branch)
        except (CheckpointError, ValueError, TypeError, KeyError):
            states[branch] = {"UNVERIFIED"}
    return states


def _pull_request_states(root, cfg, branches, deadline):
    """Read all PR heads once, then probe at most three absent branches."""
    if not cfg.get("enabled") or not cfg.get("repository"):
        return {}, "checkpoint config disabled or repository missing"
    if not branches:
        return {}, ""
    if time.monotonic() >= deadline:
        return None, "worktree check budget exhausted"
    _step("pull request listing")
    states, error = _list_pull_requests(root, cfg, deadline)
    if error:
        return None, error
    return _probe_pull_requests(root, cfg, branches, states, deadline), ""


def _public_change_reason(path, budget):
    """Return public dirty-path count or the existing worktree reader's failure."""
    try:
        public = _worktree(path, budget=budget)
        return [f"{len(public)} public change(s)"] if public else []
    except (CheckpointError, OSError) as error:
        return [str(error)]


def _content_in_base(path, cfg, budget, base=None, head=None):
    """Whether the worktree's net change since its merge base is already in the remote base.

    A branch that landed through a squash or a train has neither a remote copy of its commits
    nor a pull request of its own head, yet nothing of it is unfinished. Its reversed patch then
    applies to the base: the configured one, or the base a merged pull request names. Read-only:
    the index lives in a temporary folder outside the repository.
    """
    remote, base = cfg.get("remote") or "origin", base or cfg.get("base") or "main"
    base_ref = f"refs/remotes/{remote}/{base}"
    base_oid = _resolve_ref(path, base_ref, budget)
    if not base_oid:
        return False
    head = head or _resolve_ref(path, "HEAD", budget)
    if not head:
        return False
    limits = {"timeout": LANDED_CHECK_TIMEOUT, "budget": budget}
    result = _git(path, "merge-base", base_oid, head, ref_check=True, **limits)
    if _optional_git_text("merge-base", result) is None:
        return False  # Unrelated histories share no base; another one may still match.
    fork = _git_oid("merge-base", result.stdout)
    patch = _git(path, "diff", "--binary", *WORKTREE_DIFF, fork, head, "--", **limits)
    landed = not patch or _reverse_applies(path, base_oid, patch, budget)
    return landed and _unmoved(path, {base_ref: base_oid, "HEAD": head}, budget)


def _reverse_applies(path, base_oid, patch, budget):
    """Whether patch applies in reverse to the resolved base on a temporary index."""
    with tempfile.TemporaryDirectory(prefix="praetor-landed-") as scratch:
        index = Path(scratch) / "index"
        change = Path(scratch) / "change.patch"
        change.write_bytes(patch)
        _git(
            path,
            "read-tree",
            base_oid,
            index=index,
            timeout=LANDED_CHECK_TIMEOUT,
            budget=budget,
        )
        check = ["apply", "--check", "--reverse", "--cached", str(change)]
        try:
            _git(path, *check, index=index, timeout=LANDED_CHECK_TIMEOUT, budget=budget)
        except CheckpointError:
            return False
    return True


def _landed(path, cfg, budget):
    """_content_in_base, failing closed: a check that cannot run leaves the worktree judged."""
    try:
        return _content_in_base(path, cfg, budget)
    except (CheckpointError, ValueError, OSError):
        return False


def _landed_by_pull_request(path, cfg, marks, budget):
    """Whether a merged pull request carried this HEAD, or put its change into the PR's base.

    Pull requests land on more bases than the configured one (an operations repository lands on
    its role branch), and that base may since have changed the same lines, so no reversed patch
    applies. Only a base that passes Git's name check reaches the remote-ref
    lookup and patch check. A process failure leaves the worktree unfinished.
    """
    merged = [mark[1:] for mark in marks if isinstance(mark, tuple)]
    if not merged:
        return False
    try:
        head = _resolve_ref(path, "HEAD", budget)
        if not head:
            return False
        if head in {oid for oid, _base in merged}:
            return _unmoved(path, {"HEAD": head}, budget)
        return any(
            _valid_ref_name(base, budget=budget)
            and _content_in_base(path, cfg, budget, base, head)
            for _oid, base in merged
        )
    except (CheckpointError, ValueError, OSError):
        return False


def _worktree_pr_needed(path, cfg, reasons, budget):
    """Check unpublished commits and base ahead; append reasons and return the PR check kind.

    "pushed": the branch is pushed and ahead of base, so it needs an open or merged pull
    request. "landed": its commits are on no remote and nothing else is unfinished, so a merged
    pull request of its head may show it landed (_landed_by_pull_request). "": no PR check.
    """
    try:
        count = _rev_list_count(path, "--remotes", budget=budget)
    except (CheckpointError, ValueError, OSError) as error:
        reasons.append(f"commit state not verified ({error})")
        return ""
    enabled = bool(cfg.get("enabled") and cfg.get("repository"))
    if count:
        kind = "landed" if enabled and not reasons else ""
        reasons.append(f"{count} commit(s) not on any remote")
        return kind
    if not enabled:
        return ""
    try:
        return "pushed" if _worktree_base_ahead(path, cfg, budget) else ""
    except (CheckpointError, ValueError, OSError) as error:
        reasons.append(f"pull request state not verified ({error})")
        return ""


def _judge_worktree(root, cfg, entry, path, budget):
    """Return one worktree's unfinished reasons and the kind of PR check it needs."""
    reasons = [entry["gate_reason"]] if entry.get("gate_reason") else []
    if time.monotonic() >= budget.expires:
        return entry, [*reasons, BUDGET_REASON], ""
    try:
        reasons.extend(_public_change_reason(path, budget))
        if not reasons and _landed(path, cfg, budget):
            return entry, [], ""
        needs_pr = _worktree_pr_needed(path, cfg, reasons, budget)
        return entry, reasons, needs_pr
    except _BudgetExhausted as error:
        reasons.append(str(error))
        return entry, reasons, ""


def _ordered_map(fn, items):
    """fn over items on at most WORKTREE_CHECK_WORKERS threads, results in item order.

    Plain threads, because the minimal Python of the devcontainer (python3-minimal) has
    neither concurrent.futures nor queue. The first exception a call raised is raised
    again after every thread has finished, as ThreadPoolExecutor.map does.
    """
    results, errors, lock, cursor = [None] * len(items), [], threading.Lock(), [0]

    def work():
        """Process claimed items until the bounded queue is exhausted."""
        for _ in range(len(items)):
            with lock:
                index, cursor[0] = cursor[0], cursor[0] + 1
            if index >= len(items):
                return
            try:
                results[index] = fn(items[index])
            except Exception as error:  # noqa: BLE001  re-raised below, after the join
                errors.append(error)
                return

    threads = [
        threading.Thread(target=work)
        for _ in range(min(WORKTREE_CHECK_WORKERS, len(items)))
    ]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    if errors:
        raise errors[0]
    return results


def _judge_worktree_candidates(root, cfg, candidates, budget):
    """Separate unfinished records from branches requiring bounded PR state reads.

    Pushed candidates come first, so landed ones never take the three explicit-head probes a
    pushed branch outside the listing needs; a detached HEAD names no branch to look up.
    """
    jobs = [(cfg, entry, path, budget) for entry, path in candidates]
    results = _ordered_map(lambda job: _judge_worktree(root, *job), jobs)
    records = [(entry, reasons) for entry, reasons, _ in results]
    pr_candidates = []
    for entry, _reasons, needs_pr in results:
        if needs_pr == "pushed" or (needs_pr == "landed" and entry.get("branch")):
            pr_candidates.append((entry, _reasons, needs_pr))
    pr_candidates.sort(key=lambda item: item[2] != "pushed")
    return records, pr_candidates


def _apply_pull_request_states(cfg, pr_candidates, states, budget):
    """Judge each candidate by its branch's PR states; return the unverified pushed count.

    A landed candidate keeps its unpublished-commit reason unless a merged pull request shows
    it landed; a failed lookup leaves that reason as it is.
    """
    pushed = [item for item in pr_candidates if item[2] == "pushed"]
    if states is None:
        return len(pushed)
    for entry, reasons, kind in pr_candidates:
        state = states.get(entry["branch"])
        if kind == "landed":
            try:
                if state and _landed_by_pull_request(
                    Path(entry["path"]), cfg, state, budget
                ):
                    reasons.clear()
            except _BudgetExhausted as error:
                reasons.append(str(error))
        elif state is None or "UNVERIFIED" in state:
            reasons.append("pull request state not verified")
        elif not state.intersection({"OPEN", "MERGED"}):
            reasons.append(
                "pushed branch ahead of base has no open or merged pull request"
            )
    return 0
