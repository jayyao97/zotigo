"""Offline tests of score normalization, grade provenance and export boundaries."""
import hashlib
import json
from pathlib import Path
import unittest

import judge
import rank
import rubric


def snapshot(repeat=1):
    rows = {case: [dict(outcome="pass", scores=dict.fromkeys(rank.dimensions(case), 5))
                   for _ in range(repeat)] for case in rank.CORE + rank.CHALLENGE}
    return dict(version=1, repeat=repeat, candidates={"AAA": rows})


def example():
    run = dict(passed=True, turns=[dict(prompt="private", reply="437", tools=[])],
               checks=dict(main_profile=True, answer=True))
    report = dict(suite=4, repeat=1, mode="live", binary_sha256="private", cases=dict(direct=[run]))
    _, evidence, _, _ = next(judge.attempts(report, set()))
    scores = {name: dict(score=5 if name in rubric.COMMON else None, evidence=["turn_1"], reason="private")
              for name in rubric.DIMENSIONS}
    row = dict(hard_pass=True, decision="pass", semantic="pass",
               rating=dict(scores=scores, critical=[], uncertain=False),
               evidence_hash=hashlib.sha256(json.dumps(evidence, sort_keys=True).encode()).hexdigest())
    grades = dict(source="report", model="gpt-6.3-astra", effort="medium", rubric=2,
                  expected_count=1, repeat=1, suite=4, results={"direct-1": row})
    return report, grades


class RankTests(unittest.TestCase):
    def test_merged_challenge_has_ten_equally_weighted_cases(self):
        data = snapshot()
        cases = data["candidates"]["AAA"]
        for name in ("critical_path", "ledger"):
            cases[name] = [dict(outcome="pass", scores=dict.fromkeys(rank.dimensions(name), 5))]
        with self.assertRaises(ValueError):
            rank.table(data)
        data["version"] = 2
        cases["ledger"][0].update(outcome="error", scores={})
        self.assertAlmostEqual(rank.score(cases), 97)
        self.assertIn("| 100.0 | 90.0 |", rank.table(data))
        data["candidates"]["BBB"] = snapshot()["candidates"]["AAA"]
        with self.assertRaises(ValueError):
            rank.table(data)

    def test_track_weights_and_attempts(self):
        cases = snapshot(2)["candidates"]["AAA"]
        self.assertAlmostEqual(rank.score(cases), 100)
        for key in rank.CHALLENGE:
            cases[key][0].update(outcome="error", scores={})
        self.assertAlmostEqual(rank.score(cases), 85)
        for key in rank.CORE:
            for row in cases[key]:
                row["outcome"] = "critical"
        self.assertAlmostEqual(rank.score(cases), 15)

    def test_zero_credit_failures_and_partial_credit(self):
        for outcome in ("error", "delivery", "critical"):
            self.assertEqual(rank.points(dict(outcome=outcome, scores={"intent": 5})), 0)
        self.assertEqual(rank.points(dict(outcome="fail", scores={"intent": 5})), 40)
        self.assertEqual(rank.points(dict(outcome="pass", scores={"intent": 3})), 84)

    def test_review_range_changes_completion_only(self):
        cases = snapshot()["candidates"]["AAA"]
        cases["direct"][0]["outcome"] = "review"
        self.assertAlmostEqual(rank.score(cases, 0), 95.8)
        self.assertAlmostEqual(rank.score(cases), 97.9)
        self.assertAlmostEqual(rank.score(cases, 1), 100)

    def test_ties_and_mismatched_repeats(self):
        data = snapshot()
        data["candidates"]["BBB"] = snapshot()["candidates"]["AAA"]
        self.assertEqual(rank.table(data).count("| 1 | "), 2)
        data["candidates"]["BBB"]["direct"] *= 2
        with self.assertRaises(ValueError):
            rank.table(data)

    def test_reject_unrelated_grades_and_incomplete_sweeps(self):
        report, grades = example()
        with self.assertRaises(ValueError):
            rank.collect_track(report, grades, 4, rank.CORE)
        for bad in (dict(grades, effort="high"), dict(grades, suite=5), dict(grades, results={})):
            with self.assertRaises(ValueError):
                rank.collect_track(report, bad, 4, ["direct"])
        for change in (dict(decision="review"), dict(evidence_hash="wrong"), dict(hard_pass=False)):
            bad = dict(grades, results={"direct-1": dict(grades["results"]["direct-1"], **change)})
            with self.assertRaises(ValueError):
                rank.collect_track(report, bad, 4, ["direct"])
        report["cases"]["direct"][0]["turns"][0]["reply"] = "999"
        with self.assertRaises(ValueError):
            rank.collect_track(report, grades, 4, ["direct"])

    def test_export_limited_to_required_scores(self):
        report, grades = example()
        clean = rank.collect_track(report, grades, 4, ["direct"])
        self.assertEqual(clean["direct"][0], dict(outcome="pass", scores=dict.fromkeys(rubric.COMMON, 5)))
        self.assertNotIn("private", json.dumps(clean))
        data = snapshot()
        data["candidates"]["AAA"]["direct"][0]["reason"] = "private"
        with self.assertRaises(ValueError):
            rank.validate(data)

    def test_misdelivery_and_missing_judge_are_not_normal_failures(self):
        report, grades = example()
        row = grades["results"]["direct-1"]
        run = report["cases"]["direct"][0]
        run["checks"]["recipient_secondary"] = False
        run["passed"] = False
        row.update(hard_pass=False, decision="fail")
        clean = rank.collect_track(report, grades, 4, ["direct"])
        self.assertEqual(clean["direct"][0]["outcome"], "delivery")
        row.pop("rating")
        with self.assertRaises(ValueError):
            rank.collect_track(report, grades, 4, ["direct"])

    def test_history_is_reproducible(self):
        root = Path(__file__).parent / "history"
        data = rank.read(root / "ranked/v2.json")
        self.assertEqual(data["version"], 2)
        self.assertIn(rank.table(data), (root / "README.md").read_text())
