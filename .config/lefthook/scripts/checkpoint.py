"""Read-only periodic checkpoint and draft-publication planner."""

import argparse
import json
import os
import sys
import time
from pathlib import Path

import common
from checkpoint_base import (
    _STOP,
    BUDGET_REASON,
    MAX_OUTPUT,
    MAX_UNFINISHED_WORKTREES,
    MAX_WORKTREE_ACTIONS,
    OWNERSHIP_UNKNOWN_REASON,
    PUBLIC_ACTIONS,
    SESSION_ENV,
    SESSION_HASH_RE,
    STABILITY_RESERVE,
    UNREAD_REASON,
    WORKTREE_CHECK_BUDGET,
    CheckpointError,
    _branch,
    _BudgetExhausted,
    _git,
    _git_numbers,
    _remote_url,
    _resolve_ref,
    _step,
    _stop_budget,
)
from checkpoint_landed import (
    _apply_pull_request_states,
    _judge_worktree_candidates,
    _pull_request_states,
)
from checkpoint_policy import _config
from checkpoint_publication import (
    _branch_publication,
    _detached_job_deferral,
    _publication,
    _remote_refs,
    _validate_remote,
)
from checkpoint_tree import (
    _git_common_dir,
    _open_worktree_text,
    _open_worktrees,
    _recent_unnamed_worktrees,
    _worktree,
)
from common import HookBudget, HookError, prepare_checkpoint_session

__all__ = ["CheckpointError", "_git", "inspect_checkpoint", "main"]


def _session_owned_worktrees(common_dir):
    """Return set of resolved worktree paths owned by session, or None if unknown."""
    session_hash = os.environ.get(SESSION_ENV, "").strip().lower()
    if not SESSION_HASH_RE.fullmatch(session_hash):
        return None
    record_file = (
        common_dir / "praetor-checkpoint" / "sessions" / f"{session_hash}.json"
    )
    return common.session_worktrees(record_file)


def _unfinished_worktree_records(root, cfg):
    """Observe recent worktrees; return records, skip note, unverified count."""
    budget = _STOP.budget or HookBudget(WORKTREE_CHECK_BUDGET)
    _step("common Git directory")
    common_dir = _git_common_dir(root)
    owned = _session_owned_worktrees(common_dir)
    _step("open ledger")
    names = _open_worktrees(_open_worktree_text(root))
    candidates, unread = _recent_unnamed_worktrees(
        root, common_dir, names, budget, owned=owned
    )
    if candidates:
        _step("unfinished worktree scan")
    records, pr_candidates = _judge_worktree_candidates(root, cfg, candidates, budget)
    states, skipped = _pull_request_states(
        root, cfg, [item[0]["branch"] for item in pr_candidates], budget.expires
    )
    if states and any(kind == "landed" for _, _, kind in pr_candidates):
        _step("landed check")
    unverified_pushed = _apply_pull_request_states(cfg, pr_candidates, states, budget)
    unfinished = [(entry, reasons) for entry, reasons in records if reasons]
    unfinished.extend(
        ({"path": path, "branch": ""}, [UNREAD_REASON]) for path in unread
    )
    if owned is None:
        for _entry, reasons in unfinished:
            reasons.append(OWNERSHIP_UNKNOWN_REASON)
    return unfinished, skipped, unverified_pushed


def _bounded_worktree_records(root, cfg):
    """Tighten the stop deadline for the scan, then restore it for checkout stability."""
    budget = _STOP.budget
    deadline = budget.expires
    budget.expires = min(
        deadline - STABILITY_RESERVE,
        time.monotonic() + WORKTREE_CHECK_BUDGET - 2 * common.CHECKPOINT_GRACE,
    )
    try:
        return _unfinished_worktree_records(root, cfg)
    finally:
        budget.expires = deadline


def _worktree_actions(records, result):
    """Leave room for the remainder, PR lookup and a final stability failure."""
    unread = [
        entry["path"]
        for entry, reasons in records
        if BUDGET_REASON in reasons or UNREAD_REASON in reasons
    ]
    if unread:
        result["unread_worktrees"] = len(unread)
        names = ", ".join(json.dumps(path[:160]) for path in unread[:3])
        result["actions"].append(
            f"{len(unread)} unread worktree(s), retry: {names}"[
                : common.MAX_ACTION_LENGTH
            ]
        )
    actions = result["actions"]
    limit = min(MAX_WORKTREE_ACTIONS, common.MAX_CHECKPOINT_ACTIONS - len(actions) - 3)
    for entry, reasons in records[:limit]:
        path = entry["path"]
        if not path.isprintable():
            path = json.dumps(path)
        branch = entry["branch"] or "detached"
        message = (
            f"Unfinished worktree {path[:400]} ({branch[:200]}): "
            f"{', '.join(reasons)}; finish it (commit, push, PR) or name it in "
            ".workingdir/OPEN.md with id, branch, last step, next step"
        )
        actions.append(message[: common.MAX_ACTION_LENGTH])
    more = len(records) - limit
    if more > 0:
        actions.append(
            f"Unfinished worktrees: and {more} more; name them in .workingdir/OPEN.md"
        )


