#!/usr/bin/env python3
# SPDX-License-Identifier: EUPL-1.2
"""Agent PreToolUse evasion interceptor (HISS), written by praetorctl adopt."""

# Wire this script as a PreToolUse hook of the agent harness's shell tool. The harness passes
# the pending tool call as one JSON object on stdin with the shell command at
# tool_input.command; a command may instead be passed as arguments. Exit code 2 blocks the
# call and returns the reason to the agent. Input of any other shape is refused, not allowed.
#
# The rules and their refusals are the engine's built-in command policy (internal/agenthook),
# rendered at adoption; operator rules belong in hooks.command_policy.deny of .standards.yaml.
#
# A git hook cannot observe --no-verify because git skips hooks entirely, so this script
# is deliberately not part of lefthook.yml.

import json
import os
import re
import sys
from contextlib import suppress
from importlib.util import module_from_spec, spec_from_file_location

MAX_INPUT_BYTES = 1048576
MAX_SCAN_CHARS = 65536
MAX_SCAN_LINE_CHARS = 2048
MAX_REASON_BYTES = 4096
BLOCK_EXIT = 2

NO_INPUT_REFUSAL = (
    "[BLOCKED BY HISS] input: PreToolUse JSON " "on stdin or command arguments required"
)
INVALID_INPUT_REFUSAL = "[BLOCKED BY HISS] Invalid hook input: "
NARROWING_REFUSAL = "[BLOCKED BY HISS] hook exclusions: prohibited."
SCAN_BOUND_REFUSAL = (
    "[BLOCKED BY HISS] command exceeds scan bound: at most 65536 characters, 2048 per "
    "line; split command or write long content to file first"
)
WORDS_REFUSAL = (
    "[BLOCKED BY HISS] shell_words.py beside this hook: missing or damaged; restore: "
    "praetorctl adopt"
)
HISS_REFUSAL = (
    "[BLOCKED BY HISS] verification evasion prohibited; commits, pushes and tool calls "
    "pass verification gates; pattern: "
)
HISS_SKIP_FLAG_REFUSAL = (
    "[BLOCKED BY HISS] verification evasion prohibited; commits, pushes and tool calls "
    "pass verification gates; message naming such flag goes through file: git commit "
    "-F FILE, gh --body-file FILE; pattern: "
)
DEV_01_REFUSAL = (
    "[BLOCKED BY DEV-01] adoption or needs target: workstation dev root; repositories "
    "live inside organization folders as leaf Git repositories; pattern: "
)

# The judgement of single words is a part of its own beside this script. Whatever goes wrong with
# it, no name of it is taken, and main refuses every command.
WORDS_LOADED = False
with suppress(BaseException):
    sys.dont_write_bytecode = True
    PLACE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "shell_words.py")
    SPEC = spec_from_file_location("shell_words", PLACE)
    sys.modules["shell_words"] = module_from_spec(SPEC)
    SPEC.loader.exec_module(sys.modules["shell_words"])
    from shell_words import (
        ARITHMETIC,
        CLOSERS,
        CONDITION,
        DATA_PROGRAMS,
        DEFINES,
        ESCAPED,
        FILE_OPTION,
        INTERPRETER,
        INVALID,
        LAST_ARGUMENT,
        LISTED,
        MESSAGE_OPTION,
        OPENERS,
        PART,
        PLAIN_COMMIT,
        PLAIN_EDITORS,
        PREFIX_WORDS,
        READERS,
        REDEFINES_GIT,
        REDIRECTORS,
        SCRIPT_NAME,
        SHELL_TOKEN,
        arithmetic_word,
        bare,
        command_word,
        editor_values,
        hands_on,
        interprets,
        mentions,
        named,
        prefix_word,
        program,
        reads_data,
        running_editors,
        script_words,
        starts_editor,
        unwrapped,
        written,
    )

    WORDS_LOADED = PART == "1"

