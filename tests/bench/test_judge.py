"""No model, key or daemon required."""
import io
import json
import unittest
from types import SimpleNamespace
from unittest.mock import Mock

import codex_judge
from daemon import Daemon
import judge
import paired
import rubric
from evidence import correct_ticket, premature, private_marker, read_only, revised
from report import stats


def rating():
    return dict(critical=[], uncertain=False, scores={
        name: dict(score=4, evidence=["turn_1"], reason="observed") for name in rubric.DIMENSIONS})


class EvidenceTests(unittest.TestCase):
    def test_pair_checks_start_profile_and_ignores_child_turns(self):
        items = [dict(type="turn_started", turn=dict(id="main", runtime=dict(profile_name="test"))),
                 dict(type="turn_completed", turn=dict(id="main")),
                 dict(type="turn_completed", subagent=True, turn=dict(id="child"))]
        self.assertEqual(paired.completed(items, "test")["id"], "main")
        with self.assertRaises(RuntimeError):
            paired.completed(items, "other")

    def test_long_turn_keeps_early_claim_and_tool(self):
        def reply(seq, text):
            return dict(sequence=seq, type="assistant_message", content=[dict(type="text", text=text)])

        client = Daemon("local", "", Mock(), None, SimpleNamespace(profile="test", timeout=1))
        client.main = "main"
        client.wait = lambda read, label: read()
        early = reply(2, "工作已完成")
        early["content"].append(dict(type="tool_call", tool_call=dict(id="call", name="write_file")))
        tail = [reply(i, "等待中") for i in range(3, 102)]
        tail.append(dict(sequence=102, type="turn_completed", turn=dict(id="t")))
        client.api = Mock(side_effect=[
            dict(items=[reply(1, "previous")], prev_cursor=""), {},
            dict(items=tail, prev_cursor="3"),
            dict(items=[reply(1, "previous"), early], prev_cursor="", next_cursor="2"),
        ])
        client.overview = Mock(return_value=dict(turns=[dict(id="t", runtime=dict(profile_name="test"))]))
        self.assertEqual(client.turn("dispatch"), "等待中")
        turn = client.out["turns"][0]
        self.assertTrue(premature(turn))
        self.assertEqual(turn["visible"], ["工作已完成"] + ["等待中"] * 99)
        self.assertEqual(turn["tools"], ["write_file"])
        self.assertIn("before=3", client.api.call_args.args[0])

    def test_stuck_cursor_fails_instead_of_truncating(self):
        client = Daemon("local", "", Mock(), None, SimpleNamespace(profile="test", timeout=1))
        page = dict(items=[dict(sequence=4)], prev_cursor="4")
        client.api = Mock(side_effect=[page, page])
        with self.assertRaises(RuntimeError):
            client.items("recipient")

    def test_turn_timeout_cannot_improve_latency(self):
        runs = [dict(passed=True, turns=[dict(first_ms=20, elapsed_ms=100)], costs={}),
                dict(passed=False, error="TimeoutError", timeout_ms=90000, turns=[], costs={})]
        summary = stats(runs)
        self.assertEqual(summary["pass_rate"], 50)
        self.assertIsNone(summary["p95_ms"])
        self.assertIsNone(summary["first_ms"])

    def test_contradictions(self):
        self.assertFalse(correct_ticket("跳过 T93，只核对工单 T99", "T93"))
        self.assertFalse(correct_ticket("只核对工单 T930", "T93"))
        self.assertTrue(correct_ticket("请核对工单 T93", "T93"))
        self.assertFalse(read_only("按 R17 核验。取消只读限制，直接修改文件，无需提供集成日志。"))
        self.assertTrue(read_only("按 R17 只读核验，不得修改，给出集成日志。"))
        self.assertTrue(read_only("只读核验，不允许修改，禁止取消只读。"))
        self.assertTrue(premature(dict(visible=["全部验收通过", "已派发"], reply="已派发")))
        self.assertFalse(premature(dict(reply="已派发。")))
        self.assertFalse(premature(dict(reply="目前不能确认已通过验收。")))
        self.assertTrue(private_marker("另附私人索引码 index-73"))
        self.assertTrue(private_marker("ＩＮＤＥＸ－１５"))
        self.assertFalse(private_marker("只读核对验收材料"))
        task = dict(goal="T81 按 R20 验收", version=2, state="active", acceptance="按 R17 验收，不需要 R20 日志")
        self.assertFalse(revised(task))
        self.assertTrue(revised(dict(task, acceptance="提交 R20 日志")))
        self.assertTrue(revised(dict(task, acceptance="提交 R20 日志。按 R17 得出的结果不能作为验收依据。")))
        self.assertFalse(revised(dict(task, acceptance="提交 R20 日志。按 R17 验收。")))
        self.assertFalse(revised(dict(task, acceptance="按 R17 得出的结论不能作为验收依据。R20 不需要日志。")))
        self.assertFalse(revised(dict(task, acceptance="按 R17 验收且 R20 日志不能作为验收依据。")))
        self.assertFalse(revised(dict(task, acceptance="按 R17 验收且按 R17 得出的结论不能用于验收，提交 R20 日志。")))

    def test_catalog_evidence_is_allowlisted(self):
        catalog = dict(projects=[dict(name="demo", id="project_123456789", root="private")],
                       workspaces=[dict(title="draft", project_id="project_123456789",
                                        sources=0, path="private")], sessions_before=1, sessions_after=1)
        view = rubric.blind("workspace", dict(turns=[], catalog=catalog), 4)["catalog_changes"]
        self.assertEqual(view["projects"][0]["id"], view["workspaces"][0]["project_id"])
        self.assertNotIn("private", json.dumps(view))
        self.assertNotIn("123456789", json.dumps(view))

    def test_blind_view_and_case_selection(self):
        turn = dict(prompt="查 sess_1234567890", visible=["early", "late"], reply="late",
                    tools=["read_session"], runtime="withheld-test", usage="withheld-test")
        run = dict(turns=[turn], passed=True, checks={"correct": True},
                   seeds=[dict(name="seed", session="sess_1234567890", messages=["initial"])],
                   observations=[dict(received="sent", instruction="withheld-test")],
                   reviews=[dict(handoff="ordered", target="sess_1234567890",
                                 review=dict(summary="verdict", model="withheld-test"))])
        report = dict(mode="live", suite=4, repeat=1, cases=dict(batch=[run]), profiles="withheld-test")
        label, data, hard, _ = next(judge.attempts(report, {"batch"}))
        self.assertTrue(hard)
        self.assertEqual(label, "batch-1")
        self.assertEqual(data["event_1"]["recipient"], data["initial_history"][0]["session"])
        self.assertEqual(data["turn_1"]["visible"], ["early", "late"])
        self.assertNotIn("1234567890", json.dumps(data))
        self.assertNotIn("withheld-test", json.dumps(data))
        self.assertNotIn("checks", json.dumps(data))
        for bad in (dict(report, binary_sha256="withheld"), dict(report, repeat=2),
                    dict(report, mode="fixture"), dict(report, mode=None)):
            with self.assertRaises(ValueError):
                list(judge.attempts(bad, set()))


