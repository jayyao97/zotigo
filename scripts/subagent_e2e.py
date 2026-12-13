"""Opt-in Linux smoke test. Run python3 scripts/subagent_e2e.py /path/to/zotigod.

Requires Codex and bubblewrap (bwrap) on PATH. Runs real workers with disposable homes and a local
model endpoint for both Chat Completions and Responses. No API keys needed.
"""

import datetime
import http.server
import itertools
import json
import re
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
from pathlib import Path


class Model(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        try:
            self.respond()
        except Exception as exc:
            self.server.failure = exc
            raise

    def respond(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        responses = self.path.endswith("/responses")
        inputs = request["input" if responses else "messages"]
        history = json.dumps(inputs)
        self.send_response(200)
        if not request.get("stream"):  # Automatic title generation.
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"choices":[{"message":{"role":"assistant","content":"Review"}}]}')
            return
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        outputs = [m for m in inputs if m.get("role") == "tool"
                   or m.get("type") == "function_call_output"]
        index = len(outputs)
        name, args, text = None, {}, "Review"
        if "PARENT-TASK" in history:
            if index == 0:
                name = "spawn_subagent"
                args = dict(name="reviewer", agent=self.server.child, message="REVIEW-ROUND-ONE",
                            workdir="checkout", timeout_ms=45000)
                if self.server.approval:
                    args["mode"] = "workspace_write"
                if not responses:
                    assert not any(t["function"]["name"] == "spawn" for t in request.get("tools", []))
                if self.server.child == "zotigo":
                    args["profile"] = "review"
                payload = json.dumps(request)
                if re.search(r"zotigo_+spawn_subagent", payload):
                    assert "choose by lifetime" in payload
                    assert bool(re.search(r"zotigo_+send_session_message", payload)) == self.server.workspace
                    assert not re.search(r"zotigo_+send_message\b", payload)
                    self.server.exposed = True
            else:
                found = re.search(r"subagent_[0-9a-f]{16}", str(outputs))
                args = {"subagent_id": found[0] if found else "missing"}
                if self.server.approval and index >= 2:
                    assert "CHILD-UPDATED" in str(outputs), outputs
                    text = "PARENT-FINISHED"
                elif index in (1, 4):
                    name = "wait_subagent"
                elif index == 2:
                    assert "FIRST-FINDING" in str(outputs)
                    name, args = "write_file", dict(path="checkout/review-target.txt", content="FIX-APPLIED")
                elif index == 3:
                    assert "FIRST-FINDING" in str(outputs)
                    assert self.server.target.read_text() == "FIX-APPLIED"
                    name = "send_subagent_message"
                    args["message"] = "REVIEW-AGAIN"
                elif index == 5:
                    assert "NO-FINDINGS" in str(outputs)
                    name, args = "list_subagents", {}
                elif index == 6:
                    assert args["subagent_id"] in str(outputs[-1]) and "completed" in str(outputs[-1])
                    name = "close_subagent"
                else:
                    text = "PARENT-FINISHED"
        elif "REVIEW-ROUND-ONE" in history:
            if self.server.child == "zotigo":
                assert request["model"] == "review"
            assert "zotigo_spawn_subagent" not in json.dumps(request)
            assert "zotigo__spawn_subagent" not in json.dumps(request)
            if self.server.pause:
                self.wfile.flush()
                self.server.started.set()
                self.connection.settimeout(20)
                try:
                    # The client must cancel the in-flight model request.
                    if self.connection.recv(1) == b"":
                        self.server.stopped.set()
                except ConnectionResetError:
                    self.server.stopped.set()
                return
            again = "REVIEW-AGAIN" in history
            if again:
                assert "FIRST-FINDING" in history
            if self.server.approval:
                # Codex reports usage after a tool finishes. Complete one
                # read before the write that will block on approval.
                if self.server.read_first and index == 0:
                    name, args = "read_file", dict(path="review-target.txt")
                elif index == int(self.server.read_first):
                    name, args = "write_file", dict(path="review-target.txt", content="FIX-APPLIED")
                else:
                    assert self.server.target.read_text() == "FIX-APPLIED", outputs
                    text = "CHILD-UPDATED"
            elif index == int(again):
                name, args = "read_file", dict(path="review-target.txt")
            else:
                expected = "FIX-APPLIED" if again else "OPEN-ISSUE"
                assert expected in str(outputs[-1]), outputs
                text = "NO-FINDINGS" if again else "FIRST-FINDING"

        call_id = f"call_{index}"
        if responses:
            rid = "resp_" + secrets.token_hex(4)
            self.event("response.created", response=dict(id=rid, status="in_progress", output=[]))
            if name in ("read_file", "write_file"):
                if name == "read_file":
                    prefix = "" if self.server.approval else "test ! -w review-target.txt && "
                    cmd = prefix + "cat review-target.txt"
                else:
                    cmd = "printf FIX-APPLIED > " + args["path"]
                item = dict(type="function_call", call_id=call_id, id=f"fc_{index}",
                            name="exec_command", arguments=json.dumps(dict(cmd=cmd)))
            elif name:
                item = dict(type="function_call", call_id=call_id, id=f"fc_{index}",
                            namespace="zotigo", name=name, arguments=json.dumps(args))
            else:
                item = dict(type="message", id="msg_" + rid, role="assistant",
                            content=[dict(type="output_text", text=text)])
            for phase in ("added", "done"):
                self.event("response.output_item." + phase, output_index=0, item=item)
            usage = dict(input_tokens=40, output_tokens=10, total_tokens=50)
            self.event("response.completed", response=dict(
                id=rid, status="completed", output=[item], usage=usage))
        else:
            if name:
                tool = name if name in ("read_file", "write_file") else "zotigo_" + name
                function = dict(name=tool, arguments=json.dumps(args))
                delta = dict(role="assistant", tool_calls=[
                    dict(index=0, id=call_id, type="function", function=function)])
            else:
                delta = dict(role="assistant", content=text)
            for chunk, reason in [(delta, None), ({}, "tool_calls" if name else "stop")]:
                self.event(None, id="chat", model=request["model"], object="chat.completion.chunk",
                           choices=[dict(index=0, delta=chunk, finish_reason=reason)])
            self.event(None, id="chat", model=request["model"], object="chat.completion.chunk",
                       choices=[], usage=dict(prompt_tokens=40, completion_tokens=10, total_tokens=50))
            self.wfile.write(b"data: [DONE]\n\n")

    def event(self, kind, **data):
        if kind:
            data["type"] = kind
        self.wfile.write(("data: " + json.dumps(data) + "\n\n").encode())


def exercise(binary, codex, parent, child, root, fixture, scenario):
    pause = scenario == "pause"
    fixture.read_first = scenario == "stop" and child == "codex"
    fixture.approval = scenario in ("approve", "stop")
    fixture.failure = None
    fixture.child = child
    fixture.workspace = scenario != "standalone"
    fixture.pause = pause
    fixture.started = threading.Event()
    fixture.stopped = threading.Event()
    fixture.exposed = False
    base = f"http://127.0.0.1:{fixture.server_port}/v1"
    (root / ".zotigo").mkdir()
    (root / ".zotigo/config.yaml").write_text(
        "default_profile: parent\nprofiles:\n" + "".join(
            f"  {name}:\n    provider: openai\n    model: {name}\n    base_url: {base}\n"
            "    api_key: fixture\n    context_window: 128000\n    max_output_tokens: 8192\n"
            for name in ["parent", "review"]))
    (root / ".codex").mkdir()
    (root / ".codex/config.toml").write_text(
        'sandbox_mode = "workspace-write"\nmodel_provider = "fixture"\n[model_providers.fixture]\nname = "fixture"\n'
        f'base_url = "{base}"\nwire_api = "responses"\n')
    token = secrets.token_hex(32)
    (root / "token").write_text(token)
    (root / "token").chmod(0o600)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        address = f"127.0.0.1:{sock.getsockname()[1]}"

    def api(path, data=None):
        request = urllib.request.Request(
            "http://" + address + path,
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + token},
            data=json.dumps(data).encode() if data is not None else None)
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response)["data"]

    env = dict(HOME=str(root), PATH=f"{Path(shutil.which('bwrap')).parent}:/usr/bin:/bin",
               XDG_CACHE_HOME=str(root / "cache"), CODEX_HOME=str(root / ".codex"),
               ZOTIGO_CODEX_BINARY=codex)
    with (root / "daemon.log").open("w") as log:
        proc = subprocess.Popen([binary, "--addr", address, "--auth-token-file", root / "token"],
                                cwd=root, env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            for _ in range(100):
                try:
                    assert api("/health")["process_id"] == str(proc.pid)
                    break
                except OSError:
                    time.sleep(0.1)
            else:
                raise RuntimeError("test daemon did not start")
            settings = dict(agent=parent, approval_policy="manual" if fixture.approval else "bypass_permissions")
            if scenario == "standalone":
                parent_root = root / "standalone"
                parent_root.mkdir()
                settings["working_directory"] = str(parent_root)
            else:
                project = api("/projects", {"name": "fixture"})["id"]
                ws = api(f"/projects/{project}/workspaces", {"title": "review", "sources": []})
                parent_root = Path(ws["root_path"])
                settings["workspace_id"] = ws["id"]
            fixture.target = parent_root / "checkout" / "review-target.txt"
            fixture.target.parent.mkdir()
            fixture.target.write_text("OPEN-ISSUE")
            if parent == "zotigo":
                settings["profile"] = "parent"
            else:
                models = api("/agents/codex/prepare", {})["models"]
                model = next(m for m in models if m["is_default"])
                settings.update(model=model["id"], reasoning_effort=model["supported_reasoning_efforts"][0])
            session = api("/sessions", settings)["id"]
            api(f"/sessions/{session}/messages", {"text": "PARENT-TASK"})
            if pause:
                assert fixture.started.wait(15), "child never reached model"
                api(f"/sessions/{session}/pause", {})
                assert fixture.stopped.wait(8), "parent pause did not stop child"
            handled = set()
            for _ in range(240):
                items = api(f"/sessions/{session}/items?limit=100")["items"]
                if fixture.approval:
                    for event in items:
                        if event["type"] != "approval_request":
                            continue
                        req = event["approval"]
                        if req["id"] in handled:
                            continue
                        handled.add(req["id"])
                        if req["id"].startswith("apr_child_"):
                            assert req["pending"][0]["source"] == "subagent:reviewer"
                            assert fixture.target.read_text() == "OPEN-ISSUE"
                        stop = (scenario == "stop" and req["id"].startswith("apr_child_")
                                and "FIX-APPLIED" in str(req))
                        decisions = [dict(tool_call_id=p["tool_call_id"], approved=not stop)
                                     for p in req["pending"]]
                        api(f"/sessions/{session}/approvals/{req['id']}",
                            {"decisions": decisions, "stop_turn": stop})
                if any(i["type"] in ("turn_completed", "turn_interrupted", "turn_failed") for i in items):
                    break
                time.sleep(0.25)
            if fixture.failure:
                raise fixture.failure
            assert fixture.exposed, str(items)[-550:]
            assert len(api("/catalog/sessions")["sessions"]) == 1
            if pause or scenario == "stop":
                if scenario == "stop":
                    assert any(a.startswith("apr_child_") for a in handled)
                    child_usage = [i["subagent"]["usage"]["total_tokens"] for i in items
                                   if i.get("subagent", {}).get("usage")]
                    assert child_usage and child_usage[-1] >= 50, child_usage
                    assert items[-1]["turn"]["usage"]["total_tokens"] == 100 + child_usage[-1], items[-1]
                assert fixture.target.read_text() == "OPEN-ISSUE"
                assert items[-1]["type"] == "turn_interrupted", items[-1]
                print(f"PASS {scenario} {parent} -> {child}", flush=True)
                return
            assert items[-1]["type"] == "turn_completed", items[-1]
            rounds = [i for i in items if i.get("subagent")]
            tool_types = {"tool_call", "tool_result"}
            details = [part for i in rounds for part in i.get("content", []) if part["type"] in tool_types]
            rounds = [i for i in rounds if not any(p["type"] in tool_types for p in i.get("content", []))]
            rounds = [i for i in rounds if not (i["subagent"]["status"] == "running" and i["subagent"].get("usage"))]
            if not fixture.approval:
                assert items[-1]["turn"]["usage"]["total_tokens"] == 600, items[-1]
                day = datetime.datetime.now(datetime.timezone.utc).date()
                for _ in range(100):
                    usage = api(f"/usage/sessions?tz=UTC&from={day}&to={day}")["sessions"]
                    if usage:
                        break
                    time.sleep(0.05)
                assert len(usage) == 1 and usage[0]["total"] == 600 and usage[0]["turns"] == 1, usage
                assert [p["type"] for p in details] == ["tool_call", "tool_result"] * 2, details
                assert "OPEN-ISSUE" in str(details[1]) and "FIX-APPLIED" in str(details[3])
            reports = parent_root / "artifacts" / "subagent-reports"
            saved = {file.read_text() for file in reports.glob("*.md")}
            assert all(Path(i["subagent"]["workdir"]) == fixture.target.parent for i in rounds)
            if fixture.approval:
                assert any(a.startswith("apr_child_") for a in handled), handled
                assert [i["subagent"]["status"] for i in rounds] == [
                    "running", "waiting_approval", "running", "completed"], rounds
                assert saved == {"CHILD-UPDATED"}
                print(f"PASS approve {parent} -> {child}", flush=True)
                return
            assert saved == {"FIRST-FINDING", "NO-FINDINGS"}
            assert [i["subagent"]["status"] for i in rounds] == [
                "running", "completed", "running", "completed"], rounds
            assert "FIRST-FINDING" in str(rounds[1]) and "NO-FINDINGS" in str(rounds[3])
            assert "PARENT-FINISHED" in str(items) and "closed" in str(items)
            print(f"PASS {scenario} {parent} -> {child}", flush=True)
        except Exception:
            print((root / "daemon.log").read_text()[-1800:], file=sys.stderr)
            raise
        finally:
            proc.terminate()
            proc.wait(timeout=10)


if __name__ == "__main__":
    codex = shutil.which("codex")
    if not codex or not shutil.which("bwrap") or len(sys.argv) != 2:
        raise SystemExit(__doc__)
    binary = Path(sys.argv[1]).resolve(strict=True)
    pairs = list(itertools.product(("codex", "zotigo"), repeat=2))
    for parent, child, scenario in [(*pair, "review") for pair in pairs] + [
            (p, c, mode) for p, c in pairs if p != c for mode in ("standalone", "pause", "approve", "stop")]:
        with tempfile.TemporaryDirectory(prefix="zsa-") as tmp:
            with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
                threading.Thread(target=server.serve_forever, daemon=True).start()
                try:
                    exercise(binary, codex, parent, child, Path(tmp), server, scenario)
                finally:
                    server.shutdown()