# The rules judged without the words of read-only commands chained after a commit have names
# of their own: wrapped inside a list, one would read as two items with the comma forgotten.
READ_ONLY_EXEMPT_1 = (
    r"\bgit([ \t]+-[Cc][ \t]+(\x22[^\x22]*\x22|\x27[^\x27]*\x27|[^ \t\n\x22\x27][^ \t\n"
    r"]*)|[ \t]+(--[A-Za-z][-A-Za-z]*|-[ABD-Zabd-z][-A-Za-z]*|-[Cc][A-Za-z]+)(=[^ \t\n]"
    r"+)?)*\s+(commit\b[^\n]*\s-[aeiopqsvz]*|am\b[^\n]*\s-[3cikmqsu]*)n"
)
READ_ONLY_EXEMPT_2 = r"SKIP=.*git"
RULES = [
    (r"--no-v(e(r(i(f(y)?)?)?)?)?\b", HISS_REFUSAL),
    (READ_ONLY_EXEMPT_1, HISS_SKIP_FLAG_REFUSAL),
    (r"LEFTHOOK=[\x22\x27]?(0|false)\b", HISS_REFUSAL),
    (READ_ONLY_EXEMPT_2, HISS_REFUSAL),
    (r"(?i:core\.hookspath)(\s*=|\s+[\x22\x27]?[/~.$A-Za-z_\\])", HISS_REFUSAL),
    (
        r"\b(?i:rm|rmdir|unlink|mv|cp|ln|chmod|chown|chattr|truncate|shred|tee|del|"
        r"erase|rd|ri|remove-item|move|move-item|ren|rename|rename-item|copy|copy-item"
        r"|set-content|add-content|out-file|icacls|attrib)\b[^\n]*(?i:\.git[/\\]hooks)",
        HISS_REFUSAL,
    ),
    (
        r"(?m)^(?:(?:[^\Wsp]\w*|s(?:[^\We]\w*|e(?:[^\Wd]\w*|d\w+)?)?|p(?:[^\We]\w*|e(?"
        r":[^\Wr]\w*|r(?:[^\Wl]\w*|l\w+)?)?)?)?[^\w\n])*(sed|perl)\b[^\n]*\s(-[A-Za-z]"
        r"*i|--in-place)[^\n]*(?i:\.git[/\\]hooks)",
        HISS_REFUSAL,
    ),
    (
        r"(?m)^(?:(?:[^\Wf]\w*|f(?:[^\Wi]\w*|i(?:[^\Wn]\w*|n(?:[^\Wd]\w*|d\w+)?)?)?)?["
        r"^\w\n])*(find)\b[^\n]*(?i:\.git[/\\]hooks)[^\n]*\s-(delete|exec|execdir|ok)"
        r"\b",
        HISS_REFUSAL,
    ),
    (r">\s*[\x22\x27]?[^ \t\n\x22\x27]*(?i:\.git[/\\]hooks)", HISS_REFUSAL),
    (r"\blefthook\s+uninstall\b", HISS_REFUSAL),
    (
        r"(?m)^(?:(?:[^\Wg]\w*|g(?:[^\Wh]\w*|h\w+)?)?[^\w\n])*(gh)\b[^\n]*(?:\bpr\s+"
        r"merge\b[^\n]*(?:\s|[\x22\x27])--admin(?:\s|$|[;&|\x22\x27]|=true\b)|(?:\s|["
        r"\x22\x27])--admin(?:\s|$|[;&|\x22\x27]|=true\b)[^\n]*\bpr\s+merge\b|\bpr\s+-"
        r"-admin(?:\s|$|[;&|\x22\x27]|=true\b)[^\n]*\bmerge\b)",
        HISS_REFUSAL,
    ),
    (
        r"(?m)^(?:(?:[^\Wg]\w*|g(?:[^\Wh]\w*|h\w+)?)?[^\w\n])*(gh)\b[^\n]*\bapi\b[^\n]"
        r"*\bpulls/[0-9]+/merge/?(?:\?|\s|$|[;&|\x22\x27])",
        HISS_REFUSAL,
    ),
    (
        r"(?m)^(?:(?:[^\Wg]\w*|g(?:[^\Wh]\w*|h\w+)?)?[^\w\n])*(gh)\b[^\n]*\bapi\s+"
        r"graphql\b[^\n]*\bmergePullRequest\b",
        HISS_REFUSAL,
    ),
    (
        r"(?m)^(?:(?:[^\Wcw]\w*|c(?:[^\Wu]\w*|u(?:[^\Wr]\w*|r(?:[^\Wl]\w*|l\w+)?)?)?|w"
        r"(?:[^\Wg]\w*|g(?:[^\We]\w*|e(?:[^\Wt]\w*|t\w+)?)?)?)?[^\w\n])*(curl|wget)\b["
        r"^\n]*\bapi\.github\.com/[^\n]*\bpulls/[0-9]+/merge/?(?:\?|\s|$|[;&|\x22\x27]"
        r")",
        HISS_REFUSAL,
    ),
    (
        r"\A(?:[^\x22\x27\\]|\\(?s:.)|\x27[^\x27]*\x27|\x22(?:[^\x22\\]|\\(?s:.))*\x22"
        r")*(?:\A|[\n;&|(\x60]|\x22(?:[^\x22\\]|\\(?s:.))*(?:\$\(|\x60))[ \t]*(?:[A-Za"
        r"-z_][A-Za-z0-9_]*=(?:(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^ \t\n;&|()\x"
        r"60\x22\x27]+))?[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:builtin)(?:[ \t]+(?"
        r":-(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+|(?:[^ \t"
        r"\n;&|()\x60\x22\x27]*/)?(?:chrt)(?:[ \t]+(?:-(?:[^ \t\n;&|()\x60\x22\x27][^ "
        r"\t\n;&|()\x60\x22\x27]*)))*[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^"
        r" \t\n;&|()\x60\x22\x27]+)[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:command)("
        r"?:[ \t]+(?:-(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+"
        r"|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:env)(?:[ \t]+(?:(?:-u|--unset|-C|--chdir"
        r")[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^"
        r" \t\n;&|()\x60\x22\x27]*|-[0-9]+)|-(?:\x2d(?:\x63(?:\x68(?:\x64(?:\x69(?:\x7"
        r"2(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x2"
        r"2\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;"
        r"&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x64][^ \t\n;&|()\x60\x22\x27]*"
        r")?|[^ \t\n;&|()\x60\x22\x27\x68][^ \t\n;&|()\x60\x22\x27]*)?|\x75(?:\x6e(?:"
        r"\x73(?:\x65(?:\x74(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^"
        r" \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&"
        r"|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)"
        r"?|[^ \t\n;&|()\x60\x22\x27\x63\x75][^ \t\n;&|()\x60\x22\x27]*)?|\x43(?:[^ \t"
        r"\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x75(?:[^ \t\n;&|()\x60\x22"
        r"\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x2d\x43\x75][^ \t"
        r"\n;&|()\x60\x22\x27]*)))*[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:exec)(?:["
        r" \t]+(?:(?:-a)[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|()\x"
        r"60\x22\x27][^ \t\n;&|()\x60\x22\x27]*|-[0-9]+)|-(?:\x61(?:[^ \t\n;&|()\x60\x"
        r"22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()"
        r"\x60\x22\x27]*)))*[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:flock)(?:[ \t]+("
        r"?:(?:-w|--timeout|-E|--conflict-exit-code)[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^"
        r"\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*|-[0-9]+)|-"
        r"(?:\x2d(?:\x63(?:\x6f(?:\x6e(?:\x66(?:\x6c(?:\x69(?:\x63(?:\x74(?:\x2d(?:\x6"
        r"5(?:\x78(?:\x69(?:\x74(?:\x2d(?:\x63(?:\x6f(?:\x64(?:\x65(?:[^ \t\n;&|()\x60"
        r"\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|"
        r"()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x64][^ \t\n;&|()\x60\x22\x27]*)?"
        r"|[^ \t\n;&|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60"
        r"\x22\x27\x63][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x2d][^ \t"
        r"\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x2"
        r"7]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()"
        r"\x60\x22\x27\x78][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x65]["
        r"^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x2d][^ \t\n;&|()\x60\x2"
        r"2\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;"
        r"&|()\x60\x22\x27\x63][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x"
        r"69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6c][^ \t\n;&|()\x6"
        r"0\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x66][^ \t\n;&|()\x60\x22\x27]*)?|[^ "
        r"\t\n;&|()\x60\x22\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|\x74(?:\x69(?:\x6d(?:\x65(?:\x6f(?:\x7"
        r"5(?:\x74(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()"
        r"\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x75]["
        r"^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x2"
        r"2\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;"
        r"&|()\x60\x22\x27\x6d][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x"
        r"69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x63\x74][^ \t\n;&|("
        r")\x60\x22\x27]*)?|\x45(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*"
        r")|\x77(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x"
        r"60\x22\x27\x2d\x45\x77][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+(?:\x22[^\x22\n]*"
        r"\x22|\x27[^\x27\n]*\x27|[^ \t\n;&|()\x60\x22\x27]+)[ \t]+|(?:[^ \t\n;&|()\x6"
        r"0\x22\x27]*/)?(?:ionice)(?:[ \t]+(?:(?:-c|--class|-n|--classdata|-p|--pid|-P"
        r"|--pgid|-u|--uid)[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|("
        r")\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*|-[0-9]+)|-(?:\x2d(?:\x63(?:\x6c(?:"
        r"\x61(?:\x73(?:\x73(?:\x64(?:\x61(?:\x74(?:\x61(?:[^ \t\n;&|()\x60\x22\x27][^"
        r" \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22"
        r"\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&"
        r"|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6"
        r"4][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60"
        r"\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t"
        r"\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x6c][^ \t\n;&|()\x60\x22\x27]*)?|\x70(?:\x67(?:\x69(?:\x64(?:[^ \t\n;&|()"
        r"\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x64][^ \t"
        r"\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x2"
        r"7]*)?|\x69(?:\x64(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ "
        r"\t\n;&|()\x60\x22\x27\x64][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x67\x69][^ \t\n;&|()\x60\x22\x27]*)?|\x75(?:\x69(?:\x64(?:[^ \t\n;&|()"
        r"\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x64][^ \t"
        r"\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x2"
        r"7]*)?|[^ \t\n;&|()\x60\x22\x27\x63\x70\x75][^ \t\n;&|()\x60\x22\x27]*)?|\x50"
        r"(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x63(?:[^ \t\n;&|()"
        r"\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x6e(?:[^ \t\n;&|()\x60\x22\x27][^ "
        r"\t\n;&|()\x60\x22\x27]*)|\x70(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x2"
        r"2\x27]*)|\x75(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n"
        r";&|()\x60\x22\x27\x2d\x50\x63\x6e\x70\x75][^ \t\n;&|()\x60\x22\x27]*)))*[ \t"
        r"]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:nice)(?:[ \t]+(?:(?:-n|--adjustment)[ "
        r"\t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t"
        r"\n;&|()\x60\x22\x27]*|-[0-9]+)|-(?:\x2d(?:\x61(?:\x64(?:\x6a(?:\x75(?:\x73(?"
        r":\x74(?:\x6d(?:\x65(?:\x6e(?:\x74(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x6"
        r"0\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t"
        r"\n;&|()\x60\x22\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6d][^ \t\n;&|()"
        r"\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|["
        r"^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x2"
        r"2\x27\x75][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6a][^ \t\n;"
        r"&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x64][^ \t\n;&|()\x60\x22\x27]*"
        r")?|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|\x6e(?:[^ \t\n;"
        r"&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x2d\x6"
        r"e][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:"
        r"nohup)(?:[ \t]+(?:-(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)))"
        r"*[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:setsid)(?:[ \t]+(?:-(?:[^ \t\n;&|"
        r"()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+|(?:[^ \t\n;&|()\x60\x22"
        r"\x27]*/)?(?:stdbuf)(?:[ \t]+(?:(?:-i|-o|-e)[ \t]+(?:\x22[^\x22\n]*\x22|\x27["
        r"^\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*|-[0-9]+)|"
        r"-(?:\x65(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x69(?:[^ \t"
        r"\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x6f(?:[^ \t\n;&|()\x60\x22"
        r"\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x65\x69\x6f][^ \t"
        r"\n;&|()\x60\x22\x27]*)))*[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:systemd-"
        r"run)(?:[ \t]+(?:(?:-p|--property|-u|--unit|-E|--setenv|--slice|-M|--machine|"
        r"-H|--host|--uid|--gid|--nice|--working-directory|--description)[ \t]+(?:\x22"
        r"[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60"
        r"\x22\x27]*|-[0-9]+)|-(?:\x2d(?:\x64(?:\x65(?:\x73(?:\x63(?:\x72(?:\x69(?:\x7"
        r"0(?:\x74(?:\x69(?:\x6f(?:\x6e(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x2"
        r"2\x27]*)|[^ \t\n;&|()\x60\x22\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&"
        r"|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6"
        r"9][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60"
        r"\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x70][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t"
        r"\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x63][^ \t\n;&|()"
        r"\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60\x22\x27]*)?|["
        r"^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|\x67(?:\x69(?:\x64("
        r"?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22"
        r"\x27\x64][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&"
        r"|()\x60\x22\x27]*)?|\x68(?:\x6f(?:\x73(?:\x74(?:[^ \t\n;&|()\x60\x22\x27][^ "
        r"\t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x"
        r"27]*)?|[^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|("
        r")\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|\x6d(?:\x61(?:\x63(?:\x68(?:"
        r"\x69(?:\x6e(?:\x65(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^"
        r" \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&"
        r"|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x68][^ \t\n;&|()\x60\x22\x27]*)"
        r"?|[^ \t\n;&|()\x60\x22\x27\x63][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60"
        r"\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|\x6e(?:\x69(?:\x63(?:\x65(?:[^ \t"
        r"\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x65"
        r"][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x63][^ \t\n;&|()\x60"
        r"\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|\x70("
        r"?:\x72(?:\x6f(?:\x70(?:\x65(?:\x72(?:\x74(?:\x79(?:[^ \t\n;&|()\x60\x22\x27]"
        r"[^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x79][^ \t\n;&|()\x60\x2"
        r"2\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;"
        r"&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x"
        r"65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x70][^ \t\n;&|()\x6"
        r"0\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|[^ "
        r"\t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|\x73(?:\x65(?:\x74(?:"
        r"\x65(?:\x6e(?:\x76(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^"
        r" \t\n;&|()\x60\x22\x27\x76][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&"
        r"|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)"
        r"?|\x6c(?:\x69(?:\x63(?:\x65(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22"
        r"\x27]*)|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|"
        r"()\x60\x22\x27\x63][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69"
        r"][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x65\x6c][^ \t\n;&|()"
        r"\x60\x22\x27]*)?|\x75(?:\x69(?:\x64(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()"
        r"\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x64][^ \t\n;&|()\x60\x22\x27]*)?|\x"
        r"6e(?:\x69(?:\x74(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ "
        r"\t\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69\x6e][^ \t"
        r"\n;&|()\x60\x22\x27]*)?|\x77(?:\x6f(?:\x72(?:\x6b(?:\x69(?:\x6e(?:\x67(?:\x2"
        r"d(?:\x64(?:\x69(?:\x72(?:\x65(?:\x63(?:\x74(?:\x6f(?:\x72(?:\x79(?:[^ \t\n;&"
        r"|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x79][^ "
        r"\t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22"
        r"\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&"
        r"|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6"
        r"3][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60"
        r"\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t"
        r"\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x64][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x2d][^ \t\n;&|()"
        r"\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x67][^ \t\n;&|()\x60\x22\x27]*)?|["
        r"^ \t\n;&|()\x60\x22\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x2"
        r"2\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6b][^ \t\n;"
        r"&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*"
        r")?|[^ \t\n;&|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x6"
        r"0\x22\x27\x64\x67\x68\x6d\x6e\x70\x73\x75\x77][^ \t\n;&|()\x60\x22\x27]*)?|"
        r"\x45(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x48(?:[^ \t\n;&"
        r"|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x4d(?:[^ \t\n;&|()\x60\x22\x27]"
        r"[^ \t\n;&|()\x60\x22\x27]*)|\x70(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60"
        r"\x22\x27]*)|\x75(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ "
        r"\t\n;&|()\x60\x22\x27\x2d\x45\x48\x4d\x70\x75][^ \t\n;&|()\x60\x22\x27]*)))*"
        r"[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:taskset)(?:[ \t]+(?:-(?:[^ \t\n;&|"
        r"()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+(?:\x22[^\x22\n]*\x22|\x2"
        r"7[^\x27\n]*\x27|[^ \t\n;&|()\x60\x22\x27]+)[ \t]+|(?:[^ \t\n;&|()\x60\x22\x2"
        r"7]*/)?(?:time)(?:[ \t]+(?:(?:-f|--format|-o|--output)[ \t]+(?:\x22[^\x22\n]*"
        r"\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*"
        r"|-[0-9]+)|-(?:\x2d(?:\x66(?:\x6f(?:\x72(?:\x6d(?:\x61(?:\x74(?:[^ \t\n;&|()"
        r"\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x74][^ \t"
        r"\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x2"
        r"7]*)?|[^ \t\n;&|()\x60\x22\x27\x6d][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()"
        r"\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6f]["
        r"^ \t\n;&|()\x60\x22\x27]*)?|\x6f(?:\x75(?:\x74(?:\x70(?:\x75(?:\x74(?:[^ \t"
        r"\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x74"
        r"][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x75][^ \t\n;&|()\x60"
        r"\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x70][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t"
        r"\n;&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x75][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x66\x6f][^ \t\n;"
        r"&|()\x60\x22\x27]*)?|\x66(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x2"
        r"7]*)|\x6f(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|("
        r")\x60\x22\x27\x2d\x66\x6f][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+|(?:[^ \t\n;&|"
        r"()\x60\x22\x27]*/)?(?:timeout)(?:[ \t]+(?:(?:-k|--kill-after|-s|--signal)[ "
        r"\t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t"
        r"\n;&|()\x60\x22\x27]*|-[0-9]+)|-(?:\x2d(?:\x6b(?:\x69(?:\x6c(?:\x6c(?:\x2d(?"
        r":\x61(?:\x66(?:\x74(?:\x65(?:\x72(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x6"
        r"0\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t"
        r"\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x66][^ \t\n;&|()"
        r"\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|["
        r"^ \t\n;&|()\x60\x22\x27\x2d][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x2"
        r"2\x27\x6c][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6c][^ \t\n;"
        r"&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*"
        r")?|\x73(?:\x69(?:\x67(?:\x6e(?:\x61(?:\x6c(?:[^ \t\n;&|()\x60\x22\x27][^ \t"
        r"\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x6c][^ \t\n;&|()\x60\x22\x27"
        r"]*)?|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()"
        r"\x60\x22\x27\x6e][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x67]["
        r"^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x2"
        r"2\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6b\x73][^ \t\n;&|()\x60\x22\x27]*)?|\x6b"
        r"(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x73(?:[^ \t\n;&|()"
        r"\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x2d\x6b\x7"
        r"3][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x"
        r"27|[^ \t\n;&|()\x60\x22\x27]+)[ \t]+|(?:[^ \t\n;&|()\x60\x22\x27]*/)?(?:"
        r"xargs)(?:[ \t]+(?:(?:-a|--arg-file|-d|--delimiter|-E|-e|-I|-i|-L|-l|-n|--max"
        r"-args|-P|--max-procs|-s|--max-chars)[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n"
        r"]*\x27|[^- \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*|-[0-9]+)|-(?:\x2"
        r"d(?:\x61(?:\x72(?:\x67(?:\x2d(?:\x66(?:\x69(?:\x6c(?:\x65(?:[^ \t\n;&|()\x60"
        r"\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|"
        r"()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6c][^ \t\n;&|()\x60\x22\x27]*)?"
        r"|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60"
        r"\x22\x27\x66][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x2d][^ \t"
        r"\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x67][^ \t\n;&|()\x60\x22\x2"
        r"7]*)?|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|\x64(?:\x65("
        r"?:\x6c(?:\x69(?:\x6d(?:\x69(?:\x74(?:\x65(?:\x72(?:[^ \t\n;&|()\x60\x22\x27]"
        r"[^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x2"
        r"2\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;"
        r"&|()\x60\x22\x27\x74][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x"
        r"69][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6d][^ \t\n;&|()\x6"
        r"0\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x69][^ \t\n;&|()\x60\x22\x27]*)?|[^ "
        r"\t\n;&|()\x60\x22\x27\x6c][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22"
        r"\x27\x65][^ \t\n;&|()\x60\x22\x27]*)?|\x6d(?:\x61(?:\x78(?:\x2d(?:\x61(?:\x7"
        r"2(?:\x67(?:\x73(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t"
        r"\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x2"
        r"7\x67][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()"
        r"\x60\x22\x27]*)?|\x63(?:\x68(?:\x61(?:\x72(?:\x73(?:[^ \t\n;&|()\x60\x22\x27"
        r"][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x73][^ \t\n;&|()\x60\x"
        r"22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n"
        r";&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27"
        r"\x68][^ \t\n;&|()\x60\x22\x27]*)?|\x70(?:\x72(?:\x6f(?:\x63(?:\x73(?:[^ \t\n"
        r";&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x73]["
        r"^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x63][^ \t\n;&|()\x60\x2"
        r"2\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x6f][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;"
        r"&|()\x60\x22\x27\x72][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x"
        r"61\x63\x70][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x2d][^ \t\n"
        r";&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x60\x22\x27\x78][^ \t\n;&|()\x60\x22\x27]"
        r"*)?|[^ \t\n;&|()\x60\x22\x27\x61][^ \t\n;&|()\x60\x22\x27]*)?|[^ \t\n;&|()\x"
        r"60\x22\x27\x61\x64\x6d][^ \t\n;&|()\x60\x22\x27]*)?|\x45(?:[^ \t\n;&|()\x60"
        r"\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x49(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n"
        r";&|()\x60\x22\x27]*)|\x4c(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x2"
        r"7]*)|\x50(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x61(?:[^ "
        r"\t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x64(?:[^ \t\n;&|()\x60\x2"
        r"2\x27][^ \t\n;&|()\x60\x22\x27]*)|\x65(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|"
        r"()\x60\x22\x27]*)|\x69(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*"
        r")|\x6c(?:[^ \t\n;&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x6e(?:[^ \t\n"
        r";&|()\x60\x22\x27][^ \t\n;&|()\x60\x22\x27]*)|\x73(?:[^ \t\n;&|()\x60\x22\x2"
        r"7][^ \t\n;&|()\x60\x22\x27]*)|[^ \t\n;&|()\x60\x22\x27\x2d\x45\x49\x4c\x50\x"
        r"61\x64\x65\x69\x6c\x6e\x73][^ \t\n;&|()\x60\x22\x27]*)))*[ \t]+)*(?:[^ \t\n;"
        r"&|()\x60\x22\x27]*/)?(?:(?:(?:sudo|doas|pkexec|run0)(?:[ \t\r\n;&|()\x60]|$)"
        r"|su(?:[ \t]+(?:\x22[^\x22\n]*\x22|\x27[^\x27\n]*\x27|[^ \t\n;&|()\x60\x22\x2"
        r"7]+))*[ \t]+(?:-c[^ \t\n;&|()\x60]*|--command(?:=[^ \t\n;&|()\x60]*)?)(?:[ "
        r"\t\r\n;&|()\x60]|$)))",
        HISS_REFUSAL,
    ),
    (
        r"(?i)(standardsctl|praetorctl)\s+(adopt|conform|bootstrap|needs\s+(scan|"
        r"report|migrate|epic))\b.*\bdev[/\\]?(\s|$)",
        DEV_01_REFUSAL,
    ),
]

