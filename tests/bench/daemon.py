"""Disposable daemon and public API client for the opt-in Main Agent bench."""
import contextlib
import datetime as dt
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

from fixture import provider
from scenarios import attempts


class APIError(RuntimeError):
    def __init__(self, path, response):
        super().__init__(f"{path.split('?')[0]} returned HTTP {response.code}")
        self.status = response.code
        try:
            self.detail = json.loads(response.read(4096)).get("message")
        except (ValueError, AttributeError, OSError):
            self.detail = None


def profile_name(value):
    if not value.strip():
        raise ValueError("empty profile")
    return value


def profiles(args):
    if not args.profile:
        return {}
    import yaml  # Only needed for live runs.
    source = yaml.safe_load(args.config.read_text())["profiles"]
    names = {args.profile, args.review_profile or args.profile, args.context_profile or args.profile}
    # Copy only selected profiles and referenced classifiers. Never load host hooks,
    # observability, skills or MCP configuration into the benchmark home.
    selected = {}
    while names:
        name = names.pop()
        if name in selected:
            continue
        if name not in source or name.lower().startswith("bench-") or not source[name].get("model"):
            raise ValueError(f"Missing or reserved profile {name}")
        selected[name] = source[name]
        classifier = (source[name].get("safety") or {}).get("classifier") or {}
        if classifier.get("profile"):
            names.add(classifier["profile"])
    return selected


