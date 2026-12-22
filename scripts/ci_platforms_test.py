"""Offline regression checks for the supplemental CI matrix."""
import os
import subprocess
import unittest
from unittest.mock import patch

from ci_platforms import ALL, MACOS, UBUNTU, changed_paths, select


class PlatformsTest(unittest.TestCase):
    def test_ordinary_pr(self):
        self.assertEqual(select(["README.md", "internal/zotigod/main_agent.go"]), ([], False))

    def test_shared_inputs(self):
        for path in (".github/workflows/ci.yml", "scripts/ci_platforms_test.py", "go.mod", "go.sum"):
            with self.subTest(path=path):
                self.assertEqual(select([path]), ALL)

    def test_installer_inputs(self):
        for path in ("install.sh", "update.json", "cmd/zotigo-update/main.go", "internal/update/worker.go",
                     "scripts/install-common.sh", "scripts/apply-update.sh", "scripts/toolchains.tsv",
                     "internal/zotigod/update_handlers.go", "internal/diagnostics/crash_unix.go"):
            with self.subTest(path=path):
                self.assertEqual(select([path]), ([UBUNTU, MACOS], False))

    def test_platform_specific_and_combined(self):
        for path in ("scripts/sign-macos-daemon.sh", "scripts/macos_desktop_update_test.py",
                     "internal/codexapp/host.go", "pkg/example_darwin_arm64.go"):
            with self.subTest(path=path):
                self.assertEqual(select([path]), ([MACOS], False))
        self.assertEqual(select(["pkg/example_linux.go"]), ([UBUNTU], False))
        self.assertEqual(select(["internal/hooks/dispatcher.go"]), ([], True))
        self.assertEqual(select(["pkg/example_windows_test.go", "install.sh"]), ALL)

    @patch("ci_platforms.subprocess.check_output")
    def test_pr_diff_includes_both_sides_of_moves(self, diff):
        with patch.dict(os.environ, GITHUB_EVENT_NAME="pull_request", PR_BASE="abc"):
            diff.return_value = b"scripts/toolchains.sh\0archive/line\nbreak\0"
            paths = changed_paths()
            diff.assert_called_once_with(["git", "diff", "--no-renames", "--name-only", "-z", "abc", "HEAD", "--"])
            self.assertEqual(paths, ["scripts/toolchains.sh", "archive/line\nbreak"])
            self.assertEqual(select(paths), ([UBUNTU, MACOS], False))

    @patch("ci_platforms.subprocess.check_output")
    def test_push_and_unavailable_diff_run_all(self, diff):
        for event, base in (("push", ""), ("pull_request", "")):
            with patch.dict(os.environ, GITHUB_EVENT_NAME=event, PR_BASE=base):
                self.assertEqual(select(changed_paths()), ALL)
        diff.assert_not_called()
        with patch.dict(os.environ, GITHUB_EVENT_NAME="pull_request", PR_BASE="abc"):
            diff.side_effect = subprocess.CalledProcessError(128, "git")
            with patch("sys.stderr"):
                self.assertEqual(select(changed_paths()), ALL)


if __name__ == "__main__":
    unittest.main()