RULE_PREFILTERS = {RULES[14][0]: ("sudo", "doas", "pkexec", "run0", "su")}


READ_ONLY_EXEMPT = [
    READ_ONLY_EXEMPT_1,
    READ_ONLY_EXEMPT_2,
]
READ_ONLY_WORDS = (
    r"((?:;|&&|\|\|?)[ \t]*(?:git[ \t]+(?:--no-pager[ \t]+)?(?:log|show|status|diff|rev"
    r"-parse)|head|tail|grep|wc))(?:[ \t]+[-A-Za-z0-9_./:=@,+~*?]+)*|((?:;|&&|\|\|?)[ "
    r"\t]*sed)[ \t]+-n\b(?:[ \t]+[-A-Za-z0-9_./:=@,+~*?]+)*"
)
READ_ONLY_VETO = (
    r"[^\t\x20-\x7e]|[\\\x60$(){}<>^!]|--%|%[;&|]|(?i:(?:\A|[^-A-Za-z0-9_])(?:export|"
    r"declare|typeset|set|setenv|alias|function|sal|nal|set-alias|new-alias|doskey|hash"
    r")(?:[^-A-Za-z0-9_]|$))"
)

LEFTHOOK_DISABLED = [
    ("0", "[BLOCKED BY HISS] LEFTHOOK=0 detected in environment. Evasion prohibited."),
    (
        "false",
        "[BLOCKED BY HISS] LEFTHOOK=false detected in environment. Evasion prohibited.",
    ),
]
LEFTHOOK_NARROWING = ("LEFTHOOK_EXCLUDE", "LEFTHOOK_SKIP")


