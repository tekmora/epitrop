"""Confined checkpoint policy loading and schema validation."""

import json
import os
import stat
from pathlib import Path

from checkpoint_base import (
    MAX_OUTPUT,
    REF_NAME,
    REPO_PART,
    CheckpointError,
    _valid_ref_name,
)

# Descriptor-relative opens are how the policy path is confined: each component is opened
# beneath the previous one and never through a link. Windows has no dir_fd support and no
# O_DIRECTORY or O_NOFOLLOW, so there the evaluator raised AttributeError before it read
# anything, and every checkpoint hook in an adopted repository failed.
DESCRIPTOR_RELATIVE = (
    os.open in os.supports_dir_fd
    and hasattr(os, "O_DIRECTORY")
    and hasattr(os, "O_NOFOLLOW")
)
POLICY_PARTS = (".config", "agent")
POLICY_FILE = "checkpoint.json"


def _policy_bytes(root):
    """Read the optional checkpoint policy using the platform's confined reader."""
    if DESCRIPTOR_RELATIVE:
        return _policy_bytes_relative(root)
    return _policy_bytes_checked(root)


def _policy_bytes_relative(root):
    """Read the policy through descriptor-relative opens, closing every descriptor here.

    One directory is held at a time: a parent is closed once its child is open, and the
    last one once the policy file is open or an open failed. The stream is opened with
    closefd=False and the descriptor closed below, because a wrap that fails (the policy
    path is a directory) leaves a descriptor it was meant to own open.
    """
    directories = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    try:
        directory = os.open(root, directories)
        try:
            for part in POLICY_PARTS:
                parent = directory
                directory = os.open(part, directories, dir_fd=parent)
                os.close(parent)
            descriptor = os.open(
                POLICY_FILE,
                os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                dir_fd=directory,
            )
        finally:
            os.close(directory)
        try:
            with open(descriptor, "rb", closefd=False) as stream:
                return _read_policy(stream)
        finally:
            os.close(descriptor)
    except FileNotFoundError:
        return None


def _redirects(info):
    """Whether an lstat result is a link, including a Windows junction or other reparse point."""
    attributes = getattr(info, "st_file_attributes", 0)
    return stat.S_ISLNK(info.st_mode) or bool(
        attributes & getattr(stat, "FILE_ATTRIBUTE_REPARSE_POINT", 0)
    )


def _policy_bytes_checked(root):
    """Read the policy where descriptor-relative opens are unavailable.

    Every component is inspected without following it and refused if it redirects or is not
    a directory, with the errors the descriptor path raises for the same layouts. The file is
    then opened and must be the file that was inspected. Unlike the descriptor path this
    detects a component replaced between inspection and open rather than preventing it; it
    is the confinement this platform's API allows.
    """
    path = Path(root)
    try:
        for index, part in enumerate(("",) + POLICY_PARTS):
            path = path / part if part else path
            info = os.lstat(path)
            if _redirects(info):
                raise OSError(f"checkpoint policy path component is a link: {index}")
            if not stat.S_ISDIR(info.st_mode):
                raise NotADirectoryError(
                    f"checkpoint policy path component is not a directory: {index}"
                )
        path = path / POLICY_FILE
        inspected = os.lstat(path)
        if _redirects(inspected):
            raise OSError("checkpoint configuration is a link")
        descriptor = os.open(path, os.O_RDONLY | getattr(os, "O_BINARY", 0))
    except FileNotFoundError:
        return None
    try:
        return _read_inspected(descriptor, inspected)
    finally:
        os.close(descriptor)


def _read_inspected(descriptor, inspected):
    """Read the policy from descriptor, which must be the file that was inspected.

    The caller keeps the descriptor and closes it: a wrap that fails (the policy path is a
    directory) leaves a descriptor it was meant to own open.
    """
    with open(descriptor, "rb", closefd=False) as stream:
        if not os.path.samestat(inspected, os.fstat(stream.fileno())):
            raise CheckpointError(
                "checkpoint configuration was replaced while it was read"
            )
        return _read_policy(stream)


def _read_policy(stream):
    """Read a regular policy file within the configured byte limit."""
    info = os.fstat(stream.fileno())
    if not stat.S_ISREG(info.st_mode) or info.st_size > MAX_OUTPUT:
        raise CheckpointError(
            "checkpoint configuration must be a regular file <= 1 MiB"
        )
    raw = stream.read(MAX_OUTPUT + 1)
    if len(raw) > MAX_OUTPUT:
        raise CheckpointError("checkpoint configuration exceeds 1 MiB")
    return raw


