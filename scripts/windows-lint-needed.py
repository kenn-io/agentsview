#!/usr/bin/env python3
"""Print true when a change can affect what only the Windows lint job checks.

The Linux lint job covers every file that builds in its configuration, so
Windows lint matters for files that build only on Windows and for the lint
setup.

Usage: windows-lint-needed.py BASE
Compares BASE with HEAD in the current repository.
"""

import fnmatch
import re
import subprocess
import sys

# Both CI lint jobs run on amd64 with cgo and the fts5 tag.
COMMON = {"amd64", "cgo", "fts5", "gc"}
WINDOWS = COMMON | {"windows"}
LINUX = COMMON | {"linux", "unix"}
SYSTEMS = set(
    "aix android darwin dragonfly freebsd illumos ios js linux netbsd openbsd "
    "plan9 solaris wasip1 windows".split()
)
ARCHITECTURES = set(
    "386 amd64 arm arm64 loong64 mips mips64 mips64le mipsle ppc64 ppc64le "
    "riscv64 s390x wasm".split()
)
LINT_SETUP = [
    "go.mod", "go.sum", "Makefile", ".golangci.yml", ".golangci.overlay.yml",
    ".custom-gcl.yml", "tools/*", ".github/workflows/ci.yml",
    ".github/actions/*", "scripts/windows-lint-needed.py",
]


def git(*args):
    return subprocess.run(["git", *args], capture_output=True, text=True, check=False)


def name_matches(path, tags):
    """Apply Go's _GOOS and _GOARCH file name suffixes."""
    parts = path.rsplit("/", 1)[-1].removesuffix(".go").removesuffix("_test").split("_")[1:]
    if parts and parts[-1] in ARCHITECTURES:
        if parts.pop() not in tags:
            return False
    return not parts or parts[-1] not in SYSTEMS or parts[-1] in tags


def constraint_matches(expression, tags):
    tokens = re.findall(r"&&|\|\||[!()]|[\w.]+", expression)
    if "".join(tokens) != re.sub(r"\s+", "", expression):
        raise ValueError(expression)

    def either():
        value = both()
        while tokens and tokens[0] == "||":
            tokens.pop(0)
            value = both() or value
        return value

    def both():
        value = single()
        while tokens and tokens[0] == "&&":
            tokens.pop(0)
            value = single() and value
        return value

    def single():
        token = tokens.pop(0)
        if token == "!":
            return not single()
        if token == "(":
            value = either()
            if tokens.pop(0) != ")":
                raise ValueError(expression)
            return value
        if not re.fullmatch(r"[\w.]+", token):
            raise ValueError(expression)
        if token.startswith(("go1.", "amd64.")):
            # These depend on the toolchain version and CPU level.
            raise ValueError(expression)
        return token in tags

    value = either()
    if tokens:
        raise ValueError(expression)
    return value


def build_constraint(source):
    """Return the build expression from the comments that start a file.

    An old "// +build" line has another syntax, so it is returned as is, which
    constraint_matches rejects.
    """
    in_block = False
    for line in source.lstrip("\ufeff").splitlines():
        line = line.strip()
        if not in_block:
            found = re.match(r"//go:build[ \t]+(.+)|//[ \t]*(\+build[ \t].*)", line)
            if found:
                return found[1] or found[2]
        while line:
            if in_block:
                _, closed, line = line.partition("*/")
                in_block = not closed
                line = line.strip()
            elif line.startswith("//"):
                break
            elif line.startswith("/*"):
                in_block, line = True, line[2:]
            else:
                return None
    return None


def windows_only(path, source):
    constraint = build_constraint(source)

    def builds(tags):
        return name_matches(path, tags) and (constraint is None or constraint_matches(constraint, tags))

    try:
        return builds(WINDOWS) and not builds(LINUX)
    except (ValueError, IndexError):
        # Run the lint job when a constraint cannot be classified.
        return True


def needed(base):
    diff = git("diff", "--name-only", "--no-renames", "-z", base, "HEAD")
    if diff.returncode != 0:
        sys.exit(diff.stderr)
    for path in filter(None, diff.stdout.split("\0")):
        if any(fnmatch.fnmatch(path, pattern) for pattern in LINT_SETUP):
            return True
        if not path.endswith(".go"):
            continue
        # A constraint can be added or removed, so look at both versions.
        for revision in (base, "HEAD"):
            source = git("show", f"{revision}:{path}")
            if source.returncode == 0 and windows_only(path, source.stdout):
                return True
    return False


if __name__ == "__main__":
    print("true" if needed(sys.argv[1]) else "false")