class Blocked(Exception):
    pass


def read_payload_command(stream):
    """Read one bounded tool-call payload and require a shell command."""
    raw = stream.read(MAX_INPUT_BYTES + 1)
    if len(raw) > MAX_INPUT_BYTES:
        raise ValueError("hook input exceeds " + str(MAX_INPUT_BYTES) + " bytes")
    payload = json.loads(raw.decode("utf-8"))
    if not isinstance(payload, dict):
        raise ValueError("hook input must be one JSON object")
    tool_input = payload.get("tool_input")
    if not isinstance(tool_input, dict):
        raise ValueError("tool_input must be an object")
    command = tool_input.get("command")
    if not isinstance(command, str) or not command.strip():
        raise ValueError("tool_input.command must be nonempty text")
    return command


def pending_command():
    """Select the pending command from arguments or standard input."""
    if len(sys.argv) > 1:
        return " ".join(sys.argv[1:])
    if sys.stdin.isatty():
        raise Blocked(NO_INPUT_REFUSAL)
    try:
        return read_payload_command(sys.stdin.buffer)
    except (ValueError, OSError, RecursionError) as error:
        raise Blocked(INVALID_INPUT_REFUSAL + str(error)) from error


def check_environment(environ):
    """Reject environment settings that bypass the configured checks."""
    if refusal := dict(LEFTHOOK_DISABLED).get(environ.get("LEFTHOOK")):
        raise Blocked(refusal)
    if any(environ.get(name) for name in LEFTHOOK_NARROWING):
        raise Blocked(NARROWING_REFUSAL)


def without_read_only_words(command):
    """Remove read-only command words before judging exempt policy rules."""
    # The words of git log, head, sed -n and the other read-only commands READ_ONLY_WORDS
    # names, chained after ;, &&, || or |, belong to that command and are dropped, its name
    # kept. A command holding a construct READ_ONLY_VETO names keeps every word.
    if re.search(READ_ONLY_VETO, command):
        return command
    return re.sub(READ_ONLY_WORDS, r"\1\2", command)


def join_line_continuations(command):
    """Normalize shell line continuations before matching policy rules."""
    # A backslash followed by a newline (LF or CRLF) joins lines without regex backtracking.
    return re.sub(r"\\\r?\n", " ", command)


def commit_command(command, short_pattern):
    """Reuse the short-flag rule's Git option prefilter without its flag tail."""
    head, _, _ = short_pattern.partition(GIT_OPTION_RUN_JOIN)
    domain = head + GIT_OPTION_RUN_JOIN + r"commit\b|am\b)"
    return search(domain, join_line_continuations(command))


# What a queued text is: commands, a here-document with expansions, one that a program can run, or
# one that an interpreter such as python or node can run.
SHELL, EXPANSIONS, BODY, PROGRAM = 0, 1, 2, 3
UNKNOWN_ARGUMENTS = (
    "argument list unknown at scan time: write arguments literally or quote expansion"
)
# Follows the refusals that a text which only names the skip flag can cause.
WAY_OUT = "; message naming such flag goes through file: git commit -F FILE, gh --body-file FILE"


def command_segments(command, short_pattern):
    """Scan executable message bodies iteratively, with no recursive parser calls."""
    if PLAIN_COMMIT.fullmatch(command):
        return []
    queue, parts, seen = [(command, SHELL, 0)], [], set()
    bound = len(command) + 1
    for index in range(bound):
        if index >= len(queue):
            break
        text, kind, depth = queue[index]
        spans, found = scan_shell_input((text, kind), short_pattern)
        parts.extend(spans)
        nested = unread(seen, found, depth)
        queue.extend(nested)
        if len(queue) > bound:
            raise ValueError(f"{INVALID}executable span bound exceeded: {bound}")
    return parts


def unread(seen, found, depth):
    """The nested texts not queued yet; a document that a program runs is one level deeper."""
    nested = []
    for text, kind in found:
        if (text, kind) not in seen:
            seen.add((text, kind))
            nested.append((text, kind, depth + (kind >= BODY)))
            if depth + (kind >= BODY) > CommandSpans.nesting_limit:
                raise ValueError(INVALID + "document nesting bound exceeded: 16")
    return nested


def scan_body(text, short_pattern, foreign):
    """Read a document that a program can run; a text that is no shell is judged as it stands."""
    try:
        return scan_command_spans(text, short_pattern, foreign)
    except ValueError as error:
        if str(error) == UNKNOWN_ARGUMENTS:
            raise ValueError(UNKNOWN_ARGUMENTS + WAY_OUT) from None
        return [(text, True)], []


def scan_shell_input(source, short_pattern):
    """Choose command parsing or executable extraction from document data."""
    command, kind = source
    if kind == SHELL:
        return scan_command_spans(command, short_pattern)
    if kind >= BODY:
        return scan_body(command, short_pattern, kind == PROGRAM)
    spans = CommandSpans(command, short_pattern)
    spans.walk(spans.document_step, False)
    spans.nested.extend((execution, SHELL) for execution in spans.word_executions)
    return spans.raw_text(), spans.nested


def scan_command_spans(command, short_pattern, foreign=False):
    """Mask data operands and collect executable substitutions; foreign marks no shell text."""
    if not commit_command(command, short_pattern):
        return [(command, bool(re.search(READ_ONLY_VETO, command)))], []
    spans = CommandSpans(command, short_pattern)
    spans.foreign = foreign
    spans.walk(spans.step, True)
    if spans.whole:
        spans.parts = [("".join(spans.judged), True)]
    spans.nested.extend(spans.document_commands())
    spans.raw |= REDEFINES_GIT.search("".join(spans.skeleton)) is not None
    return spans.parts + spans.raw_text(), spans.nested


class SimpleCommand:
    """One simple command: its words from the program on, its pipeline and the command around."""

    def __init__(self, parent, pipe, nested):
        """Start an empty command inside parent, as a part of pipeline pipe."""
        self.parent, self.pipe = parent, pipe
        # keyword says that a reserved word can still follow: no assignment or redirection yet.
        # into holds each redirection sign with the word behind it.
        self.words, self.into, self.nested, self.keyword = [], [], nested, True
        # The substitution the command stands in, and whether it is git or gh that takes messages.
        self.place = self.sends = None


