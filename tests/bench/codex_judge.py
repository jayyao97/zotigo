"""One ephemeral, structured, no-action Codex turn per blind evaluation."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading


def exchange(proc, cwd, model, effort, instructions, evidence, schema, metrics):
    def send(**message):
        proc.stdin.write(json.dumps(message) + "\n")
        proc.stdin.flush()

    def receive():
        line = proc.stdout.readline()
        if not line:
            raise RuntimeError("judge stopped")
        message = json.loads(line)
        if not isinstance(message, dict) or not isinstance(message.get("params", {}), dict):
            raise RuntimeError("invalid judge message")
        if "error" in message:
            raise RuntimeError("judge RPC failed")
        if "method" in message and "id" in message:
            raise RuntimeError("unexpected judge request")
        return message

    def call(seq, method, **params):
        send(id=seq, method=method, params=params)
        while True:
            message = receive()
            if message.get("id") == seq:
                return message["result"]

    call(1, "initialize", clientInfo=dict(name="bench_judge", version="1"),
         capabilities=dict(experimentalApi=True))
    send(method="initialized", params={})
    info = call(2, "thread/start", model=model, ephemeral=True, cwd=cwd, sandbox="read-only",
                config={"model_reasoning_effort": effort, "web_search": "disabled"},
                approvalPolicy="never", allowProviderModelFallback=False, dynamicTools=[],
                baseInstructions=instructions)
    if info["model"] != model or info["reasoningEffort"] != effort:
        raise RuntimeError("unexpected judge configuration")
    thread = info["thread"]["id"]
    response = call(3, "turn/start", threadId=thread, model=model, effort=effort,
                    input=[dict(type="text", text=json.dumps(evidence, ensure_ascii=False))],
                    outputSchema=schema)
    turn = response["turn"]["id"]
    answer = None
    while True:
        message = receive()
        params = message.get("params", {})
        if params.get("threadId") != thread or params.get("turnId", turn) != turn:
            continue
        method = message["method"]
        if method == "thread/tokenUsage/updated":
            usage = params["tokenUsage"]["total"]
            if (not isinstance(usage, dict) or "totalTokens" not in usage
                    or any(type(value) is not int or value < 0 for value in usage.values())):
                raise RuntimeError("invalid judge usage")
            metrics["usage"] = usage
        if method in ("item/started", "item/completed"):
            item = params["item"]
            if item["type"] not in ("agentMessage", "userMessage", "reasoning"):
                raise RuntimeError("unexpected judge action")
            if method == "item/completed" and item["type"] == "agentMessage":
                answer = item["text"]
        if method == "turn/completed" and params["turn"]["id"] == turn:
            if params["turn"]["status"] != "completed" or not answer:
                raise RuntimeError("incomplete judge turn")
            return json.loads(answer)


def evaluate(model, effort, instructions, evidence, schema, metrics, timeout=120):
    # Never load personal instructions, project configuration or host MCP tools.
    source = Path(os.environ.get("CODEX_HOME", Path.home() / ".codex"))
    keys = ("PATH", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy")
    env = {key: os.environ[key] for key in keys if key in os.environ}
    with tempfile.TemporaryDirectory(prefix="bench-judge-") as cwd:
        home = Path(cwd) / ".codex"
        home.mkdir(mode=0o700)
        shutil.copyfile(source / "auth.json", home / "auth.json")
        (home / "auth.json").chmod(0o600)
        env.update(HOME=cwd, CODEX_HOME=str(home))
        cmd = ["codex", "app-server", "--disable", "shell_tool", "--disable", "multi_agent"]
        with subprocess.Popen(cmd, env=env, cwd=cwd, text=True, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
            timer = threading.Timer(timeout, proc.kill)
            timer.start()
            try:
                return exchange(proc, cwd, model, effort, instructions, evidence, schema, metrics)
            finally:
                timer.cancel()
                proc.kill()
