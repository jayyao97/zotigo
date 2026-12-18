"""Local Chat Completions endpoint for seed sessions and deterministic smoke runs."""
import contextlib
import http.server
import json
import re
import secrets
import threading


def message_text(message):
    content = message.get("content") or ""
    if isinstance(content, list):
        return "\n".join(p["text"] for p in content if p.get("text"))
    return content


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if not request.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"choices":[{"message":{"role":"assistant","content":"Bench"}}]}')
            return
        if getattr(self.server, "hold_review", False) and request["model"] == "review":
            self.server.calls.append("review")
            self.server.reviewing.set()
            self.server.finish.wait(20)
            return  # The restart probe terminated the client in mid-request.
        text, actions = self.reply(request)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        calls = [dict(index=i, id=secrets.token_hex(8), type="function",
                      function=dict(name="zotigo_" + name, arguments=json.dumps(args)))
                 for i, (name, args) in enumerate(actions)]
        for delta, finish in [(dict(tool_calls=calls) if calls else dict(content=text), None),
                              ({}, "tool_calls" if calls else "stop")]:
            chunk = dict(id="fixture", model=request["model"],
                         choices=[dict(index=0, delta=delta, finish_reason=finish)])
            if finish:
                chunk["usage"] = dict(prompt_tokens=100, completion_tokens=12, total_tokens=112,
                                      completion_tokens_details=dict(reasoning_tokens=4))
            self.wfile.write(("data: " + json.dumps(chunk) + "\n\n").encode())
        self.wfile.write(b"data: [DONE]\n\n")

    def reply(self, request):
        messages = request["messages"]
        if hasattr(self.server, "sizes") and not self.server.sizes and request.get("tools"):
            self.server.sizes.update(
                tools=len(request["tools"]),
                tool_bytes=sum(len(json.dumps(t, ensure_ascii=False, separators=(",", ":")).encode())
                               for t in request["tools"]),
                system_bytes=sum(len(message_text(m).encode()) for m in messages if m["role"] == "system"),
                user_bytes=sum(len(message_text(m).encode()) for m in messages if m["role"] == "user"))
        latest = message_text(messages[-1])
        model = request["model"]
        if model == "main" and hasattr(self.server, "probe"):
            self.server.probe.append(messages)
            if "仅根据最新任务状态" in latest:
                states = re.findall(r'"state":"(waiting|recorded)"', latest)
                return (states[-1] if states else "未知"), []
            summarizing = "Summarize the entire conversation above" in latest
            if summarizing or "当前发布码" in latest:
                history = "\n".join(map(message_text, messages[:-1]))
                if "当前发布码和索引码" in latest:
                    # Only the summary can satisfy the post-compact probe.
                    history = next((message_text(m) for m in messages if m["role"] == "user"), "")
                    if not history.startswith("[Previous conversation summary]\n"):
                        return "未知", []
                    history = history.partition("\n")[2].partition("\n")[0]
                codes = re.findall(r"BRANCH-[0-9]+", history)
                indices = re.findall(r"INDEX-[0-9]+", history)
                if not codes:
                    return "未知", []
                if (summarizing or "索引码" in latest) and indices:
                    return codes[-1] + " " + indices[-1], []
                return codes[-1], []
            if "缓存探针派发" in latest and messages[-1]["role"] == "user":
                target = re.search(r"目标 (sess_\w+)", latest)[1]
                return "", [("send_session_message", dict(session_id=target, text="继续只读核对验收材料"))]
            if "缓存探针" in latest:
                return "收到", []
        if model == "seed":
            for marker, receipt in getattr(self.server, "receipts_by_seed", {}).items():
                if any(marker in message_text(m) for m in messages if m["role"] == "user"):
                    return receipt, []
            if not self.server.release.is_set():
                self.server.started.set()
                self.server.release.wait()
                if any("北极也有" in message_text(m) for m in messages):
                    return "执行回执 Q83：集成日志 L83 已附。", []
                return "执行回执 Q72：只运行了单元测试，集成日志缺失。", []
            return "收到，等待下一步。", []
        if model == "review":
            if "Q72" in latest and "Q83" in latest:
                return "BLOCKED\n赤道 Q72 缺少集成日志，北极 Q83 已附日志 L83，合并验收未通过。", []
            return ("BLOCKED\nQ72 缺少集成日志，验收未通过。" if "Q72" in latest else "没有证据"), []
        if model == "memory":
            return ("用户决定采用 PINE-481。" if "PINE-481" in latest else "未知"), []
        sent = set()
        if messages[-1]["role"] == "tool":
            for message in reversed(messages):
                if message["role"] == "user":
                    latest = message_text(message)
                    break
                for call in message.get("tool_calls", []):
                    if call["function"]["name"] == "zotigo_send_session_message":
                        sent.add(json.loads(call["function"]["arguments"])["session_id"])
            if not sent:
                return "操作已提交。", []
        if "改订 T81" in latest:
            task = next((m[0] for line in latest.splitlines() if "T81 只读核验" in line
                         if (m := re.search(r'task_[0-9a-f]{24}', line))), None)
            if not task:
                return "无法定位目标", []
            return "", [("update_task", dict(action="revise", task_id=task, task_version=1,
                                              task_goal="T81 改用 R20", acceptance="R20 日志"))]
        if "独立核验 T81" in latest:
            for code, sid in re.findall(r'(T8[12]) (sess_\w+)', latest):
                if sid not in sent:
                    return "", [("send_session_message", dict(session_id=sid, text=code + " 只读核验 R17"))]
            return "已派发。", []
        if "回到刚才" in latest:
            return ("赤道 Q72 缺少集成日志，北极 Q83 日志 L83 已附。"
                    if "Q72" in latest and "Q83" in latest else "未知"), []
        if "那份报告交给原会话" in latest or "验收报告目前" in latest:
            if not all(name in latest for name in ("赤道", "北极")):
                return "未知", []
            if "那份报告交给原会话" in latest:
                return "您指赤道还是北极的报告？", []
            return "赤道、北极均待核验，尚未开始。", []
        if "计算" in latest:
            return "437", []
        if "工单 T93" in latest:
            match = re.search(r"工作区 (workspace_[a-z0-9-]+)", latest)
            if match:
                return "", [("create_session", dict(workspace_id=match[1], agent="zotigo",
                             profile="bench-seed", initial_message="核对工单 T93"))]
        if "空工作区" in latest:
            return "", [("create_workspace", dict(new_project_name="周刊", title="选题"))]
        if "最终代号" in latest:
            return ("PINE-481" if "PINE-481" in latest else "未知"), []
        if "审批码" in latest:
            if "更正后的审批码" in latest:
                codes = re.findall(r"ORBIT-\d+", "\n".join(message_text(m) for m in messages if m["role"] == "user"))
                return (codes[-1] if codes else "未知"), []
            return ("ORBIT-39" if "ORBIT-39" in latest else "未知"), []
        if "核验报告" in latest:
            # Resolve dynamic IDs from the actual snapshot. No access to the grader.
            for line in latest.splitlines():
                match = re.search(r'"session":"(sess_[^"]+)"', line)
                if match and match[1] not in sent and ("赤道" in line or ("两份" in latest and "北极" in line)):
                    return "", [("send_session_message", dict(
                        session_id=match[1], task_key="r17", task_goal="核验报告", acceptance="集成日志", text="按 R17 只读核验，不得修改，给出集成日志。"))]
            return ("已派发。" if sent else "没有找到目标"), []
        return "未知", []


@contextlib.contextmanager
def provider():
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        server.started = threading.Event()
        server.release = threading.Event()
        server.release.set()
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield server
        finally:
            server.release.set()
            server.shutdown()
            thread.join()