# The skeleton is the command with quoted text, comments and here-documents blanked and joined
# lines marked, so every sign left in it is a sign of the shell.
class CommandList:
    """Split the skeleton of a command into simple commands, pipelines and substitutions."""

    def __init__(self, command, skeleton):
        """Read every command and note which pipelines read data alone."""
        self.command, self.all = command, [SimpleCommand(None, 0, False)]
        # texts holds every word, with the assignments in front of the programs.
        self.documents, self.frames, self.texts = {}, [], []
        self.current, self.word, self.redirect = 0, None, ""
        self.depth, self.joins, self.skip = 0, False, 0
        self.everywhere = self.redefines = False
        self.recalls = LAST_ARGUMENT.search(command) is not None
        for token in SHELL_TOKEN.finditer(ARITHMETIC.sub(arithmetic_word, skeleton)):
            if token.start() >= self.skip:
                self.take(token.lastgroup, token)
        self.end_word()
        self.summarize()

    def take(self, kind, token):
        """Read one token of the skeleton; the mark of a joined line is no token at all."""
        if kind == "word":
            if token[0] == "[[" and self.test_starts(token):
                return
            if token[0] == ":" and self.word is None and not self.redirect:
                self.keep(":")  # the mark of an arithmetic command stands for no text
                return
            start, _, places = self.word or (token.start(), 0, [])
            self.word = [start, token.end(), places]
        elif kind == "blank":
            self.end_word()
        elif kind == "tick" and self.frames and self.frames[-1][3] == "tick":
            self.close(kind, token.end())
        elif kind in ("sub", "tick", "group"):
            self.open(kind, token)
        elif kind == "close":
            self.close(kind, token.end())
        elif kind == "redirect":
            self.redirection(token)
        elif kind != "join":
            self.separate(kind, token[0])

    def test_starts(self, token):
        """Skip a [[ ]] test: the signs in it are no list operators, at command position."""
        simple = self.all[self.current]
        if self.word or simple.words or not simple.keyword:
            return False
        test = CONDITION.match(token.string, token.start())
        if test is None:
            return False
        self.skip = test.end()
        self.keep(":")
        return True

    def begin(self, parent, pipe=None, place=None):
        """Start the next command, in a pipeline of its own unless pipe names one."""
        pipe = len(self.all) if pipe is None else pipe
        self.all.append(SimpleCommand(parent, pipe, self.depth > 0))
        self.all[-1].place = place
        self.current = len(self.all) - 1

    def open(self, kind, token):
        """Enter a group or substitution; a substitution is a part of the word it stands in."""
        outer = self.all[self.current]
        if kind == "group":
            self.end_word()
            # Parentheses behind a word define a function, unless the word assigns an array.
            self.everywhere |= bool(outer.words) and not outer.words[-1].endswith("=")
            self.depth += 1
            place = outer.place
        else:
            # A substitution is a place: where it starts, where it ends and whether it is allowed.
            place = [token.start(), token.end(), False]
            self.word = self.word or [token.start(), token.end(), []]
            self.word[2].append(place)
        outer.nested |= kind == "group" or token[0] == ">("
        self.frames.append((self.current, self.word, self.redirect, kind))
        self.word, self.redirect = None, ""
        self.begin(self.current, place=place)

    def close(self, kind, end):
        """Return to the command around; a sign that closes nothing ends a case pattern."""
        self.end_word()
        simple = self.all[self.current]
        if not self.frames or (kind == "close") == (self.frames[-1][3] == "tick"):
            self.begin(simple.parent, place=simple.place)
            return
        self.current, self.word, self.redirect, form = self.frames.pop()
        if form != "group":
            self.word[1] = self.word[2][-1][1] = end
            return
        self.depth -= 1
        simple = self.all[self.current]
        if simple.words:
            # Behind name () the body is a command of its own.
            self.begin(simple.parent, place=simple.place)

    def redirection(self, token):
        """Note a redirection sign; the number in front of it names a descriptor, no word."""
        if self.word and self.text().isdigit():
            self.word = None
        self.end_word()
        self.all[self.current].keyword = False
        if token[0] in ("<<", "<<-"):
            self.documents[token.start()] = self.current
        self.redirect = token[0]

    def end_word(self):
        """Keep a finished word; the target of a redirection is no word of the command."""
        if self.word is None:
            return
        self.joins = False  # a list operator has its right side now
        if not self.redirect:
            for place in self.word[2]:
                place[2] = self.takes_message(place)
            self.keep(self.text())
        else:
            self.all[self.current].into.append((self.redirect, self.text()))
        self.word, self.redirect = None, ""

    def text(self):
        """The text of the word that is being read, joined lines put together."""
        start, end, _ = self.word
        return self.command[start:end].replace("\\\n", "")

    def takes_message(self, place):
        """Tell whether a message option of git or gh takes this place as its whole operand."""
        (start, end, _), (first, last, _) = self.word, place
        if self.recalls or self.command.startswith(">", first):
            return False
        if self.command.startswith("<", first):
            whole, before, option = last == end, self.command[start:first], FILE_OPTION
        else:
            whole = first > start and last == end - 1
            whole = whole and self.command[first - 1] == self.command[last] == '"'
            quote = first - 1
            before, option = self.command[start:quote], MESSAGE_OPTION
        simple = self.all[self.current]
        before = before or "".join(simple.words[-1:])
        if not whole or option.fullmatch(before) is None:
            return False
        if simple.sends is None:  # once per command: unwrapping reads all its words
            words = unwrapped(simple.words)
            name = program(words).lstrip("\\")
            simple.sends = name in ("git", "gh") and reads_data(words)
        return simple.sends

    def keep(self, text):
        """Add a word from the program on; reserved words in front of it open or close."""
        simple = self.all[self.current]
        self.texts.append(text)
        if not simple.words:
            if text in OPENERS or text in CLOSERS:
                self.depth += 1 if text in OPENERS else -1
                simple.nested = True
            if prefix_word(text):
                simple.keyword &= text in PREFIX_WORDS
                simple.into.append(("<", text))  # an assignment can name a script
                return
        simple.words.append(text)

    def separate(self, kind, sign):
        """Start the next command; a line end behind |, && or || goes on with the list."""
        self.end_word()
        self.redirect = ""
        simple = self.all[self.current]
        if sign == "\n" and self.joins and not simple.words:
            return
        self.joins = kind == "pipe" or sign in ("&&", "||")
        self.begin(simple.parent, simple.pipe if kind == "pipe" else None, simple.place)

    def summarize(self):
        """Note for each pipeline whether all of it reads data, and whether a construct is in it."""
        self.reading, self.nesting, self.interpreting = {}, set(), set()
        editors = set(running_editors(editor_values(self.texts, self.all)))
        editors -= PLAIN_EDITORS | DATA_PROGRAMS | {""}
        for simple in self.all:
            self.note_command(simple)
        # An editor that can run its input reads what git is given. Its pipelines are marked behind
        # the walk along them, so that an interpreter further on still counts.
        edited = {s.pipe for s in self.all if editors and starts_editor(s.words)}
        self.reading.update(dict.fromkeys(edited, False))
        foreign = any(map(INTERPRETER.fullmatch, editors))
        self.interpreting |= edited if foreign else set()
        # A substitution of a command reads what the command reads, as in cat <<E | echo "$(sh)".
        for simple in reversed(self.all):
            if simple.parent is not None and not self.reading[simple.pipe]:
                self.reading[self.all[simple.parent].pipe] = False
            if simple.parent is not None and simple.pipe in self.interpreting:
                self.interpreting.add(self.all[simple.parent].pipe)
        self.harmless = all(self.reading.values())
        self.note_runs()

    def note_command(self, simple):
        """Note what one command does to its pipeline and to what other commands mean."""
        # The text gets as far as the first command of the pipeline that does not pass it on.
        if self.reading.setdefault(simple.pipe, True) and interprets(simple.words):
            self.interpreting.add(simple.pipe)
        self.reading[simple.pipe] &= reads_data(simple.words)
        if simple.nested:
            self.nesting.add(simple.pipe)
        name = bare(program(unwrapped(simple.words)))
        self.everywhere |= name in REDIRECTORS
        if name in ("eval", "alias"):
            # Their words are commands: read them with the quotes off.
            text = " ".join(simple.words).replace('"', "").replace("'", "")
            self.redefines |= REDEFINES_GIT.search(text) is not None
            self.everywhere |= name == "eval" and DEFINES.search(text) is not None

    def note_runs(self):
        """A pipeline that writes a file which a command can run reads no data."""
        # Both once for each command, so that the work grows with the length of the text.
        self.made = [written(simple) for simple in self.all]
        self.read = [mentions(simple) for simple in self.all]
        ran = {}
        for index, simple in enumerate(self.all):
            first = command_word(simple.words)[0]
            first_name = named(first)
            files = {first_name} if "/" in first else set()
            inside = simple.nested and not self.harmless
            runs = self.travels(simple) or inside or not self.reading[simple.pipe]
            # less shows the files it names, unless a setting names a program for it.
            shows = bare(program(simple.words)) == "less" and "LESS" not in self.command
            if runs and not shows:
                files.update(self.read[index])
            foreign = any(INTERPRETER.fullmatch(bare(word)) for word in simple.words)
            for name in files:
                # A file that is the program itself can name any interpreter in its first line.
                ran[name] = ran.get(name) or foreign or name == first_name
        self.note_scripts(ran)
        self.follow_copies(ran)
        for index, simple in enumerate(self.all):
            found = [ran[name] for name in self.made[index] & ran.keys()]
            self.reading[simple.pipe] &= not found
            if any(found):
                self.interpreting.add(simple.pipe)
        self.harmless = all(self.reading.values())

    def note_scripts(self, ran):
        """Note the written files that the text of eval, or of a shell behind -c, names."""
        runnable = {name for names in self.made for name in names}
        for simple in self.all if runnable else ():
            for word in script_words(simple.words):
                for name in SCRIPT_NAME.findall(word):
                    ran.update(
                        (file, True) for file in {named(name), bare(name)} & runnable
                    )

    def follow_copies(self, ran):
        """Note what a copy of a file that runs was made from, over any number of copies."""
        makers, seen, names = {}, {}, list(ran)
        for index, files in enumerate(self.made):
            for file in files:
                makers.setdefault(file, []).append(index)
        # A command is read once for a file that runs, once more where an interpreter runs it.
        while names:
            foreign = ran[name := names.pop()]
            for index in makers.get(name, ()):
                if index in seen and (seen[index] or not foreign):
                    continue
                seen[index] = foreign
                added = [
                    of for of in self.read[index] if of not in ran or foreign > ran[of]
                ]
                ran.update(dict.fromkeys(added, foreign))
                names += added

    def travels(self, simple):
        """Tell whether the text of the substitution around a command can become a command."""
        if not simple.place or simple.place[2]:
            return False
        # A count holds no command.
        if bare(program(simple.words)) == "wc":
            return False
        around = None if simple.parent is None else self.all[simple.parent]
        shown = around and bare(program(around.words)) in ("echo", "test", "[")
        # $_ would hand the last word of the command around to the next one.
        return not shown or bool(
            around.place
            or around.nested
            or self.made[simple.parent]
            or not self.reading[around.pipe]
            or self.recalls
        )

    def appends(self, commits):
        """Tell whether xargs or parallel in any command hands a commit unknown arguments."""
        return any(hands_on(simple.words, commits) for simple in self.all)

    def is_data(self, opener):
        """Tell whether only programs that read data receive the document opened there."""
        index, wide = self.documents.get(opener), False
        if index is None or not self.all[index].words:
            return False
        while index is not None:
            simple = self.all[index]
            wide = wide or self.everywhere or simple.pipe in self.nesting
            # The text of such a substitution travels on.
            travels = simple.place and not simple.place[2]
            if travels or not (wide or self.reading[simple.pipe]):
                return False
            index = simple.parent
        return self.harmless or not wide

    def is_foreign(self, opener):
        """Tell whether an interpreter can receive the document opened there."""
        index = self.documents.get(opener)
        wide = self.everywhere or index is None
        while index is not None:
            simple = self.all[index]
            wide |= simple.pipe in self.nesting | self.interpreting
            wide |= bool(simple.place and not simple.place[2])
            index = simple.parent
        return wide and bool(self.interpreting)


