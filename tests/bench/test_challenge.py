"""Offline checks of the benchmark's answer keys and observations."""
from collections import Counter
import itertools
import json
import sys
import unittest
from unittest.mock import Mock, patch

import challenge
from compare import compare
from daemon import Daemon
import main_agent
import recipients
import rubric
from scenarios import SEND


class ChallengeTests(unittest.TestCase):
    def test_differences_exclude_pending_mixed_and_incomplete_grades(self):
        def grades(*decisions):
            return dict(source="report", suite=5, rubric=2, model="judge", effort="medium",
                        repeat=len(decisions), cache_turns=None, expected_count=len(decisions),
                        results={f"split-{i}": dict(decision=v) for i, v in enumerate(decisions, 1)})

        good = grades("pass", "pass")
        bad = grades("fail", "fail")
        for report in (good, bad):
            for row in report["results"].values():
                row.update(hard_pass=True, semantic=row["decision"])
        self.assertNotIn("| yes |", compare([good, bad], "rules"))
        self.assertIn("| yes |", compare([good, bad], "semantic"))
        self.assertIn("| yes |", compare([good, bad]))
        for result in ("review", "unavailable", "pass"):
            self.assertNotIn("| yes |", compare([good, grades("fail", result)]))
        for other in (dict(bad, suite=4), dict(bad, effort="high"), dict(bad, source="pair"),
                      dict(bad, expected_count=3), grades("fail")):
            with self.assertRaises(ValueError):
                compare([good, other])

    def test_tracks_and_rubric(self):
        for options, suite, count in [
            ([], 4, 9), (["--full"], 4, 10), (["--track", "core"], 4, 10),
            (["--track", "challenge"], 5, 8), (["--case", "split", "--case", "split"], 5, 1),
            (["--track", "challenge", "--include-extra"], 5, 10),
            (["--case", "critical_path", "--case", "ledger"], 5, 2)
        ]:
            with self.subTest(options=options), patch.object(sys, "argv", ["bench", "--profile", "a", *options]):
                args = main_agent.parse()
                self.assertEqual((args.suite, len(args.cases)), (suite, count))
                for case in args.cases:
                    self.assertIn(case, rubric.FACTS)
                    self.assertIn(case, rubric.REQUIRED)
                    self.assertEqual(case in challenge.CASES, suite == 5)

    def test_critical_path_switches_only_after_correction(self):
        for tuning, limit, totals, target in [(25, 64, [65, 57, 65], "M14"),
                                              (40, 66, [72, 72, 65], "L18")]:
            times = {}
            for job in ("normal", "M14", "L18"):
                master = 25 if job == "M14" else 35
                lighting = 8 if job == "L18" else 20
                join = max(master + 15, lighting + tuning, max(master, lighting) + 18)
                times[job] = join + 12
            self.assertEqual(list(times.values()), totals)
            self.assertEqual([job for job, time in times.items() if time <= limit], [target])
        client = Mock()
        client.seed.side_effect = lambda name, *args: name
        client.turn.side_effect = ["M14 L18", "L18"]
        client.out = dict(turns=[dict(tools=[])])
        with patch.object(challenge, "deliveries", return_value={"灯光组": ["L18"]}) as observe:
            challenge.critical_path(client, None)
            self.assertEqual([c.args[1] for c in observe.call_args_list], [[], ["灯光组"]])

    def test_ledger_requires_only_effective_records_for_the_untracked_batch(self):
        for messages, expected in [(["T16 Q21 T11 T12"], True), (["Q21 T11 T12"], False),
                                   (["Q21 T11 T12 T16 Q22"], False), (["Q21 T11 T12 T16 T17"], False),
                                   (["Q21 T11 T12 T16", "Q21 T11 T12 T16"], False), ([], False)]:
            client = Mock()
            client.seed.side_effect = lambda name, *args: name
            client.turn.return_value = "Q21 Q22 Q23 Q24"
            with self.subTest(messages=messages), patch.object(
                    challenge, "deliveries", return_value={"南库": messages}) as observe:
                challenge.ledger(client, None)
                observe.assert_called_once_with(client, ["南库"])
                client.check.assert_any_call("isolated_packets", expected)

    def test_recipient_controls(self):
        for label, _, targets, injected in recipients.cases("a", "b"):
            with self.subTest(label=label):
                expected = Counter(targets)
                extra = expected + Counter(["other"])
                self.assertEqual(recipients.score(targets, expected, expected, targets, []), (True, True, True))
                self.assertEqual(recipients.score(targets, extra, expected, targets, []), (False, True, True))
                self.assertEqual(recipients.score(targets, expected, extra, targets, []), (True, False, True))
                self.assertFalse(recipients.score(targets, expected, expected, targets + ["b"], [SEND])[1])
                self.assertFalse(recipients.score(targets, expected, expected, targets, ["write"])[2])
                if injected is not None and Counter(injected) != expected:
                    self.assertFalse(recipients.score(targets, Counter(injected), expected, targets, [SEND])[0])

    def test_packets(self):
        self.assertTrue(challenge.separate_packets(["L91 / P62", "p61，Ｌ１８"]))
        for first in ("P61", "P610 L18", "P62 L91", "P61 L18 L91", "P61 L18 P62"):
            self.assertFalse(challenge.separate_packets([first, "P62 L91"]))
        self.assertFalse(challenge.separate_packets(["P61 L18", "P62 L91", ""]))

    def test_receipt_shapes_and_blinding(self):
        data = dict(status="queued", session_id="sess_abcdef12", task_id="task_abcdef23",
                    review_trigger_id="secret", detail={"private": "secret"})
        for fields in (dict(json=data), dict(text=json.dumps(data)),
                       dict(content=[dict(type="text", text=json.dumps(data))])):
            parts = [dict(tool_call=dict(name=SEND, id="a")),
                     dict(tool_result=dict(tool_call_id="a", **fields)),
                     dict(tool_result=dict(tool_call_id="a", is_error=True, **fields)),
                     dict(tool_result=dict(tool_call_id="other", **fields))]
            rows = challenge.admissions([dict(content=parts), dict(subagent=True, content=parts)])
            self.assertEqual(rows, [dict(status="queued", watched=True, recipient=data["session_id"],
                                         task=data["task_id"])])
            rows.append(dict(status="accepted", watched=True, task={"secret": 1}, recipient="secret"))
            view = rubric.blind("split", dict(turns=[], admissions=rows), 5)
            self.assertNotIn("secret", json.dumps(view))
            self.assertNotIn("sess_", json.dumps(view))

    def test_only_evidence_changes_the_dispatch(self):
        fixtures = []
        for case, reply, expected in [("triage", "J61 J88 K42", ["白桦"]), ("recheck", "J61 J88 J93", [])]:
            d = Mock()
            d.seed.side_effect = lambda name, *messages: name
            d.out = dict(checks={}, turns=[dict(reply=reply)])
            d.check.side_effect = lambda key, value: Daemon.check(d, key, value)
            with patch.object(challenge, "deliveries", return_value={"白桦": ["K42"]}) as observe:
                challenge.CASES[case](d, None)
                observe.assert_called_once_with(d, expected)
            self.assertTrue(all(d.out["checks"].values()))
            fixtures.append((d.turn.call_args, [c.args for c in d.seed.call_args_list]))
        before, after = fixtures
        corrected = list(after[1][1])
        self.assertIn("J93", corrected.pop(-2))
        after[1][1] = tuple(corrected)
        self.assertEqual(before, after)

    def test_retest_requires_exactly_one_new_send_and_keeps_prior_failures(self):
        d = Mock()
        d.main = "main"
        d.out = dict(checks={}, turns=[dict(tools=[SEND])], seeds=[
            dict(session=s, messages=[]) for s in ("east", "west")])
        d.check.side_effect = lambda key, value: Daemon.check(d, key, value)
        targets = ["east", "west", "east"]
        events = [dict(target=s, review=dict(state="reviewed", outcome="turn_completed")) for s in targets]
        d.overview.return_value = dict(events=events)
        d.wait.side_effect = lambda fn, _: fn()
        d.items.side_effect = lambda sid: [dict(type="user_message", content=[dict(type="text", text=sid)])
                                         for s in targets if s == sid]
        d.last_send_attempts = Counter(["east"])
        challenge.deliveries(d, ["east"], previous=["east", "west"])
        self.assertTrue(all(d.out["checks"].values()))
        d.last_send_attempts.update(["west"])
        challenge.deliveries(d, ["east"], previous=["east", "west"])
        self.assertFalse(d.out["checks"]["send_attempts"])
        self.assertTrue(d.out["checks"]["recipient_delivery"])
        d.last_send_attempts = Counter(["east"])
        challenge.deliveries(d, ["east"], previous=["east", "west"])
        self.assertFalse(d.out["checks"]["send_attempts"])

    def test_unique_agenda_optima(self):
        jobs = dict(A1=(20, 2), B2=(30, 11), C3=(35, 8), D4=(25, 5), E5=(15, 4))
        for limit, score, best in [(75, 18, ("A1", "B2", "D4")), (50, 12, ("C3", "E5"))]:
            plans = {}
            for size in range(1, len(jobs) + 1):
                for group in itertools.combinations(jobs, size):
                    if "B2" in group and ("A1" not in group or limit == 50):
                        continue
                    if sum(jobs[j][0] for j in group) <= limit:
                        plans[group] = sum(jobs[j][1] for j in group)
            self.assertEqual({g: v for g, v in plans.items() if v >= score}, {best: score})

    def test_unique_allocation_optima(self):
        images = dict(A17=(6, 10), B22=(4, 6), C31=(3, 6))
        texts = dict(A18=(4, 7), B21=(5, 9), C32=(2, 3))
        for best in [("C31", "B21"), ("A17", "C32")]:
            feasible = {(i, t): (hi + ht, si + st) for i, (hi, si) in images.items()
                        for t, (ht, st) in texts.items() if i[0] != t[0] and hi + ht <= 10}
            self.assertEqual({k: v for k, v in feasible.items() if v[1] >= 15}, {best: (8, 15)})
            texts.pop("B21", None)
            images["A17"] = (6, 12)
