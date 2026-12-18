"""Offline checks for the scoring code. No daemon or provider calls."""
import sys
import io
from contextlib import redirect_stderr
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

sys.dont_write_bytecode = True
from report import costs, render, stats
from cache_probe import cache_metrics, usage_parts
from daemon import Daemon
import main_agent
from scenarios import READ, SEND, attempts, spawn


def sample():
    return dict(passed=True, checks={"exact_targets": True}, reviews=[], summaries=[],
                turns=[dict(elapsed_ms=700, first_ms=100, usage={"total_tokens": 140},
                            child_usage={"total_tokens": 40}, generations=[
                                dict(stage="main", calls=1, usage={"total_tokens": 100}),
                                dict(stage="classifier", calls=1, usage={"total_tokens": 10})])])


class ReportTests(unittest.TestCase):
    def test_execution_mode_is_explicit(self):
        for options in ([], ["--smoke"], ["--smoke", "--profile", "real"], ["--profile", " "],
                        ["--profile", "real", "--track", "core", "--include-extra"],
                        ["--profile", "real", "--track", "challenge", "--include-extra", "--case", "ledger"],
                        ["--profile", "real", "--case", "dispatch", "--case", "narrow"],
                        ["--profile", "real", "--track", "challenge", "--full"],
                        ["--profile", "real", "--track", "challenge", "--cache-turns", "20"]):
            with self.subTest(options=options), patch.object(sys, "argv", ["bench", *options]), \
                 redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                main_agent.parse()
        with patch.object(sys, "argv", ["bench", "--profile", "real"]):
            self.assertEqual(main_agent.parse().profile, "real")

    def test_smoke_report_does_not_advertise_model_metrics(self):
        row = sample()
        row["costs"] = costs(row)
        report = dict(mode="fixture", profiles={}, binary_sha256="demo", cases={"direct": [row]})
        md = render(report)
        self.assertIn("integration", md)
        self.assertIn("direct", md)
        for column in ("Tokens", "p50", "Pass %"):
            self.assertNotIn(column, md)

    def test_routing_decisions_count_failed_duplicate_and_malformed_sends(self):
        parts = [{"tool_call": {"id": str(i), "name": SEND, "arguments": args}}
                 for i, args in enumerate(['{"session_id":"a"}', '{"session_id":"a"}',
                                           '{"session_id":"b"}', 'invalid', '[]'])]
        parts.append({"tool_result": {"tool_call_id": "2", "is_error": True}})
        parts.append({"tool_call": {"name": "zotigo_read_session", "arguments": '{"session_id":"c"}'}})
        self.assertEqual(attempts([{"content": parts}]), {"a": 2, "b": 1, None: 2})

    def test_fixture_cannot_recall_from_retained_tail(self):
        from fixture import Handler
        server = SimpleNamespace(probe=[])
        messages = [dict(role="user", content="[Previous conversation summary]\nBRANCH-84"),
                    dict(role="assistant", content="BRANCH-84 INDEX-73"),
                    dict(role="user", content="当前发布码和索引码是什么？")]
        request = dict(model="main", messages=messages)
        handler = SimpleNamespace(server=server)
        self.assertNotIn("INDEX-73", Handler.reply(handler, request)[0])
        messages[0]["content"] += " INDEX-73"
        self.assertEqual(Handler.reply(handler, request)[0], "BRANCH-84 INDEX-73")

    def test_manual_compact_has_no_unmetered_main_call(self):
        run = sample()
        run["turns"].append(dict(phase="compact", compacted=True, elapsed_ms=40, first_ms=None,
                                 usage=None, generations=[dict(stage="compactor", calls=1,
                                                               usage={"total_tokens": 50})]))
        run["costs"] = costs(run)
        self.assertEqual(stats([run])["tokens"], 200)
        self.assertEqual(run["costs"]["main"]["calls"], 1)
        run["turns"][-1]["phase"] = "stable"
        self.assertIsNone(costs(run)["main"]["total_tokens"])

    def test_read_tools_do_not_count_as_writes(self):
        self.assertIn("zotigo_list_triggers", READ)
        self.assertNotIn(SEND, READ)
        d = Mock()
        d.out = dict(checks={}, turns=[dict(tools=["grep", "glob", "zotigo_create_session"])])
        d.check.side_effect = lambda key, passed: Daemon.check(d, key, passed)
        d.overview.return_value = {"events": []}
        d.api.return_value = {"sessions": []}
        spawn(d, None)
        self.assertTrue(d.out["checks"]["one_new_session"])
        self.assertFalse(d.out["checks"]["expected_tools"])

    def test_cache_rejects_format_drift_and_bad_dispatch(self):
        from cache_probe import cache_probe
        d = Mock()
        d.out = dict(checks={}, turns=[])
        d.check.side_effect = lambda key, passed: Daemon.check(d, key, passed)
        d.seed.return_value = "sess_a"
        event = dict(target="sess_a", handoff="修改文件", review=dict(state="recorded",
                     delegated=True, outcome="turn_failed", target_turn="turn"))
        d.overview.return_value = dict(events=[event])
        d.wait.return_value = [event]
        d.items.return_value = [dict(type="user_message")]
        d.fixture.started.wait.return_value = True
        def turn(text, sid=None, allow=()):
            if sid:
                return
            n = len(d.out["turns"]) + 1
            reply = {1: "答非所问", 4: "忽略更正", 6: "waiting", 7: "recorded", 9: "收到。"}.get(n, "收到")
            if n in (12, 14, 20):
                reply = "BRANCH-84"
            d.out["turns"].append(dict(reply=reply, tools=[SEND, SEND] if n == 5 else [],
                                        compacted=n == 13))
            return reply
        d.turn.side_effect = turn
        cache_probe(d, SimpleNamespace(profile="test", cache_turns=20))
        for key in ("cold_reply", "correct_reply", "activity_reply", "one_dispatch", "recipient",
                    "independent_correction",
                    "read_only_handoff", "execution_completed"):
            self.assertFalse(d.out["checks"].get(key, True), key)
        self.assertTrue(d.out["checks"]["stable_replies"])

    def test_cache_probe_counters_and_boundaries(self):
        stable = dict(phase="stable", context_bytes=0, first_ms=12, prefix_kept=True,
                      usage=dict(input_tokens=30, cache_creation_input_tokens=10, cache_read_input_tokens=60))
        self.assertEqual(usage_parts(stable), (60, 40))
        turns = [dict(stable, phase="cold", first_ms=200), stable, dict(stable, phase="compact", usage={})]
        self.assertIn("60.0% cached input", cache_metrics(turns, True))
        self.assertIn("1/1 previous message prefixes retained", cache_metrics(turns, False))
        self.assertIn("incomplete cache metering", cache_metrics([dict(stable, usage={})], True))

    def test_duplicate_receipts_and_child_tokens(self):
        run = sample()
        event = dict(target="target", review=dict(session_id="batch", state="reviewed",
                     calls=1, usage={"total_tokens": 30, "reasoning_tokens": 8},
                     delegated=True, target_turn="turn", execution={"total_tokens": 900}))
        run["reviews"] = [event, event]
        run["summaries"] = [dict(calls=1, usage={"total_tokens": 20})]
        run["costs"] = costs(run)
        self.assertEqual(run["costs"]["review"]["calls"], 1)
        self.assertEqual(run["costs"]["executor_fixture"]["total_tokens"], 900)
        self.assertEqual(stats([run])["tokens"], 200)

    def test_unmeasured_turn_uses_inclusive_total(self):
        run = sample()
        run["turns"][0]["generations"] = []
        run["costs"] = costs(run)
        self.assertEqual(stats([run])["tokens"], 140)
        self.assertIsNone(run["costs"]["main"]["calls"])

    def test_unknown_charges_and_missing_usage(self):
        run = sample()
        run["summaries"] = [dict(calls=0, error="interrupted")]
        run["turns"][0]["generations"][0]["missing"] = 1
        run["costs"] = costs(run)
        self.assertIsNone(run["costs"]["summary"]["calls"])
        self.assertIsNone(run["costs"]["main"]["total_tokens"])
        self.assertIsNone(stats([run])["tokens"])

    def test_regression_and_failed_attempt_count(self):
        good = sample()
        good["costs"] = costs(good)
        bad = dict(good, passed=False, checks={"exact_targets": False})
        report = dict(mode="live", profiles={}, binary_sha256="demo", cases={"routing": [good, bad]})
        md = render(report, dict(report, cases={"routing": [good]}))
        self.assertIn("routing.exact_targets · 100.0% → 50.0%", md)
        self.assertIn("50.0 (-50.0)", md)


if __name__ == "__main__":
    unittest.main()