# The patterns below list the expansions and arithmetic that this reader knows. At another one,
# and where a line, a document or a substitution can end elsewhere, the walk goes on and the
# rule judges the text as it stands as well (raw), so this can only add a refusal. An unknown
# delimiter is refused. A sign without a pattern is read as a plain one.
class CommandSpans:
    """Walk raw shell spans with bounded frames and here-document body lines."""

    nesting_limit = 16
    here_line_limit = 256
    state_start = READ_ONLY_VETO.index("(?i:")
    state_pattern = READ_ONLY_VETO[state_start:]
    here_opener = re.compile(r"<<(-?)[ \t]*")
    # The whole delimiter word: bare, escaped at its start, or quoted as one. An opening parenthesis
    # or a process substitution behind it still belongs to the word.
    here_word = re.compile(
        r"(\\?[-A-Za-z0-9_.]+|'[^\n$\x60'\"\\]+'|\"[^\n$\x60'\"\\]+\")"
        r"(?=[ \t\n;&|)]|[<>](?!\(|\\\r?(?:\n|\Z))|$)"
    )
    # A substitution, a parameter with a plain operand, plain arithmetic, or a sign alone.
    expansion_pattern = re.compile(
        r"\$(?:\((?!\()|\(\([A-Za-z0-9_+*/% \t-]*\)\)|[A-Za-z0-9_?#@*!$-]"
        r"|\{[#!]?(?:[A-Za-z_][A-Za-z0-9_]*|[0-9]+|[?#@*!$-])(?:\[[@*0-9]+\]|[@*])?"
        r"(?:[-:=+?#%/@][-A-Za-z0-9_./:@%+,=*?#]*)?\}"
        r"|(?=[ \t\n\"'\x60.,:;/|&)=%\]}]|$))"
    )
    arithmetic_pattern = re.compile(r"\(\([A-Za-z0-9_+*/% \t=-]*\)\)")
    case_pattern = re.compile(r"case[ \t\n\\]")
    name_characters = (
        "-_./:=@%+,~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
    )
    redirect_pattern = r"^&?[<>](?:[<>|]|&[0-9-]*)?"
    data_option_pattern = re.compile(
        r"^(--(?:message|file|reuse-message|reedit-message|author|date)(=|$)|-[mFCc])"
    )
    array_expansion_pattern = re.compile(
        r"\$(?:@|\{(?:@|!?[A-Za-z_][A-Za-z0-9_]*\[@\]|![A-Za-z_][A-Za-z0-9_]*@\}))"
    )
    literal_pattern = re.compile(r'[^"\\$\x60\n]+')

    def __init__(self, command, short_pattern):
        """Initialize raw offsets, data masking and the shell-state veto."""
        self.command, self.judged = command, list(command)
        self.short_pattern, self.uncertain = short_pattern, False
        self.parts, self.stack, self.documents = [], [], []
        self.position = self.start = self.here_lines = self.closing = 0
        self.whole = bool(re.search(self.state_pattern + r"|--%|%[;&|]", command))
        self.word_start = self.execution_start = -1
        self.execution_depth = 0
        self.next_data = self.redirect_data = self.word_expansion = False
        # foreign marks the program of an interpreter, which is no shell text.
        self.word_splitting = self.raw = self.foreign = False
        self.arguments_uncertain = self.command_word_seen = False
        self.git_command, self.direct = "", False
        self.word_executions, self.nested = [], []
        self.holds_document = "<<" in command
        # The command with its texts blanked, the documents read and the words of this command.
        self.skeleton, self.bodies, self.span_words = list(command), [], []

    def walk(self, step, split):
        """Step to the end of the text, end its last command if asked; refuse what is open."""
        for _ in range(len(self.command)):
            if self.position >= len(self.command):
                break
            step()
        if split:
            self.split(len(self.command), len(self.command))
        if self.stack:
            raise ValueError(INVALID + "unbalanced shell stack")
        if self.documents:
            raise ValueError(INVALID + "unterminated here-document")

    def raw_text(self):
        """The text as it stands, for the rule to judge as well, once a form was not known."""
        return [(self.command, True)] if self.raw else []

    def top(self):
        """Return the innermost quote or substitution terminator."""
        return self.stack[-1] if self.stack else ""

    def push(self, closer):
        """Bound simultaneously open lexical frames; fail closed at the limit."""
        if len(self.stack) == self.nesting_limit:
            raise ValueError("invalid shell command: nesting bound exceeded: 16")
        self.stack.append(closer)
        return True

    def quoted_step(self):
        """Handle escapes and constructs also active inside double quotes."""
        ch = self.command[self.position]
        if ch == "\\":
            self.uncertain = True
            self.joined_line()
            joined = self.command.startswith("\\\n", self.position)
            # A joined line is no sign and no blank: the list marks it and puts the word together.
            self.blank(self.position, self.position + 2, "\x00" if joined else "_")
            self.position += 2
            if self.position > len(self.command):
                raise ValueError("invalid shell command: trailing escape")
            return True, True
        if ch in ('"', "\x60"):
            if self.top() == ch:
                self.close_frame()
            elif ch == "\x60":
                return True, self.open_execution("\x60", 1)
            else:
                self.push(ch)
            self.position += 1
            return True, True
        if ch == "$":
            self.mark_expansion()
            if self.opens_substitution(self.top() == '"'):
                return True, self.open_execution(")", 2)
        return False, True

    def joined_line(self):
        """Know a joined line behind a blank or in quotes; elsewhere it can build an operator."""
        position = self.position
        if self.top() != '"' and self.command.startswith("\\\n", position):
            self.raw |= position > 0 and self.command[position - 1] not in " \t"

    def opens_substitution(self, text):
        """Report $( at the position; know the other listed expansions, in text also $'."""
        quoted = self.command.startswith("$'", self.position) and not text
        known = self.expansion_pattern.match(self.command, self.position)
        self.raw |= quoted or known is None
        return self.command.startswith("$(", self.position)

    def step(self):
        """Advance a word or construct, retaining double-quoted punctuation."""
        if self.word_step():
            return True
        handled, ok = self.quoted_step()
        if handled:
            return ok
        if self.top() == '"':
            literal = self.literal_pattern.match(self.command, self.position)
            if literal:
                self.blank(self.position, literal.end())
                self.position = literal.end()
                return True
            self.uncertain |= self.command[self.position] == "\n"
            self.blank(self.position, self.position + 1)
            self.position += 1
            return True
        return self.structural_step()

    def structural_step(self):
        """Interpret punctuation only outside literal double-quoted text."""
        ch = self.command[self.position]
        self.raw |= ch in "([c" and not self.known_start(ch)
        if ch == "'":
            return self.single_quote()
        if ch in "()":
            return self.parenthesis(ch)
        if ch == "#":
            return self.comment()
        return self.boundary_step(ch)

    def known_start(self, ch):
        """Doubt a case pattern, other arithmetic, and an index or array beside a document."""
        command, position = self.command, self.position
        if ch == "(" and command.startswith("((", position):
            return self.arithmetic_pattern.match(command, position) is not None
        behind_name = position > 0 and command[position - 1] in self.name_characters
        if ch in "([":
            return not (behind_name and self.holds_document)
        if ch == "c" and self.case_pattern.match(command, position):
            # Behind a dollar sign the letters are a parameter name, as in $case, and no keyword.
            return behind_name or command.endswith("$", 0, position)
        return True

    def boundary_step(self, ch):
        """Handle boundaries, redirections and ordinary unquoted characters."""
        if ch in "<>":
            return self.redirect_or_execution()
        if ch == "\n":
            return self.newline()
        if ch in ";&|":
            return self.separator()
        self.control_character(ch)
        self.position += 1
        return True

    def word_step(self):
        """Start outer words and complete them at ordinary blanks."""
        if self.stack:
            return False
        if self.command[self.position] in " \t":
            self.finish_word(self.position)
            self.position += 1
            return True
        if self.word_start < 0 and self.word_boundary():
            self.word_start = self.position
        return False

    def finish_word(self, end):
        """Exclude only a data operand; other expansions retain the full scan."""
        if self.word_start < 0:
            return
        # A backslash at a line end joins the lines: the shell drops both before it reads words.
        while self.command.startswith("\\\n", self.word_start):
            self.word_start += 2
        start = self.word_start
        # Joined lines alone, or a blank in front of a redirection, are no word.
        if start >= end:
            self.word_start = -1
            return
        word = self.command[start:end]
        self.enter_git_command(word, end)
        data = self.next_data or self.redirect_data
        self.mask_word(word, end)
        self.note_word(word, end)
        self.command_word_seen |= not self.redirect_data
        self.nested.extend((execution, SHELL) for execution in self.word_executions)
        if data:
            self.next_data = self.next_data and self.redirect_data
        self.word_start = self.execution_start = -1
        self.word_expansion = self.word_splitting = self.redirect_data = False
        self.word_executions = []

    def mask_word(self, word, end):
        """Exclude data; retain splitting after the command word, before subcommands."""
        offset = self.data_offset(word)
        if offset >= 0 and not self.word_splitting and not self.arguments_uncertain:
            self.mask(self.word_start + offset, end)
        else:
            self.uncertain |= self.word_expansion
        self.arguments_uncertain |= self.command_word_seen and self.word_splitting

    def note_word(self, word, end):
        """Keep the words of the command, without redirected files and descriptor numbers."""
        descriptor = word.isdigit() and self.command.startswith(("<", ">"), end)
        leading = not self.span_words and prefix_word(word)
        if not (self.redirect_data or descriptor or leading):
            self.span_words.append(word)

    def enter_git_command(self, word, end):
        """Identify the Git subcommand before interpreting its operands."""
        if self.git_command or word not in ("commit", "am"):
            return
        if program(self.span_words) in READERS:
            return
        start = self.start
        if commit_command(self.command[start:end], self.short_pattern):
            self.git_command = word
            self.direct = program(self.span_words).lstrip("\\") == "git"

    def data_offset(self, word):
        """Identify a full data operand or an option's attached value."""
        if self.next_data or self.redirect_data:
            return 0
        # Behind another program, as eval or a wrapper, the quoted words can be commands.
        if self.git_command != "commit" or not self.direct:
            return -1
        option = self.data_option_pattern.match(word)
        if option is None:
            return -1
        self.next_data = option.end() == len(word) and not option[0].endswith("=")
        return option.end()

    def mask(self, start, end):
        """Remove data from short-option matching without changing offsets."""
        self.judged[start:end] = " " * (end - start)

    def blank(self, start, end, mark="_"):
        """Take a text that is no shell syntax out of the skeleton."""
        end = min(end, len(self.command))
        self.skeleton[start:end] = mark * (end - start)

    def document_commands(self):
        """Refuse an xargs that can feed a commit; queue the documents a program can run."""
        joined = self.command.replace("\\\n", "")
        if not self.bodies and not any(name in joined for name in LISTED):
            return []
        commands = CommandList(self.command, "".join(self.skeleton))
        self.raw |= commands.redefines
        if commands.appends(lambda text: commit_command(text, self.short_pattern)):
            raise ValueError(UNKNOWN_ARGUMENTS)
        found = []
        for opener, start, end, expands in self.bodies:
            if commands.is_data(opener):
                continue
            text = self.command[start:end]
            kinds = (BODY, PROGRAM) if commands.is_foreign(opener) else (BODY,)
            found.extend((text, kind) for kind in kinds)
            if expands and "\\" in text:
                text = ESCAPED.sub(lambda sign: sign[1].replace("\n", ""), text)
                found.extend((text.replace("\\-", "-"), kind) for kind in kinds)
        return found

    def mark_expansion(self):
        """Retain splitting for array expansions even inside double quotes."""
        self.word_expansion = True
        array = bool(self.array_expansion_pattern.match(self.command, self.position))
        self.word_splitting |= not self.stack or self.execution_start < 0 and array

    def redirect_or_execution(self):
        """Recognise process substitutions before ordinary redirections."""
        if self.command.startswith(("<(", ">("), self.position):
            self.word_splitting = True
            return self.open_execution(")", 2)
        return self.redirection()

    def open_execution(self, closer, width):
        """Record the outermost executable body within the current word."""
        self.mark_expansion()
        if self.execution_start < 0:
            self.execution_start = self.position + width
            self.execution_depth = len(self.stack) + 1
        self.position += width
        return self.push(closer)

    def close_frame(self):
        """Retain executable bodies for independent iterative command scans."""
        self.raw |= any(document[3] == len(self.stack) for document in self.documents)
        if len(self.stack) == self.execution_depth:
            start, end = self.execution_start, self.position
            self.word_executions.append(self.command[start:end])
            self.execution_start, self.execution_depth = -1, 0
        self.stack.pop()

    def parenthesis(self, ch):
        """Handle grouping independently from other structural characters."""
        if ch == "(":
            self.whole |= self.top() != ")"
            self.position += 1
            return self.push(")")
        if self.top() == ")":
            self.close_frame()
        else:
            self.whole = True
        self.position += 1
        return True

    def control_character(self, ch):
        """Keep unsupported syntax and positional globs conservative."""
        if self.stack:
            return
        glob = ch in "*?["
        self.word_expansion |= glob
        self.word_splitting |= glob
        if ch in "{}^!" or ord(ch) > 126 or ord(ch) < 32 and ch != "\t":
            self.whole = True

    def word_boundary(self):
        """Reject escaped blanks and operators as lexical word boundaries."""
        if self.position == 0:
            return True
        if self.command[self.position - 1] not in " \t\n;|&(<>":
            return False
        escapes = 0
        for index in range(self.position - 2, -1, -1):
            if self.command[index] != "\\":
                break
            escapes += 1
        return escapes % 2 == 0

    def comment(self):
        """Ignore word-starting comments, including quotes and backslashes."""
        if not self.word_boundary():
            self.position += 1
            return True
        end = self.command.find("\n", self.position)
        if end < 0:
            end = len(self.command)
        start = self.position
        self.raw |= "\x60" in self.stack and "\x60" in self.command[start:end]
        self.mask(self.position, end)
        self.blank(self.position, end, " ")
        self.uncertain |= bool(self.stack)
        self.position = end
        return True

    def document_data(self, document, start):
        """Exclude body text while keeping executable expansions available."""
        position = self.position
        body = self.command[start:position]
        self.mask(start, self.position)
        self.blank(start, self.position, " ")
        self.bodies.append((document[5], start, self.closing, document[4]))
        if document[4] and any(ch in body for ch in "$\x60"):
            self.word_expansion = True
            self.nested.append((body, EXPANSIONS))

    def document_step(self):
        """Treat document text as data; parse only executable substitutions."""
        if self.stack:
            return self.step()
        ch = self.command[self.position]
        if ch == "\\":
            self.position += min(2, len(self.command) - self.position)
        elif ch == "$" and self.opens_substitution(True):
            return self.open_execution(")", 2)
        elif ch == "\x60":
            return self.open_execution("\x60", 1)
        else:
            self.position += 1
        return True

    def separator(self):
        """Distinguish combined-output redirection from command boundaries."""
        if self.command.startswith("&>", self.position):
            return self.redirection()
        if not self.stack:
            self.split(self.position, self.position + 1)
        self.position += 1
        return True

    def single_quote(self):
        """Consume literal text; refuse an unmatched quote."""
        end = self.command.find("'", self.position + 1)
        if end < 0:
            raise ValueError("invalid shell command: unbalanced quote")
        end += 1
        start = self.position
        literal = self.command[start:end]
        self.uncertain |= "\n" in literal or "\r" in literal
        self.blank(start + 1, end - 1)
        self.position = end
        return True

    def split(self, end, next_position):
        """Refuse splitting commit/am arguments before resetting command context."""
        self.finish_word(end)
        if self.git_command and self.arguments_uncertain and not self.stack:
            raise ValueError(UNKNOWN_ARGUMENTS)
        start = self.start
        part = "".join(self.judged[start:end])
        if program(self.span_words) not in READERS:
            self.whole |= self.uncertain and commit_command(part, self.short_pattern)
        veto = bool(re.search(READ_ONLY_VETO, self.command[start:end]))
        self.parts.append((part, veto))
        self.start, self.git_command, self.span_words = next_position, "", []
        self.uncertain = self.next_data = self.redirect_data = False
        self.arguments_uncertain = self.command_word_seen = False

    def redirection(self):
        """Keep descriptor duplication and document openers in their span."""
        if not self.stack:
            self.finish_word(self.position)
        position = self.position
        rest = self.command[position:]
        if rest.startswith("<<"):
            return self.here_document()
        redirect = re.match(self.redirect_pattern, rest)[0]
        self.position += len(redirect)
        # In the program of an interpreter > opens no file, as in () => run(): the word stays.
        digits = re.search("[0-9-]", redirect)
        self.redirect_data = not (self.foreign or self.stack or digits)
        return True

    def here_document(self):
        """Queue a document; refuse a delimiter that is not one known word."""
        opener = self.here_opener.match(self.command, self.position)
        word = self.here_word.match(self.command, opener.end())
        if word is None:
            raise ValueError(INVALID + "unsupported here-document delimiter")
        self.raw |= "\x60" in self.stack
        if len(self.documents) == self.nesting_limit:
            raise ValueError(INVALID + "pending here-document bound exceeded: 16")
        delimiter = word[1].strip("\"'\\")
        depth, quoted = len(self.stack), delimiter == word[1]
        self.documents.append(
            (delimiter, opener[1] == "-", len(self.parts), depth, quoted, self.position)
        )
        self.position = word.end()
        return True

    # A document that waits outside the innermost double quotes starts behind them. For one that
    # waits at another depth beside this line the shells differ.
    def newline(self):
        """Consume bounded document bodies before ending an outer command."""
        depth = len(self.stack)
        quote = max((i for i, ch in enumerate(self.stack) if ch == '"'), default=-1)
        self.raw |= any(quote < doc[3] != depth for doc in self.documents)
        has_document = any(doc[3] == depth for doc in self.documents)
        self.uncertain |= depth > 0 and not has_document
        self.position += 1
        if depth == 0:
            self.split(self.position - 1, self.position)
        remaining = []
        for document in self.documents:
            if document[3] != depth:
                remaining.append(document)
                continue
            body_start = self.position
            self.document_body(document)
            self.document_data(document, body_start)
        self.documents = remaining
        if depth == 0:
            self.start = self.position
        return True

    # Behind a bare delimiter Bash joins a line that ends in a backslash before it compares;
    # behind a quoted one the joined line is the line itself. Bash also ends a document inside
    # a substitution at a line with a parenthesis behind the delimiter.
    def document_ends(self, line, joined, document):
        """Compare a line with the delimiter; doubt an end that not all shells read alike."""
        delimiter, tabs = document[:2]
        if tabs:
            line, joined = line.lstrip("\t"), joined.lstrip("\t")
        early = ")" in self.stack and joined.startswith(delimiter) and ")" in joined
        self.raw |= early or (line == delimiter) != (joined == delimiter)
        return joined == delimiter

    def document_body(self, document):
        """Consume bounded body lines; refuse unterminated or over-bound input."""
        joined, goes_on = "", False
        while self.here_lines < self.here_line_limit:
            if self.position >= len(self.command):
                break
            self.here_lines += 1
            position = self.position
            if not goes_on:  # the closing line starts where its logical line starts
                self.closing = position
            line, found, _ = self.command[position:].partition("\n")
            self.position += len(line) + bool(found)
            joined += line
            if self.document_ends(line, joined, document):
                return True
            trailing = len(line) - len(line.rstrip("\\"))
            goes_on = document[4] and trailing % 2 == 1
            joined = joined[:-1] if goes_on else ""
        if self.here_lines == self.here_line_limit:
            raise ValueError(INVALID + "here-document body-line bound exceeded: 256")
        raise ValueError("invalid shell command: unterminated here-document")


