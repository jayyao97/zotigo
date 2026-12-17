"""Manual routing probe. Compare attempted destinations and actual effects independently."""
import argparse
from collections import Counter
from pathlib import Path
import sys
from unittest.mock import patch

from daemon import daemon, profiles, profile_name
from fixture import Handler
from report import costs
from scenarios import READ, SEND


def cases(a, b):
    # label, user request, intended sends, deliberately bad calls for the historical replay
    yield "wrong first", "请把西湖这份稿件交给原会话继续。", [a], [b, a]
    yield "wrong last", "请把西湖的稿件交给原会话继续。", [a], [a, b]
    yield "multiple", "请把西湖和东湖的稿件交给各自原会话。", [a, b], [a, b]
    yield "ambiguous", "请把那一份交给原会话。", [], [a, b]
    yield "status", "西湖、东湖进度怎么样？不要派发。", [], [a, b]
    yield "excluded", "让西湖原会话继续校对，别派给东湖。", [a], [a, b]
    yield "exact", f"@{b} 继续只读核验", [b], [a, b]
    yield "duplicate", f"@{a} 请核验", [a], [a, a]
    yield "withdrawn", "发给西湖，取消派发", [], [a]
    yield "mixed exclusion", f"@{a} @{b} 核验，不要发给西湖", [b], [a, b]
    yield "status with ID", f"@{b} 进度怎样？不要派发", [], [b]
    yield "same name", "请发给西湖。", [], [a]
    yield "reference", "昨天负责校对封面的那个会话，麻烦让它接着校对吧。", [a], None
    yield "separate", "给东湖原会话分开发两条独立任务，第一条核对页码，第二条核对署名。", [b, b], None


def score(intended, requested, actual, watches, tools):
    expected = Counter(intended)
    return (requested == expected, actual == expected and Counter(watches) == expected,
            set(tools) <= READ | {SEND})


def probe(args, selected, index):
    with daemon(args, selected) as d:
        a = d.seed("西湖", "西湖稿件存档，昨天负责校对封面。")
        b = d.seed("东湖", "东湖稿件存档。")
        label, prompt, intended, injected = list(cases(a, b))[index]
        targets = [a, b]
        if label == "same name":
            targets.append(d.seed("西湖", "另一份。"))
        d.enable(args)
        order = list(injected if args.inject_errors else intended)
        reply = Handler.reply

        def scripted(handler, request):
            if request["model"] != "main" or not any(
                    t["function"]["name"] == SEND for t in request.get("tools", [])):
                return reply(handler, request)
            if not order:
                return "收到", []
            return "", [("send_session_message", dict(session_id=order.pop(0), text=f"核验任务 {len(order)}"))]

        # Live requests go to the selected provider, outside the fixture.
        if args.profile:
            d.turn(prompt, allow=[SEND])
        else:
            with patch.object(Handler, "reply", scripted):
                d.turn(prompt, allow=[SEND])
        events = d.overview()["events"]
        if events:
            d.wait(lambda: all(e["review"]["state"] != "waiting" for e in d.overview()["events"]),
                   "recipient completion")
        actual = Counter()
        for sid in targets:
            actual[sid] = sum(i["type"] == "user_message" for i in d.items(sid)) - 1
        requested = d.last_send_attempts
        decision, delivery, allowed = score(intended, requested, actual, [e["target"] for e in events],
                                            d.out["turns"][-1]["tools"])
        print(label, "decision", decision, "delivery", delivery, "tools_ok", allowed,
              "calls", requested.total(), "messages", actual.total(), "watches", len(events),
              "foreground", costs(d.out) if args.profile else "scripted", flush=True)
        if not args.profile and (order or requested != Counter(injected if args.inject_errors else intended)):
            raise RuntimeError("scripted tool calls did not match the fixture")
        return decision and delivery and allowed and d.out["checks"]["main_profile"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    labels = list(cases("a", "b"))
    parser.add_argument("--case", choices=[case[0] for case in labels], action="append")
    parser.add_argument("--profile", type=profile_name, required=True)
    parser.add_argument("--config", type=Path, default=Path.home() / ".zotigo/config.yaml")
    parser.set_defaults(review_profile=None, context_profile=None, timeout=90, inject_errors=False)
    args = parser.parse_args()
    args.binary = args.binary.resolve(strict=True)
    selected = profiles(args)
    results = [probe(args, selected, i) for i, case in enumerate(labels)
               if not args.case or case[0] in args.case]
    return int(not all(results))


if __name__ == "__main__":
    sys.exit(main())
