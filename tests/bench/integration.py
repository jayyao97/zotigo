"""Manual offline daemon tests. Run explicitly with a disposable test binary."""
import argparse
from pathlib import Path
import unittest

from main_agent import run_case
from paired import sample
from recipients import cases, probe
from scenarios import CASES


class DaemonIntegration(unittest.TestCase):
    args = None

    @classmethod
    def setUpClass(cls):
        if cls.args is None:
            raise unittest.SkipTest("run integration.py explicitly with --binary")

    def check_scenario(self, case):
        run = run_case(case, self.args, {})
        failures = [key for key, ok in run["checks"].items() if not ok]
        self.assertTrue(run["passed"], (case, failures, run.get("error")))

    def test_workflows(self):
        for case in CASES:
            if case != "memory":
                with self.subTest(case=case):
                    self.check_scenario(case)

    def test_idle_summary(self):
        self.check_scenario("memory")

    def test_compaction(self):
        self.check_scenario("cache")

    def test_foreground(self):
        for role in ("ordinary", "main"):
            with self.subTest(role=role):
                result = sample(self.args, {}, role)
                self.assertFalse(result["tools"])
                self.assertTrue(all(turn["exact"] for turn in result["turns"]))
                self.assertGreater(result["initial_request"]["tool_bytes"], 0)

    def test_routing(self):
        for index, (label, *_) in enumerate(cases("a", "b")):
            with self.subTest(case=label):
                self.assertTrue(probe(self.args, {}, index))

    def test_wrong_first_call_fails_even_if_blocked(self):
        index = next(i for i, case in enumerate(cases("a", "b")) if case[0] == "wrong first")
        args = argparse.Namespace(**{**vars(self.args), "inject_errors": True})
        self.assertFalse(probe(args, {}, index))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--cache-turns", type=int, choices=range(20, 51), default=20)
    parser.set_defaults(profile=None, review_profile=None, context_profile=None, timeout=90,
                        inject_errors=False)
    options, selectors = parser.parse_known_args()
    options.binary = options.binary.resolve(strict=True)
    DaemonIntegration.args = options
    unittest.main(argv=[__file__, *selectors])