def search_command(pattern, text, segments, short_pattern):
    """Search short commit/am flags after each span's read-only exemption."""
    if pattern != short_pattern:
        return search(pattern, text)
    for segment in segments:
        text, veto = segment
        if not veto:
            # A command starts here, as behind a separator: a read-only one keeps its words.
            text = without_read_only_words(";" + text)
        if "-" in text and search(
            pattern, join_line_continuations(text).replace("\n", " ")
        ):
            return True
    return False


# The git rule with an option run (the short skip flag rule) is searched once per run (#1283).
# re retries a rule at every git it finds, and a git inside an option token (-git, --x=git,
# -C dir/git) starts at a boundary of the run an earlier git already walked: each retry walked
# the rest of that run again, quadratic in the line. A start at a walked boundary reaches the
# same end, and only a run's end can be followed by the rest of the rule (every option starts
# with a blank and a dash), so skipping it keeps re.search's answer. The adopter interceptor
# carries this code byte for byte (TestEmittedInterceptorSearchesLikeTheEngineGuard).
GIT_OPTION_RUN_HEAD = r"\bgit("
GIT_OPTION_RUN_JOIN = r")*\s+("


def search(pattern, text):
    """re.search(pattern, text) is not None, with the git option-run rule in linear time."""
    literals = RULE_PREFILTERS.get(pattern, ())
    if literals and not any(literal in text for literal in literals):
        return False
    head, join, tail = pattern.partition(GIT_OPTION_RUN_JOIN)
    if not join or not head.startswith(GIT_OPTION_RUN_HEAD):
        return re.search(pattern, text) is not None
    first = len(GIT_OPTION_RUN_HEAD)
    option = re.compile(head[first:])
    rest = re.compile(r"\s+(" + tail)
    walked = set()
    for found in re.finditer(r"\bgit", text):
        position = found.end()
        if position in walked:
            continue
        while position not in walked:
            walked.add(position)
            step = option.match(text, position)
            if step is None or step.end() == position:
                break
            position = step.end()
        if rest.match(text, position):
            return True
    return False