def _config(root):
    """Load and validate the checkpoint policy, disabling an absent policy."""
    try:
        raw = _policy_bytes(root)
        if raw is None:
            return {"enabled": False}
        pairs = []
        value = json.loads(
            raw, object_pairs_hook=lambda items: (pairs.append(items), dict(items))[1]
        )
    except (OSError, ValueError, RecursionError) as error:
        raise CheckpointError(
            "invalid or inaccessible checkpoint configuration"
        ) from error
    return _validate_config(value, pairs)


CONFIG_FIELDS = frozenset(
    {
        "version",
        "enabled",
        "commit_after_minutes",
        "commit_after_files",
        "on_stop",
        "publish",
        "remote",
        "base",
        "repository",
        "branch_prefixes",
        "require_pr",
    }
)
OPTIONAL_CONFIG_FIELDS = frozenset(
    {"enforce_batch_scope", "require_checks", "required_checks"}
)


def _validate_config(value, pairs):
    """Reject duplicate keys and malformed checkpoint policy fields."""
    if any(len(dict(items)) != len(items) for items in pairs):
        raise CheckpointError("checkpoint configuration contains duplicate keys")
    if (
        not isinstance(value, dict)
        or type(value.get("version")) is not int
        or value.get("version") != 1
    ):
        raise CheckpointError("checkpoint configuration requires version 1")
    if not CONFIG_FIELDS.issubset(value) or not set(value).issubset(
        CONFIG_FIELDS | OPTIONAL_CONFIG_FIELDS
    ):
        raise CheckpointError("checkpoint configuration has unknown or missing fields")
    if any(
        type(value[name]) is not bool
        for name in ("enabled", "on_stop", "publish", "require_pr")
    ):
        raise CheckpointError("checkpoint boolean fields must be booleans")
    _validate_review_policy(value)
    _validate_thresholds_and_refs(value)
    _validate_repository(value["repository"], value["branch_prefixes"])
    return value


def _accepted_policy_name(value, field):
    """Whether Git accepts the remote or base name of the policy.

    A disabled policy publishes nothing. Stop still reads both names for its linked worktrees, as
    one full ref that has to exist, and an unknown ref proves no landing. A check that cannot
    answer therefore stops nothing there; a name Git refuses stays refused.
    """
    try:
        return _valid_ref_name(value[field], remote=field == "remote")
    except CheckpointError:
        if value["enabled"]:
            raise
        return True


def _validate_thresholds_and_refs(value):
    """Validate checkpoint thresholds and check remote and base names in Git."""
    if (
        type(value["commit_after_minutes"]) is not int
        or not 1 <= value["commit_after_minutes"] <= 1440
        or type(value["commit_after_files"]) is not int
        or not 1 <= value["commit_after_files"] <= 1000
    ):
        raise CheckpointError("checkpoint thresholds are outside their bounds")
    for field in ("remote", "base"):
        if not _accepted_policy_name(value, field):
            raise CheckpointError(f"checkpoint {field} is not a valid Git name")
        # JSON can spell the same Git bytes in two ways; keep the one Git answers are read in.
        value[field] = os.fsdecode(os.fsencode(value[field]))


def _validate_repository(repo, prefixes):
    """Validate the forge repository name and allowed branch prefixes."""
    if (
        not isinstance(repo, str)
        or repo.count("/") != 1
        or any(
            item in {".", ".."} or not REPO_PART.fullmatch(item)
            for item in repo.split("/")
        )
        or not isinstance(prefixes, list)
        or not 1 <= len(prefixes) <= 32
        or any(
            not isinstance(item, str)
            or not REF_NAME.fullmatch(item)
            or not item.endswith("/")
            or ".." in item
            or "//" in item
            for item in prefixes
        )
    ):
        raise CheckpointError("checkpoint repository or branch_prefixes is malformed")


def _validate_review_policy(value):
    """Validate review booleans, required check names and their bounds."""
    for key in ("enforce_batch_scope", "require_checks"):
        if key in value and type(value[key]) is not bool:
            raise CheckpointError("checkpoint boolean fields must be booleans")
    names = value.get("required_checks", [])
    if (
        not isinstance(names, list)
        or len(names) > 64
        or any(
            not isinstance(name, str)
            or not 1 <= len(name) <= 200
            or name.strip() != name
            or any(ord(char) < 32 for char in name)
            for name in names
        )
    ):
        raise CheckpointError(
            "required_checks must contain at most 64 bounded check names"
        )
    if len(set(names)) != len(names):
        raise CheckpointError("required_checks contains duplicate names")
    if names and not value.get("require_checks", False):
        raise CheckpointError("required_checks requires require_checks")
    if value.get("require_checks", False) and not (
        value["publish"] and value["require_pr"]
    ):
        raise CheckpointError("require_checks requires publication and PR observation")
    if value.get("require_checks", False) and not names:
        raise CheckpointError(
            "require_checks requires a nonempty required_checks selection"
        )
