"""Hook failure exception and missing-tool restore diagnostics."""

import os
import shutil
import sys
from pathlib import Path


class HookError(Exception):
    """An actionable local gate failure."""


# The bootstrap and failure diagnostics use the same repository-owned Lefthook pin.
LEFTHOOK_MODULE = "tools/lefthook"
LEFTHOOK = "github.com/evilmartians/lefthook/v2"
# Versions come from tool-floors.txt; Go tools retain their repository-owned pins.
TOOL_RESTORES = {
    "actionlint": "go install github.com/rhysd/actionlint/cmd/actionlint@v{floor}",
    "yamllint": "{python} -m pip install --require-hashes -r .config/hook-lint/requirements.txt",
    "shellcheck": (
        "download shellcheck v{floor} for your platform from "
        "https://github.com/koalaman/shellcheck/releases"
    ),
    "hadolint": (
        "install hadolint from a system package or "
        "https://github.com/hadolint/hadolint/releases"
    ),
    "lefthook": "go -C {module} install " + LEFTHOOK,
    "gosec": (
        "go -C {root_q} install -modfile=tools/go/go.mod "
        "github.com/securego/gosec/v2/cmd/gosec"
    ),
    "govulncheck": (
        "go -C {root_q} install -modfile=tools/go/go.mod "
        "golang.org/x/vuln/cmd/govulncheck"
    ),
}


def _shell_quote_path(value):
    """Quote a restore path for Command Prompt on Windows or the POSIX shell."""
    text = str(value)
    if os.name == "nt":
        return '"' + text + '"'
    return "'" + text.replace("'", "'\"'\"'") + "'"


def _module_restore_template(name, template, root, module):
    """Prefix the restore of a missing tools module before the install command that needs it."""
    if name == "lefthook" and not (module / "go.mod").is_file():
        module_file = "tools/lefthook/go.mod"
    elif (
        "-modfile=tools/go/go.mod" in (template or "")
        and not (root / "tools/go/go.mod").is_file()
    ):
        module_file = "tools/go/go.mod"
    else:
        return template
    return (
        f"restore {module_file} from version control (git restore -- {module_file}) "
        "and run: "
        + template
        + "; or install {name} at the floor in .config/lefthook/tool-floors.txt"
    )


def missing_tool_line(name, root=None, *, reason=None, floor=None):
    """Name the tool's failure and its restore source, keeping a supplied reason first."""
    template = TOOL_RESTORES.get(name)
    root = Path(__file__).resolve().parents[3] if root is None else Path(root)
    module = root / LEFTHOOK_MODULE
    template = _module_restore_template(name, template, root, module)
    if template is None or ("{floor}" in template and floor is None):
        template = (
            "read .config/lefthook/tool-floors.txt and install {name} for your platform"
        )
    quoted = {
        key: _shell_quote_path(value)
        for key, value in {
            "module": module,
            "python": sys.executable,
            "root_q": root,
        }.items()
    }
    restore = template.format(
        name=name,
        floor=floor,
        root=root,
        **quoted,
    )
    reason = reason or (
        f"Praetor: {name} not found on PATH; shared hook policy cannot run, call refused"
    )
    version = "version" if name == "lefthook" else "--version"
    return f"{reason}. Restore: {restore}; read-back: {name} {version}"


def require_tool(name):
    """Fail before starting a shared job when its tool is unavailable."""
    if shutil.which(name) is None:
        raise HookError(missing_tool_line(name))