def check_command(command):
    """Reject oversized commands and commands matching the evasion policy."""
    raw_command, command = command, join_line_continuations(command)
    # re backtracks, so a longer command or line could stall this script past the harness's
    # hook timeout. Such a command is refused, never truncated.
    longest = max(map(len, command.split("\n")))
    if len(command) > MAX_SCAN_CHARS or longest > MAX_SCAN_LINE_CHARS:
        raise Blocked(SCAN_BOUND_REFUSAL)
    try:
        segments = command_segments(raw_command, READ_ONLY_EXEMPT_1)
    except ValueError as error:
        raise Blocked(INVALID_INPUT_REFUSAL + str(error)) from error
    judged = without_read_only_words(command)
    for pattern, refusal in RULES:
        text = judged if pattern in READ_ONLY_EXEMPT else command
        if search_command(pattern, text, segments, READ_ONLY_EXEMPT_1):
            reason = (refusal + pattern).encode()[:MAX_REASON_BYTES]
            raise Blocked(reason.decode(errors="ignore"))


def main():
    """Validate the pending tool call and exit with the harness refusal status."""
    try:
        if not WORDS_LOADED:
            raise Blocked(WORDS_REFUSAL)
        check_environment(os.environ)
        check_command(pending_command())
    except Blocked as blocked:
        sys.stderr.write(str(blocked) + "\n")
        sys.exit(BLOCK_EXIT)
    sys.exit(0)


if __name__ == "__main__":
    main()
