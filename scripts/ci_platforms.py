"""Choose supplemental PR checks. The Linux Go suite always runs independently."""
import json
import os
import subprocess
import sys

UBUNTU = "ubuntu-latest"
MACOS = "macos-latest"
ALL = ([UBUNTU, MACOS], True)


def select(paths):
    if paths is None:
        return ALL
    ubuntu = macos = windows = False
    for path in paths:
        if path.startswith((".github/workflows/", "scripts/ci_platforms")) or path in {
            "go.mod", "go.sum", "go.work", "go.work.sum",
        }:
            return ALL
        if path in {"install.sh", "update.json", "Makefile"} or path.startswith((
            "scripts/install", "scripts/apply-update", "scripts/update", "scripts/toolchains",
            "cmd/zotigo/", "cmd/zotigod/", "cmd/zotigo-update/", "internal/update/",
            "internal/zotigod/update",
        )):
            ubuntu = macos = True
        # These files also contain Darwin branches without a GOOS suffix.
        if path == "cli/tui/input.go" or path.startswith((
            "scripts/macos", "scripts/sign-macos", "internal/codexapp/host",
        )):
            macos = True
        if path.startswith(("internal/hooks/", "core/agent/", "core/executor/")) or path.endswith(("hooks.go", "hooks_test.go")):
            windows = True
        if path.endswith(".go"):
            # Include platform test files and architecture-specific variants.
            parts = path.rsplit("/", 1)[-1][:-3].split("_")
            if "windows" in parts:
                windows = True
            if "linux" in parts:
                ubuntu = True
            if "darwin" in parts or "macos" in parts:
                macos = True
            if "unix" in parts or "other" in parts:
                ubuntu = macos = True
    installers = [os_name for os_name, enabled in ((UBUNTU, ubuntu), (MACOS, macos)) if enabled]
    return installers, windows


def changed_paths():
    base = os.environ.get("PR_BASE")
    if os.environ.get("GITHUB_EVENT_NAME") != "pull_request" or not base:
        return None
    try:
        # Treat renames as delete + add so moving files out of a watched
        # directory still triggers its checks. Filenames never enter the shell.
        names = subprocess.check_output(["git", "diff", "--no-renames", "--name-only", "-z", base, "HEAD", "--"])
    except subprocess.CalledProcessError:
        print("Cannot compare PR base, running all platform checks", file=sys.stderr)
        return None
    return os.fsdecode(names).rstrip("\0").split("\0")


if __name__ == "__main__":
    installers, windows = select(changed_paths())
    print("installers=" + json.dumps(installers))
    print("windows=" + json.dumps(windows))