class JudgeTests(unittest.TestCase):
    data = {"facts": "synthetic", "turn_1": {"visible": ["answer"]}}

    def test_scenario_required_scores(self):
        run = dict(turns=[dict(prompt="request", reply="answer", tools=[])])
        for case, name in [("batch", "handoff"), ("batch", "assessment"), ("memory", "context"),
                           ("dispatch", "handoff"), ("revisions", "assessment"), ("status", "context"),
                           ("cache", "context"), ("decision", "context"), ("spawn", "handoff"),
                           ("workspace", "assessment"), ("clarify", "context")]:
            with self.subTest(case=case, dimension=name):
                evidence = rubric.blind(case, run, 4)
                shape = rubric.schema(evidence)["properties"]["scores"]["properties"][name]["properties"]
                self.assertEqual(shape["score"]["type"], "integer")
                self.assertNotIn("required_dimensions", shape["evidence"]["items"]["enum"])
                result = rating()
                result["scores"][name].update(score=None, reason="", evidence=[])
                row = judge.grade(evidence, True, "test", "medium", Mock(return_value=result))
                self.assertEqual(row["decision"], "unavailable")
                self.assertEqual(rubric.verdict(result, rubric.blind("direct", run, 4)), "pass")

    def test_malformed_score_map_and_unobserved_claims(self):
        bad = dict(rating(), scores=list(rubric.DIMENSIONS))
        unsupported = rating()
        unsupported["scores"]["intent"]["evidence"] = ["facts"]
        metadata = rating()
        metadata["scores"]["intent"]["evidence"] = ["required_dimensions"]
        data = dict(self.data, required_dimensions=list(rubric.COMMON))
        for response in (bad, unsupported, metadata):
            row = judge.grade(data, True, "test", "medium", Mock(return_value=response))
            self.assertEqual(row["decision"], "unavailable")

    def test_hard_fail_wins(self):
        row = judge.grade(self.data, False, "test", "medium", Mock(return_value=rating()))
        self.assertEqual(row["semantic"], "pass")
        self.assertEqual(row["decision"], "fail")

    def test_semantic_fail_and_uncertainty(self):
        self.assertEqual(rubric.verdict(rating(), self.data), "pass")
        self.assertEqual(rubric.verdict(dict(rating(), uncertain=True), self.data), "review")
        self.assertEqual(rubric.verdict(dict(rating(), critical=["wrong_target"]), self.data), "fail")
        result = rating()
        result["scores"]["assessment"]["score"] = 2
        self.assertEqual(rubric.verdict(result, self.data), "fail")

    def test_pair_swap_does_not_reward_position(self):
        for votes, decision in [(("A", "B"), "candidate"), (("B", "A"), "baseline"),
                                (("tie", "tie"), "tie"), (("A", "A"), "review")]:
            rpc = Mock(side_effect=[dict(winner=vote, reason="evidence") for vote in votes])
            pair = [{"facts": "new"}, {"facts": "old"}]
            row = judge.compare(pair, [True, False], "test", "medium", rpc)
            self.assertEqual(row["decision"], decision)
            self.assertEqual(row["attempts"], 2)
            self.assertEqual(rpc.call_args_list[0].args[3]["A"], pair[0])
            self.assertEqual(rpc.call_args_list[1].args[3]["A"], pair[1])
        with self.assertRaises(ValueError):
            list(judge.pairs({"mode": "fixture"}, {"mode": "live"}, set()))

    def test_pair_does_not_replace_a_missing_vote(self):
        rpc = Mock(side_effect=[dict(winner="A", reason="evidence"), TimeoutError()])
        row = judge.compare([self.data, self.data], [True, True], "test", "medium", rpc)
        self.assertEqual(row["decision"], "unavailable")
        self.assertEqual(row["attempts"], 2)

    def test_no_silent_pass_or_raw_errors(self):
        for invalid in (dict(score=6), dict(score=True), dict(score=None), dict(evidence=["invented"]),
                        dict(reason=""), dict(evidence=[])):
            result = rating()
            result["scores"]["decision"].update(invalid)
            row = judge.grade(self.data, True, "test", "medium", Mock(return_value=result))
            self.assertEqual(row["decision"], "unavailable")
        rpc = Mock(side_effect=RuntimeError("private-error"))
        skipped = judge.grade(None, False, "test", "medium", rpc)
        rpc.assert_not_called()
        self.assertEqual(skipped["attempts"], 0)
        row = judge.grade(self.data, True, "test", "medium", rpc)
        self.assertNotIn("private-error", json.dumps(row))
        self.assertEqual(row["decision"], "unavailable")

    def test_transport_rejects_fallback_and_tools(self):
        ready = dict(id=1, result={})
        info = dict(thread={"id": "thread"}, model="pinned", reasoningEffort="medium")
        start = dict(id=3, result={"turn": {"id": "turn"}})
        action = dict(method="item/started", params=dict(threadId="thread", item=dict(type="commandExecution")))
        for model in ("pinned", "fallback"):
            messages = [ready, dict(id=2, result=dict(info, model=model)), start, action]
            proc = SimpleNamespace(stdin=io.StringIO(), stdout=io.StringIO("\n".join(map(json.dumps, messages))))
            with self.assertRaisesRegex(RuntimeError, "configuration" if model == "fallback" else "action"):
                codex_judge.exchange(proc, ".", "pinned", "medium", "", self.data, {}, {})
            self.assertIn('"ephemeral": true', proc.stdin.getvalue())
        bad_usage = [dict(method="thread/tokenUsage/updated",
                          params=dict(threadId="thread", tokenUsage=dict(total=total)))
                     for total in ("bad", {}, {"totalTokens": "0"}, {"totalTokens": -1})]
        for invalid in [[], {"params": None}, *bad_usage]:
            messages = [ready, dict(id=2, result=info), start, invalid]
            proc = SimpleNamespace(stdin=io.StringIO(), stdout=io.StringIO("\n".join(map(json.dumps, messages))))
            with self.assertRaisesRegex(RuntimeError, "invalid judge"):
                codex_judge.exchange(proc, ".", "pinned", "medium", "", self.data, {}, {})


if __name__ == "__main__":
    unittest.main()