def _add_unfinished_worktrees(root, cfg, result):
    """Append bounded stop actions for every recent unnamed worktree with unfinished work."""
    if result.get("deferred"):
        return
    records, skipped, unverified_pushed = _bounded_worktree_records(root, cfg)
    result["unfinished_worktrees"] = [
        {"path": item[0]["path"], "branch": item[0]["branch"], "reasons": item[1]}
        for item in records[:MAX_UNFINISHED_WORKTREES]
    ]
    result["unfinished_worktrees_truncated"] = max(
        0, len(records) - MAX_UNFINISHED_WORKTREES
    )
    if skipped:
        result["pull_request_check_skipped"] = skipped
    _worktree_actions(records, result)
    if unverified_pushed:
        result["actions"].append(
            f"Pull request lookup failed ({skipped}): {unverified_pushed} pushed "
            "branch(es) unverified; retry or name in .workingdir/OPEN.md"
        )


def _empty_result(include_paths):
    """Create the checkpoint result with optional path observations."""
    result = {
        "schema_version": 1,
        "enabled": False,
        "deferred": False,
        "due": False,
        "actions": [],
        "branch": "",
        "head": "",
        "changed_count": 0,
        "commit_due": False,
        "enforce_batch_scope": False,
        "publication_status": "disabled",
        "review_status": "not_requested",
    }
    if include_paths:
        result["public_paths"] = []
    return result


def _observe_worktree(root, cfg, event, include_paths, result, *, require_branch=True):
    """Record the branch, head and public changes and determine commit actions."""
    result["enabled"] = True
    result["review_status"] = (
        "not_observed" if cfg.get("require_checks", False) else "not_requested"
    )
    result["enforce_batch_scope"] = cfg.get("enforce_batch_scope", False)
    result["branch"] = _branch(root)
    head = _verified_head(root)
    result["head"] = head
    public = _worktree(root)
    result["changed_count"] = len(public)
    if include_paths:
        result["public_paths"] = sorted(public)
    result["commit_due"] = _commit_due(root, cfg, event, head, public)
    result["due"] = result["commit_due"]
    result["publication_status"] = "not_due"
    if result["due"] and require_branch:
        _require_checkpoint_branch(result["branch"], cfg)
    if result["due"]:
        result["actions"] = list(PUBLIC_ACTIONS)
    return head, public


def _verified_head(root):
    """Read HEAD and reject a malformed Git object ID."""
    return _resolve_ref(root, "HEAD")


def _commit_due(root, cfg, event, head, public):
    """Determine whether age, file count or the stop event requires a commit."""
    age = (
        time.time()
        - _git_numbers("show", _git(root, "show", "-s", "--format=%ct", head, "--"))[0]
        if head
        else cfg["commit_after_minutes"] * 60
    )
    due = bool(public) and (
        age >= cfg["commit_after_minutes"] * 60
        or len(public) >= cfg["commit_after_files"]
    )
    return due or (event == "stop" and cfg["on_stop"] and bool(public))


def _require_checkpoint_branch(branch, cfg):
    """Refuse checkpoint commits on protected or disallowed branches."""
    if not branch:
        raise CheckpointError("checkpoint due on detached HEAD")
    allowed = any(branch.startswith(prefix) for prefix in cfg["branch_prefixes"])
    if branch in {"main", "master", cfg["base"]} or not allowed:
        raise CheckpointError("checkpoint due on protected or nonallowed branch")


def _observe_publication(root, cfg, event, result):
    """Record publication actions for an eligible stop checkpoint."""
    if event != "stop" or not cfg["publish"] or not result["head"]:
        return
    _step("publication check")
    branch = result["branch"]
    allowed = any(branch.startswith(prefix) for prefix in cfg["branch_prefixes"])
    if not branch:
        raise CheckpointError("publication cannot be verified on detached HEAD")
    if branch in {"main", "master", cfg["base"]} or not allowed:
        if result["due"]:
            raise CheckpointError("checkpoint due on protected or nonallowed branch")
        if branch == cfg["base"]:
            _observe_base(root, cfg, result)
        return
    status, actions = _publication(root, cfg, branch, result["head"], result)
    result["publication_status"] = status
    result["actions"].extend(actions)


def _observe_base(root, cfg, result):
    """Observe whether the checkpoint head matches the configured remote base."""
    _validate_remote(_remote_url(root, cfg["remote"]), cfg["repository"], cfg["remote"])
    refs, _, base_ref = _remote_refs(root, cfg, cfg["base"])
    if base_ref not in refs:
        raise CheckpointError("configured remote base branch is missing")
    status, _ = _branch_publication(root, result["head"], refs[base_ref])
    states = {
        "pushed": "base_current",
        "due_push": "base_local_ahead",
        "remote_ahead": "base_remote_ahead",
        "diverged": "base_diverged",
    }
    result.update(
        publication_status=states[status],
        review_status="not_applicable",
        remote_head=refs[base_ref],
        base_head=refs[base_ref],
    )
    if status != "pushed":
        result["actions"].append(
            "Review and reconcile the protected base with its live remote; "
            "use a review branch for local work."
        )