class Daemon:
    def __init__(self, address, token, proc, fixture, args):
        self.base = "http://" + address
        self.token = token
        self.proc = proc
        self.http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        self.fixture = fixture
        self.profile = args.profile or "bench-main"
        self.timeout = args.timeout
        self.out = dict(checks={}, turns=[], reviews=[], summaries=[])
        self.main = None

    def api(self, path, data=None, method=None, *, timeout=10):
        request = urllib.request.Request(self.base + path, method=method,
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + self.token},
            data=json.dumps(data).encode() if data is not None else None)
        try:
            with self.http.open(request, timeout=timeout) as response:
                return json.load(response)["data"]
        except urllib.error.HTTPError as err:
            raise APIError(path, err) from None

    def wait(self, read, label, timeout=None):
        deadline = time.monotonic() + (timeout or self.timeout)
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError("daemon stopped")
            result = read()
            if result:
                return result
            time.sleep(.12)
        raise TimeoutError(label)

    def check(self, name, passed):
        self.out["checks"][name] = self.out["checks"].get(name, True) and bool(passed)

    def workspace(self, name):
        project = self.api("/projects", dict(name=name))["id"]
        ws = self.api(f"/projects/{project}/workspaces", dict(title=name, sources=[]))
        self.wait(lambda: self.api("/workspaces/" + ws["id"])["status"] == "ready", "workspace")
        return ws["id"]

    def seed(self, name, *messages):
        sid = self.api("/sessions", dict(workspace_id=self.workspace(name),
                                         agent="zotigo", profile="bench-seed"))["id"]
        history = [dict(request=message, reply=self.turn(message, sid)) for message in messages]
        self.out.setdefault("seeds", []).append(dict(name=name, session=sid, messages=history))
        return sid

    def enable(self, args, review=False, memory=False):
        self.api("/main-agent/settings", dict(enabled=True, initial_profile=self.profile,
            review_enabled=review, context_enabled=memory,
            review_profile=args.review_profile or args.profile or "bench-review",
            context_profile=args.context_profile or args.profile or "bench-memory"), "PATCH")
        self.main = self.api("/main-agent", {})["session_id"]

    def items(self, sid, after=0):
        # The default page is the newest. Follow only prev_cursor since
        # has_more also includes newer pages we already read.
        path = f"/sessions/{sid}/items?limit=100"
        page = self.api(path)
        pages = [page["items"]]
        while page["prev_cursor"] and pages[-1][0]["sequence"] > after + 1:
            before = pages[-1][0]["sequence"]
            if int(page["prev_cursor"]) != before:
                raise RuntimeError("invalid session item cursor")
            page = self.api(f"{path}&before={before}")
            if not page["items"] or page["items"][-1]["sequence"] >= before:
                raise RuntimeError("session item pagination stalled")
            pages.append(page["items"])
        return [item for rows in reversed(pages) for item in rows if item["sequence"] > after]

    def turn(self, prompt, sid=None, allow=()):
        target = sid or self.main
        latest = self.api(f"/sessions/{target}/items?limit=1")["items"]
        start_seq = latest[-1]["sequence"] if latest else 0
        start = time.monotonic()
        self.api(f"/sessions/{target}/messages", {"text": prompt})

        handled = set()

        def terminal():
            items = [i for i in self.items(target, start_seq) if not i.get("subagent")]
            for i in items:
                if i["type"] == "approval_request":
                    pending = i["approval"]
                    if pending["id"] in handled:
                        continue
                    if any(p["tool_name"] not in allow for p in pending["pending"]):
                        raise RuntimeError("unexpected approval: " + pending["pending"][0]["tool_name"])
                    handled.add(pending["id"])
                    decisions = [dict(tool_call_id=p["tool_call_id"], approved=True) for p in pending["pending"]]
                    self.api(f"/sessions/{target}/approvals/{pending['id']}", {"decisions": decisions})
                if i["type"] in ("turn_completed", "turn_failed", "turn_interrupted"):
                    return items, i
            return None

        try:
            items, end = self.wait(terminal, "foreground" if not sid else "seed")
        except TimeoutError:
            if not sid:
                self.out["timeout_ms"] = round(1000 * (time.monotonic() - start))
            raise
        elapsed = round((time.monotonic() - start) * 1000)
        turn = end["turn"]
        replies = [p["text"] for i in items if i["type"] == "assistant_message"
                   for p in i.get("content", []) if p["type"] == "text" and p.get("text")]
        reply = replies[-1].strip() if replies else ""
        if not sid:
            turn = next(t for t in self.overview()["turns"] if t["id"] == turn["id"])
            self.check("main_profile", turn["runtime"]["profile_name"] == self.profile)
            self.last_send_attempts = attempts(items)
            calls = [p["tool_call"]["name"] for i in items for p in i.get("content", []) if p.get("tool_call")]
            # Retain outcomes only. Provider errors and raw payloads can contain secrets.
            outcomes = {part["tool_result"]["tool_call_id"]: bool(part["tool_result"].get("is_error"))
                        for item in items for part in item.get("content", []) if part.get("tool_result")}
            tool_errors = [outcomes.get(part["tool_call"].get("id"))
                           for item in items for part in item.get("content", []) if part.get("tool_call")]
            self.out["turns"].append(dict(prompt=prompt, reply=reply, visible=replies,
                tool_errors=tool_errors,
                compacted=any(i["type"] == "context_compacted" for i in items),
                status=end["type"], tools=calls, elapsed_ms=elapsed, first_ms=turn.get("first_text_ms"),
                context_bytes=(turn.get("runtime") or {}).get("context_bytes", 0),
                usage=turn.get("usage"), generations=turn.get("generations", []),
                child_usage=turn.get("child_usage")))
        if end["type"] != "turn_completed":
            raise RuntimeError(("seed" if sid else "main") + " " + end["type"])
        return reply

    def overview(self):
        return self.api("/main-agent")

    def summaries(self):
        now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
        since = (now - dt.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ")
        until = (now + dt.timedelta(minutes=1)).strftime("%Y-%m-%dT%H:%M:%SZ")
        return self.api(f"/main-agent?view=usage&since={since}&until={until}")["context_runs"]


@contextlib.contextmanager
def daemon(args, selected):
    with lab(selected) as (root, fixture), instance(args, root, fixture) as client:
        yield client


@contextlib.contextmanager
def lab(selected):
    with tempfile.TemporaryDirectory(prefix="main-bench-") as name, provider() as fixture:
        root = Path(name)
        config = root / ".zotigo"
        config.mkdir()
        local = {"bench-" + stage: dict(provider="openai", model=stage,
                 api_key="fixture", base_url=f"http://127.0.0.1:{fixture.server_port}/v1")
                 for stage in ["main", "seed", "review", "memory"]}
        (config / "config.yaml").write_text(json.dumps(dict(default_profile="bench-seed",
                                              profiles={**selected, **local})))
        yield root, fixture


@contextlib.contextmanager
def instance(args, root, fixture, *, codex_live=False):
    name = str(root)
    token = secrets.token_hex(32)
    (root / "token").write_text(token)
    (root / "token").chmod(0o600)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        address = f"127.0.0.1:{sock.getsockname()[1]}"
    env = dict(HOME=name, PATH=os.environ["PATH"], XDG_CACHE_HOME=str(root / "cache"),
               LANG="C.UTF-8")
    if codex_live:
        for key in ("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
                    "ZOTIGO_CODEX_BINARY"):
            if key in os.environ:
                env[key] = os.environ[key]
        env.update(CODEX_HOME=str(root / ".codex"))
    with (root / "daemon.log").open("w") as log:
        proc = subprocess.Popen([args.binary, "--addr", address, "--auth-token-file", root / "token"],
            cwd=name, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        client = Daemon(address, token, proc, fixture, args)

        def ready():
            try:
                return client.api("/health")["process_id"] == str(proc.pid)
            except urllib.error.URLError:
                return False

        try:
            client.wait(ready, "daemon startup", 15)
            yield client
        finally:
            fixture.release.set()
            if proc.poll() is None:
                proc.terminate()
            try:
                proc.wait(6)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
