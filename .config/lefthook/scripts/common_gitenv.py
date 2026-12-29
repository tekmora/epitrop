"""Sanitized process environments for isolated Git hook commands."""

import os

from common_process import MANAGED_PROCESS_ENV
from common_tools import HookError

# The operating system already bounds a process environment, but the hook applies a lower
# deterministic ceiling before scanning it. Git propagates command-line `-c` values to hooks
# through GIT_CONFIG_COUNT plus indexed key/value variables or through GIT_CONFIG_PARAMETERS.
# Those settings select the outer push transport; they are not policy for nested fixture
# repositories and must not cross the isolated gate boundary.
MAX_PROCESS_ENV_ENTRIES = 4096
TRANSIENT_GIT_CONFIG_KEYS = ("GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS")
TRANSIENT_GIT_CONFIG_PREFIXES = ("GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_")


def index_env():
    """Environment for reading the index Git hands the hook, without the caller's `-c` config.

    Git names the index a commit will record through GIT_INDEX_FILE: `git commit -a` points it
    at index.lock and `git commit <path>` at a next-index-*.lock, both of which differ from
    .git/index while the hook runs. The pre-commit export must read that file, so only the
    command-line configuration is removed here; GIT_DIR, GIT_WORK_TREE and GIT_INDEX_FILE stay
    exactly as Git set them. clean_env() builds on this and also drops the repository selection.
    """
    env = dict(os.environ)
    if len(env) > MAX_PROCESS_ENV_ENTRIES:
        raise HookError(
            f"process environment exceeds {MAX_PROCESS_ENV_ENTRIES} entries"
        )
    # Scan a statically bounded snapshot. Removing the count and legacy aggregate disables the
    # Git config injection; removing every indexed value also keeps transport URLs and other
    # caller data out of descendant process environments.
    for key in tuple(env)[:MAX_PROCESS_ENV_ENTRIES]:
        if key in TRANSIENT_GIT_CONFIG_KEYS or key.startswith(
            TRANSIENT_GIT_CONFIG_PREFIXES
        ):
            env.pop(key, None)
    return env


def clean_env():
    """Remove inherited repository selection from the hook's index environment."""
    env = index_env()
    for key in (
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_COMMON_DIR",
        "GIT_OBJECT_DIRECTORY",
        "GIT_ALTERNATE_OBJECT_DIRECTORIES",
    ):
        env.pop(key, None)
    env.update(MANAGED_PROCESS_ENV)
    if len(env) > MAX_PROCESS_ENV_ENTRIES:
        raise HookError(
            f"process environment exceeds {MAX_PROCESS_ENV_ENTRIES} entries"
        )
    return env