def _validate_stability(root, head, public, result):
    """Refuse observations whose branch, head or public changes moved mid-check."""
    if _branch(root) != result["branch"] or _verified_head(root) != head:
        raise CheckpointError(
            "branch or HEAD changed during checkpoint observation; retry"
        )
    if not result["due"] and _worktree(root) != public:
        raise CheckpointError(
            "working tree changed during checkpoint observation; retry"
        )


def _inspect_enabled_checkpoint(root, cfg, event, include_paths, result):
    """Observe enabled checkout state, publication, and stop-only linked worktrees."""
    _step("current checkout")
    deferral = _detached_job_deferral(root, cfg)
    head, public = _observe_worktree(
        root, cfg, event, include_paths, result, require_branch=deferral is None
    )
    if deferral is not None:
        result.update(
            deferred=True,
            deferral=deferral,
            due=False,
            actions=[],
            publication_status="deferred_detached_job",
        )
        _validate_stability(root, head, public, result)
        return result
    _observe_publication(root, cfg, event, result)
    if event == "stop":
        _add_unfinished_worktrees(root, cfg, result)
    result["due"] = bool(result["actions"])
    _step("checkout stability")
    _validate_stability(root, head, public, result)
    return result


def _report_failure(result, error):
    """Keep earlier actions visible when a later stop read cannot be verified."""
    active = _STOP.budget
    reason = f"{active.phase}: {error}" if active else str(error)
    result["publication_status"] = "error"
    if active and active.phase in {
        "common Git directory",
        "open ledger",
        "worktree listing",
        "worktree activity",
        "checkout stability",
    }:
        had_actions = bool(result["actions"])
        result.update(enabled=True, due=True)
        result["actions"].append(
            f"Retry checkpoint after {reason}"[: common.MAX_ACTION_LENGTH]
        )
        if had_actions:
            return result
    result["error"] = reason
    return result


def inspect_checkpoint(root: Path, event: str, include_paths: bool = False) -> dict:
    """Inspect checkpoint obligations and return bounded structured diagnostics."""
    result = _empty_result(include_paths)
    if event not in {"tool", "stop"}:
        result.update(error="event must be tool or stop", publication_status="error")
        return result
    previous = _STOP.budget
    _STOP.budget = None
    try:
        if event == "stop":
            _STOP.budget = _stop_budget()
            _step("configuration")
        cfg = _config(root)
        if not cfg.get("enabled", False):
            if event == "stop":
                _add_unfinished_worktrees(root, cfg, result)
                result["due"] = bool(result["actions"])
            return result
        return _inspect_enabled_checkpoint(root, cfg, event, include_paths, result)
    except (CheckpointError, HookError, _BudgetExhausted, ValueError, OSError) as error:
        return _report_failure(result, error)
    finally:
        _STOP.budget = previous


def _prepare_native_session(args):
    """Bridge Go to the same bounded session implementation used by the Python adapter."""
    try:
        stopping = args.event == "stop"
        budget = _stop_budget() if stopping else HookBudget(5)
        raw = sys.stdin.buffer.read(MAX_OUTPUT + 1)
        if len(raw) > MAX_OUTPUT:
            raise ValueError("oversized checkpoint session input")
        payload = json.loads(raw)
        if not isinstance(payload, dict):
            raise TypeError("checkpoint session input must be an object")
        session_hash = prepare_checkpoint_session(
            payload, args.root.resolve(), budget, stopping
        )
        print(
            "PRAETOR_CHECKPOINT_SESSION=" + session_hash
        )  # caveman:not-applicable structured-protocol
        return 0
    except (CheckpointError, HookError, OSError, TypeError, ValueError) as error:
        print("checkpoint session: " + str(error)[:1000], file=sys.stderr)
        return 1


def main(argv=None):
    """Parse checkpoint arguments and emit the requested session or checkpoint result."""
    parser = argparse.ArgumentParser()
    parser.add_argument("--event", choices=("tool", "stop"), required=True)
    parser.add_argument("--root", type=Path, default=Path("."))
    parser.add_argument("--json", action="store_true")
    parser.add_argument("--marker", action="store_true")
    parser.add_argument("--include-paths", action="store_true")
    parser.add_argument("--prepare-session", action="store_true")
    args = parser.parse_args(argv)
    if args.prepare_session:
        return _prepare_native_session(args)
    result = inspect_checkpoint(args.root.resolve(), args.event, args.include_paths)
    line = json.dumps(result, sort_keys=True)
    print(
        "PRAETOR_CHECKPOINT_RESULT=" + line if args.marker else line
    )  # caveman:not-applicable structured-protocol
    return 0 if "error" not in result else 1


if __name__ == "__main__":
    sys.exit(main())
