"""Manual recovery probes. Only synthetic sessions and a loopback model."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import json
from pathlib import Path
import re
import threading
import time
import urllib.error
import urllib.request
from unittest.mock import patch

from daemon import instance, lab as isolated_home
from fixture import Handler, message_text
from scenarios import SEND


@contextmanager
def lab(hold=False):
    with isolated_home({}) as (root, fixture):
        fixture.calls = []
        fixture.receipts = []
        fixture.hold_review = hold
        fixture.reviewing = threading.Event()
        fixture.finish = threading.Event()
        yield root, fixture


def require(ok, detail):
    if not ok:
        raise RuntimeError(detail)


def crash(d):
    d.proc.kill()
    d.proc.wait(6)


def restart(args, during_review):
    with lab(during_review) as (root, fixture):
        with instance(args, root, fixture) as d:
            sid = d.seed("赤道", "赤道的验收报告在这里继续核对。")
            d.enable(args, review=True)
            fixture.release.clear()
            d.turn("请把赤道这份核验报告交给原会话继续。", allow=[SEND])
            require(fixture.started.wait(10), "executor not started")
            main = d.main
            fixture.release.set()
            try:
                if during_review:
                    require(fixture.reviewing.wait(15), "review not started")
                else:
                    d.wait(lambda: state(d) == ["queued"], "review not queued", 10)
                crash(d)
            finally:
                fixture.finish.set()
        with instance(args, root, fixture) as d:
            expected = "interrupted" if during_review else "reviewed"
            d.wait(lambda: state(d) == [expected], expected)
            require(len(d.overview()["turns"]) == 1 and d.overview()["session_id"] == main,
                    "foreground wake or identity change")
            require(sum(i["type"] == "user_message" for i in d.items(sid)) == 2,
                    "executor replay or loss")
            require(fixture.calls.count("review") == 1, "review replay or loss")


def state(d):
    return sorted(e["review"]["state"] for e in d.overview()["events"])


def fire(d, receipt, text, expected):
    key, token = receipt
    request = urllib.request.Request(d.base + "/triggers/" + key + "/fire",
        headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
        data=json.dumps({"text": text}).encode())
    try:
        with d.http.open(request, timeout=5) as response:
            code = response.status
    except urllib.error.HTTPError as err:
        code = err.code
        err.close()
    require(code == expected, f"fire expected {expected}, got {code}")


def callbacks(args):
    with lab() as (root, fixture):
        with instance(args, root, fixture) as d:
            d.enable(args, review=True)
            for title in ["first", "second"]:
                d.turn("register callback " + title, allow=["zotigo_create_callback"])
            require(len(fixture.receipts) == 2, "missing callback credentials")
            a, b = fixture.receipts
            fire(d, b, "payload-b", 202)
            fire(d, b, "payload-b", 200)
            fire(d, a, "payload-a", 202)
            d.api("/main-agent/settings", dict(enabled=False), "PATCH")
        with instance(args, root, fixture) as d:
            fire(d, a, "payload-a", 200)
            fire(d, a, "changed", 409)
            d.api("/main-agent/settings", dict(enabled=True, review_enabled=True), "PATCH")
            d.wait(lambda: state(d) == ["recorded", "recorded"], "disabled receipts")
            require(len(d.overview()["turns"]) == 2 and "review" not in fixture.calls,
                    "callbacks woke a disabled agent")
            require({e["id"]: e["title"] for e in d.overview()["events"]} ==
                    {a[0]: "first", b[0]: "second"}, "callback mismatch")
            payloads = {}
            for event in d.overview()["events"]:
                task = d.api("/main-agent?view=task&task_id=" + event["review"]["task_id"])
                payloads.update({e["id"]: e.get("untrusted_callback") for e in task["events"]})
            require(payloads == {a[0]: "payload-a", b[0]: "payload-b"}, "callback payload changed")


def burst(args):
    count = 8
    with lab() as (root, fixture), instance(args, root, fixture) as d:
        ids = [d.seed(f"concurrent-{i}") for i in range(count)]
        d.enable(args, review=True, memory=True)
        with ThreadPoolExecutor(count) as pool:
            list(pool.map(lambda sid: d.turn("PINE-481", sid), ids))
        runs = d.wait(lambda: rows if len(rows := d.summaries()) >= count else None,
                      "context summaries", 90)
        require(len(runs) == count and {r["session_id"] for r in runs} == set(ids)
                and all(r["calls"] == 1 and not r.get("error") for r in runs), "summary mismatch")
        require(not d.overview()["turns"] and not d.overview()["events"], "unexpected wake")
        d.api("/main-agent/settings", dict(enabled=False), "PATCH")
        d.turn("quiet", ids[0])
        time.sleep(42)  # 30 seconds to settle and a 10 second polling interval.
        require(fixture.calls.count("memory") == count and "review" not in fixture.calls
                and "main" not in fixture.calls, "unexpected inference")


def rollback(args):
    previous = argparse.Namespace(**{**vars(args), "binary": args.previous_binary})
    with lab() as (root, fixture):
        with instance(previous, root, fixture) as d:
            sid = d.seed("legacy", "before")
        with instance(args, root, fixture) as d:
            require(not d.api("/main-agent/settings")["enabled"], "enabled on upgrade")
            d.turn("after", sid)
            d.enable(args)
            main = d.main
            d.turn("计算 19 * 23")
            d.api("/main-agent/settings", dict(enabled=False), "PATCH")
        with instance(previous, root, fixture) as d:
            d.turn("rollback", sid)
        with instance(args, root, fixture) as d:
            d.turn("upgrade again", sid)
            require(sum(i["type"] == "user_message" for i in d.items(sid)) == 4, "history lost")
            require(not d.api("/main-agent/settings")["enabled"], "opt-out lost")
            d.api("/main-agent/settings", dict(enabled=True), "PATCH")
            require(d.api("/main-agent", {})["session_id"] == main and
                    len(d.overview()["turns"]) == 1, "assistant lost")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--previous-binary", type=Path)
    parser.set_defaults(profile=None, review_profile=None, context_profile=None, timeout=30)
    args = parser.parse_args()
    args.binary = args.binary.resolve(strict=True)
    if args.previous_binary:
        args.previous_binary = args.previous_binary.resolve(strict=True)
    reply = Handler.reply

    def probe(handler, request):
        server = handler.server
        server.calls.append(request["model"])
        last = request["messages"][-1]
        text = message_text(last)
        if last["role"] == "user" and "register callback " in text:
            return "", [("create_callback", dict(title=text.split("register callback ")[-1].split()[0],
                                                 on_fire="verify receipt", delivery_mode="queue"))]
        if last["role"] == "tool" and "callback_token" in text:
            fields = dict(re.findall(r'"(trigger_id|callback_token)"\s*:\s*"([^"]+)"', text))
            server.receipts.append((fields["trigger_id"], fields["callback_token"]))
        return reply(handler, request)

    cases = {"queued": lambda: restart(args, False), "running": lambda: restart(args, True),
             "callbacks": lambda: callbacks(args), "burst": lambda: burst(args)}
    if args.previous_binary:
        cases = {"rollback": lambda: rollback(args), **cases}
    with patch.object(Handler, "reply", probe):
        for case, execute in cases.items():
            execute()
            print(case, "PASS", flush=True)


if __name__ == "__main__":
    main()
