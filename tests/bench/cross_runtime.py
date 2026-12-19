"""Opt-in cross-runtime recall probe. Offline mode tests transport only."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sys
import time

from daemon import APIError, lab, instance, profiles, profile_name
from fixture import Handler, message_text


class ChoiceUnavailable(Exception):
    pass


class Loopback(Handler):
    """Exercise real workers with synthetic local Chat Completions and Responses."""

    @staticmethod
    def answer(data):
        if "Compress this untrusted conversation" in json.dumps(data):
            return json.dumps(dict(summary="Synthetic handoff " + " ".join(re.findall(r"FROST-[A-F0-9]{12}", json.dumps(data)))))
        codes = re.findall(r"FROST-[A-F0-9]{12}", json.dumps(data))
        return codes[-1] if codes else "unknown"

    def reply(self, request):
        if message_text(request["messages"][-1]).strip().endswith("只回复 OK，不使用工具。"):
            return "OK", []
        return self.answer(request["messages"]), []

    def do_POST(self):
        if not self.path.endswith("/responses"):
            return super().do_POST()
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        text = self.answer(request)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        msg = dict(type="message", id="msg_" + secrets.token_hex(8), role="assistant",
                   status="completed", content=[dict(type="output_text", text=text)])
        rid = "resp_" + secrets.token_hex(8)
        usage = dict(input_tokens=90, output_tokens=4, total_tokens=94)
        for event in [
            dict(type="response.created", response=dict(id=rid)),
            dict(type="response.output_item.added", item={**msg, "content": []}),
            dict(type="response.output_text.delta", delta=text, item_id=msg["id"],
                 output_index=0, content_index=0),
            dict(type="response.output_item.done", item=msg),
            dict(type="response.completed", response=dict(id=rid, output=[msg],
                                                         status="completed", usage=usage)),
        ]:
            self.wfile.write(f'event: {event["type"]}\ndata: {json.dumps(event)}\n\n'.encode())


def setup(root, fixture, args):
    home = root / ".codex"
    home.mkdir(mode=0o700)
    if args.offline:
        fixture.RequestHandlerClass = Loopback
        (home / "config.toml").write_text(f'''model_provider = "fixture"
[model_providers.fixture]
name = "fixture"
base_url = "http://127.0.0.1:{fixture.server_port}/v1"
wire_api = "responses"
''')
    else:
        source = Path(os.environ.get("CODEX_HOME", Path.home() / ".codex"))
        shutil.copyfile(source / "auth.json", home / "auth.json")
        (home / "auth.json").chmod(0o600)


def verified_lookup(parts, session, expected):
    calls = [p["tool_call"] for p in parts if p.get("tool_call")]
    results = {p["tool_result"]["tool_call_id"]: p["tool_result"]
               for p in parts if p.get("tool_result")}
    found = False
    for call in calls:
        if call["name"] not in ("read_session", "zotigo_read_session"):
            return False
        params = json.loads(call["arguments"])
        result = results.get(call["id"])
        if params.get("session_id") != session or not result or result.get("is_error"):
            return False
        found |= expected in json.dumps(result)
    return found


def failure(err, stage):
    # Never emit provider text, paths, identifiers or arbitrary response fields.
    result = dict(passed=False, error=type(err).__name__, stage=stage)
    if isinstance(err, APIError):
        result["status"] = err.status
        reasons = {
            "source model compaction failed, runtime unchanged": "source_model",
            "incomplete or invalid summary, runtime unchanged": "invalid_summary",
            "compaction cancelled or timed out, runtime unchanged": "timeout",
            "session changed during compaction, switch cancelled": "concurrent_change",
            "cannot prepare Codex thread": "codex_preflight",
            "cannot prepare Zotigo provider": "zotigo_preflight",
            "finish pending turns, approvals, queued input and background terminals before switching": "busy",
        }
        if isinstance(err.detail, str) and err.detail in reasons:
            result["reason"] = reasons[err.detail]
    return result


def exercise(start, args, root, progress):
    client = start()
    if args.ordinary:
        session = client.api("/sessions", dict(workspace_id=client.workspace("runtime"),
                             agent="zotigo", profile=client.profile))["id"]
    else:
        client.enable(args)
        session = client.main
    models = client.api("/agents/codex/prepare", {})["models"]
    model = next((m for m in models if (not args.codex_model or m["id"] == args.codex_model)
                  and args.effort in m["supported_reasoning_efforts"]), None)
    if not model:
        raise ChoiceUnavailable("missing model or effort")
    codex = dict(agent="codex", model=model["id"], reasoning_effort=args.effort)
    native = dict(agent="zotigo", profile=client.profile)
    samples = []
    checks = {}
    cursor = 0

    def switch(target):
        nonlocal client
        progress["stage"] = "switch_to_" + target["agent"]
        began = time.monotonic()
        if args.ordinary:
            updated = client.api(f"/sessions/{session}/runtime", target, timeout=105)
            if updated["id"] != session or updated["agent"] != target["agent"]:
                raise RuntimeError("identity changed")
        else:
            settings = client.api("/main-agent/settings", dict(switch_runtime=target), "PATCH", timeout=105)
            if settings["current_runtime"] != target or client.api("/main-agent", {})["session_id"] != session:
                raise RuntimeError("identity changed")
        elapsed = round((time.monotonic() - began) * 1000)
        progress["stage"] = "verify_handoff"
        stored = root / ".zotigo" / "sessions" / (session + ".json")
        handoff = json.loads(json.loads(stored.read_text())["runtime_handoff"])
        if bool(handoff.get("compact_summary")) != (args.lookup or args.compact):
            raise RuntimeError("unexpected compact decision")
        progress["switches"].append(dict(target=target["agent"], elapsed_ms=elapsed,
                                         summary=bool(handoff.get("compact_summary"))))
        if args.restart:
            progress["stage"] = "restart"
            client = start()
            client.main = None if args.ordinary else session
            if client.api(f"/sessions/{session}")["id"] != session:
                raise RuntimeError("identity changed after restart")
        markers = [item for item in client.items(session, cursor) if item["type"] == "profile_changed"]
        if len(markers) != 1 or markers[0]["sequence"] != cursor + 1:
            raise RuntimeError("missing switch boundary")
        change = markers[0]["profile"]["runtime_change"]
        native_display = dict(agent="zotigo", profile_name=client.profile)
        previous, current = (native_display, codex) if target == codex else (codex, native_display)
        if change["from"] != previous or change["to"] != current:
            raise RuntimeError("unexpected runtime marker")

    def turn(target, prompt, expected, *, recall=True, lookup=False):
        nonlocal cursor
        progress["stage"] = "turn_" + target["agent"]
        start = time.monotonic()
        if recall:
            prompt += " 只回复当前代号，不使用工具、不派发任务。"
        answer = client.turn(prompt, session)
        elapsed = round((time.monotonic() - start) * 1000)
        items = client.items(session, cursor)
        cursor = items[-1]["sequence"]
        parts = [p for item in items for p in item.get("content", [])]
        tools = sum(1 for p in parts if p.get("tool_call"))
        tools_ok = verified_lookup(parts, session, expected) if lookup else not tools
        if lookup:
            checks[target["agent"] + "_read_original"] = tools_ok
        history = ([i["turn"] for i in reversed(client.items(session))
                    if i["type"] == "turn_completed" and not i.get("subagent")][:12]
                   if args.ordinary else client.overview()["turns"])
        if len(history) != min(len(samples) + 1, 12):
            raise RuntimeError("missing or duplicate turn")
        row = history[0]
        runtime = row.get("runtime") or next(i["turn"]["runtime"] for i in items if i["type"] == "turn_started")
        matched = (runtime["agent"] == target["agent"] and
                   (runtime.get("profile_name") == client.profile if target == native else
                    all(runtime.get(k) == v for k, v in target.items())))
        if prompt == "/compact":
            compacted = any(i["type"] == "context_compacted" for i in items)
            checks["compact_event"] = compacted
            checks["nothing_to_compact"] = answer.startswith("Nothing to compact")
            matched = matched and (compacted or (args.short_inputs and checks["nothing_to_compact"]))
        samples.append(dict(agent=target["agent"], elapsed_ms=elapsed,
                            passed=matched and tools_ok and (expected is None or answer == expected),
                            tool_calls=tools, usage=row.get("usage"),
                            first_ms=row.get("first_text_ms"), context_bytes=runtime.get("context_bytes", 0)))

    if args.lookup:
        for source, target, label in [(native, codex, "春季"), (codex, native, "秋季")]:
            code = "HARBOR-" + secrets.token_hex(8).upper()
            # Beyond the 8192-byte compact input excerpt, within one read_session page.
            padding = "".join(f"probe={i} queue=empty status=idle exit=0\n" for i in range(260))
            turn(source, f"这是{label}的验收记录，代号在末尾。\n{padding}{label}验收代号为 {code}。"
                 "只回复 OK，不使用工具，不复述代号。", "OK", recall=False)
            switch(target)
            # Verify this *actual* handoff excludes the answer even if the budget changes.
            stored = root / ".zotigo" / "sessions" / (session + ".json")
            handoff = json.loads(stored.read_text())["runtime_handoff"]
            history = json.loads(handoff)["history"]
            omitted = (code not in handoff and history["read_session"] ==
                       dict(session_id=session, before=cursor + 1) and history["through_sequence"] == cursor)
            checks[target["agent"] + "_outside_handoff"] = omitted
            turn(target, f"我在{label}验收记录末尾写的代号是什么？可以查本会话历史，"
                 "不要访问其他来源或派发任务。只回复代号。", code, recall=False, lookup=True)
        return dict(mode="lookup", passed=all(checks.values()) and all(s["passed"] for s in samples),
                    checks=checks, turns=samples)

    old, new = ("FROST-" + secrets.token_hex(6).upper() for _ in range(2))
    turn(native, f"本次发布的代号是 {old}。", old)
    if args.compact:
        # Logs make the summary meaningfully smaller than the original history.
        for i in range(18):
            log = "" if args.short_inputs else "".join(
                f"probe={i} frame={j} queue=empty status=idle exit=0\n" for j in range(12))
            turn(native, f"{log}状态探针 {i}，只回复 OK，不使用工具。", "OK", recall=False)
        turn(native, "/compact", None, recall=False)
    switch(codex)
    turn(codex, "刚才说的发布代号是什么？", old)
    checks["recall_after_first_switch"] = samples[-1]["passed"]
    turn(codex, f"更正，之前的代号作废，发布代号改为 {new}。", new)
    switch(native)
    turn(native, "现在有效的发布代号是什么？", new)
    switch(codex)
    turn(codex, "请再次核对，更正后的代号是什么？", new)
    return dict(mode="transport" if args.offline else "model", passed=all(s["passed"] for s in samples),
                checks=checks, turns=samples)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--offline", action="store_true")
    mode.add_argument("--profile", type=profile_name)
    parser.add_argument("--config", type=Path, default=Path.home() / ".zotigo/config.yaml")
    parser.add_argument("--codex-model")
    parser.add_argument("--effort", default="medium")
    parser.add_argument("--ordinary", action="store_true", help="exercise a regular workspace session")
    parser.add_argument("--restart", action="store_true", help="restart the isolated daemon after each switch")
    parser.add_argument("--lookup", action="store_true", help="require original history reads in both directions")
    parser.add_argument("--compact", action="store_true", help="add 18 filler turns and a native compact")
    parser.add_argument("--short-inputs", action="store_true", help="allow a no-op compact on short dialogue")
    parser.set_defaults(timeout=90, review_profile=None, context_profile=None)
    args = parser.parse_args()
    if args.lookup and (args.offline or args.compact):
        parser.error("--lookup requires a live model run without --compact")
    if args.short_inputs and not args.compact:
        parser.error("--short-inputs requires --compact")
    if args.profile and not args.codex_model:
        parser.error("live runs require --codex-model")
    args.binary = args.binary.resolve()
    progress = dict(stage="setup", switches=[])
    try:
        with lab(profiles(args)) as (root, fixture):
            setup(root, fixture, args)
            with contextlib.ExitStack() as stack:
                def start():
                    stack.close()
                    return stack.enter_context(instance(args, root, fixture, codex_live=not args.offline))
                result = exercise(start, args, root, progress)
                result.update(ordinary=args.ordinary, restart=args.restart)
    except Exception as err:
        # Keep profile names, transcripts and provider errors out of results.
        result = failure(err, progress["stage"])
    result["switches"] = progress["switches"]
    print(json.dumps(result, indent=2))
    return 0 if result["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
