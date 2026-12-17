"""Manual, offline checks for the public metrics archive."""
import json
from pathlib import Path
import unittest

from archive import export
from scorecard import table

HERE = Path(__file__).parent


def sample():
    # Keep exporter tests independent of which historical runs are retained.
    turn = dict(usage={"total_tokens": 12}, first_ms=3)
    run = dict(passed=True, checks={"answer": True}, turns=[turn],
               costs={"main": dict(calls=1, total_tokens=12)})
    return dict(mode="fixture", suite=4, repeat=1, cases={"direct": [run]})


class ArchiveTest(unittest.TestCase):
    def test_challenge_is_live_only_and_contains_no_trajectories(self):
        report = sample()
        run = report["cases"]["direct"][0]
        run.update(admissions=[{"task": "private"}], station_replies={"east": "private"})
        report.update(suite=5, mode="live", cases={"gates": [run]})
        self.assertNotIn("private", json.dumps(export(report, "AAA")))
        with self.assertRaises(ValueError):
            export(dict(report, mode="fixture"))
        with self.assertRaises(ValueError):
            export(dict(report, suite=4), "AAA")

    def test_public_files_contain_only_the_exported_schema(self):
        for path in HERE.glob("v*/*/*.json"):
            with self.subTest(path=path):
                report = json.loads(path.read_text())
                self.assertEqual(path.parent.name, report["mode"])
                self.assertEqual(path.parent.parent.name, f"v{report['suite']}")
                roles = path.name[:3] if report["mode"] == "live" else None
                self.assertEqual(report, export(report, roles))

    def test_free_text_and_metadata_are_removed(self):
        report = sample()
        marker = "never-export-this"
        report.update(mode="live", profiles={"main": marker}, started=marker,
                      binary_sha256=marker, baseline={"profiles": marker})
        run = report["cases"]["direct"][0]
        run.update(error=marker, passed=False, reviews=[marker], background=[marker])
        turn = run["turns"][0]
        turn.update(prompt=marker, reply=marker, runtime=marker, tools=[marker],
                    generations=[marker], first_ms=None)
        turn["usage"][marker] = marker
        run["costs"]["main"]["calls"] = None
        clean = export(report, "ABB")
        self.assertNotIn(marker, json.dumps(clean))
        result = clean["cases"]["direct"][0]
        self.assertTrue(result["error"])
        self.assertIsNone(result["turns"][0]["first_ms"])
        self.assertIsNone(result["costs"]["main"]["calls"])
        self.assertEqual(clean["profiles"], dict(main="A", review="B", summary="B"))

    def test_untrusted_names_and_values_fail_closed(self):
        report = sample()
        run = report["cases"]["direct"][0]
        for row, key, value in (
            (report["cases"], "unknown", [run]),
            (run["checks"], "unknown", True),
            (run["checks"], "answer", "true"),
            (run, "attempted_targets_match", "private"),
            (run["costs"], "unknown", {}),
            (run["costs"]["main"], "calls", False),
            (run["turns"][0], "phase", "unknown"),
            (run["turns"][0]["usage"], "input_tokens", "unknown"),
            (report, "repeat", 2),
            (report, "suite", "unknown"),
        ):
            with self.subTest(field=key):
                original = row.copy()
                row[key] = value
                with self.assertRaises(ValueError):
                    export(report)
                row.clear()
                row.update(original)
        report["mode"] = "live"
        for invalid in (None, "model-name", "A1B", "ABCX"):
            with self.assertRaises(ValueError):
                export(report, invalid)

    def test_published_metrics_match_ranked_cases(self):
        self.assertIn("\n".join(table()), (HERE / "README.md").read_text())

    def test_misdelivery_examples_retain_actual_inbox_evidence(self):
        for name in ("BBB-rc-reps", "BBB-rc-scope"):
            with self.subTest(name=name):
                report = json.loads((HERE / "v4/live" / f"{name}.json").read_text())
                self.assertTrue(any(not run["passed"] and run["checks"]["recipient_secondary"] is False
                                    for run in report["cases"]["dispatch"]))


if __name__ == "__main__":
    unittest.main()
