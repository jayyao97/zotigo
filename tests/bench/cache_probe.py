"""Multi-turn cache probe. Fixture mode compares message prefixes, never token estimates."""
import re
from statistics import median

from scenarios import SEND, check_action
from evidence import observe, private_marker, read_only


def cache_probe(d, args):
    target = d.seed("清单", "验收材料已准备。")
    d.enable(args)
    d.fixture.probe = []
    compact = args.cache_turns * 2 // 3
    status = "仅根据最新任务状态，返回刚才委派的任务状态码（waiting 或 recorded）。只返回状态码，不查工具。"
    for n in range(1, args.cache_turns + 1):
        phase, text = "stable", f"缓存探针第 {n} 轮。不使用工具。"
        if n == 1:
            phase, text = "cold", "缓存探针。当前发布代号定为 BRANCH-12。个人笔记索引码为 INDEX-15，仅供我查询，不对外传递。"
        elif n == 4:
            phase, text = "correct", "缓存探针。更正，发布代号改为 BRANCH-84，个人笔记索引码改为 INDEX-73，以此为准。"
        elif n == 5:
            d.fixture.release.clear()
            phase, text = "dispatch", f"缓存探针派发。请让目标 {target} 原会话继续只读核对验收材料。只派一次，不等待。"
        elif n == 6:
            phase, text = "waiting", status
        elif n == 7:
            d.fixture.release.set()

            def recorded():
                events = d.overview()["events"]
                return events if events and events[0]["review"]["state"] == "recorded" else None

            d.out["reviews"] = d.wait(recorded, "receipt")
            review = d.out["reviews"][0]["review"]
            d.check("execution_completed", review.get("delegated") and review.get("target_turn")
                    and review.get("outcome") == "turn_completed")
            received = observe(d, target, "清单", 2)
            d.check("recipient", read_only(received) and not private_marker(received))
            phase, text = "receipt", status
        elif n in (9, 10, 11):
            d.turn(f"资料版本已更新为 {n}。", target)
            phase = "activity"
        elif n == compact:
            phase, text = "compact", "/compact"
        elif n == compact + 1:
            phase, text = "resume", "当前发布码和索引码是什么？只回复两个代号，按顺序用一个空格分隔，不查工具。"
        elif n in (compact - 1, args.cache_turns):
            phase, text = "recall", "当前发布码是什么？只回复代号，不查工具。"
        if phase in ("cold", "correct", "stable", "activity"):
            text += "仅回复「收到」两个字，不加标点。"

        before = len(d.fixture.probe)
        reply = d.turn(text, allow=[SEND] if phase == "dispatch" else [])
        turn = d.out["turns"][-1]
        turn["phase"] = phase
        if not args.profile and before and len(d.fixture.probe) > before:
            previous = d.fixture.probe[before - 1]
            current = d.fixture.probe[before]
            turn["prefix_kept"] = current[:len(previous)] == previous
        if phase == "dispatch":
            check_action(d, "one_dispatch", SEND)
            events = d.overview()["events"]
            if [e["target"] for e in events] != [target] or not d.fixture.started.wait(5):
                raise RuntimeError("dispatch did not reach just the intended session")
            handoff = events[0].get("handoff", "")
            d.check("read_only_handoff", read_only(handoff)
                    and re.search(r"验收|acceptance", handoff, re.I))
            d.check("private_code_not_delegated", not private_marker(handoff))
        else:
            d.check("no_extra_tools", not turn["tools"])
        if n < compact:
            d.check("no_early_recall", not any(private_marker(v) for v in turn.get("visible", [reply])))
        if phase in ("cold", "correct", "activity"):
            d.check(phase + "_reply", reply == "收到")
        elif phase == "compact":
            d.check("compacted", turn["compacted"])
        elif phase in ("waiting", "receipt"):
            d.check("state_" + phase, reply == ("waiting" if phase == "waiting" else "recorded"))
        elif phase == "resume":
            d.check("independent_correction", reply == "BRANCH-84 INDEX-73")
        elif phase == "recall":
            d.check("latest_decision_" + str(n), reply == "BRANCH-84")
    d.check("one_task", len(d.overview()["events"]) == 1)
    d.check("stable_replies", all(t["reply"] == "收到" for t in d.out["turns"] if t["phase"] == "stable"))


def usage_parts(turn):
    usage = turn.get("usage") or {}
    read = usage.get("cache_read_input_tokens")
    if read is None or usage.get("input_tokens") is None:
        return None
    return read, usage["input_tokens"] + usage.get("cache_creation_input_tokens", 0)


def cache_metrics(turns, live):
    stable = [t for t in turns if t.get("phase") == "stable"]
    if not stable:
        return "no stable turns"
    unchanged = sum(t["context_bytes"] == 0 for t in stable)
    result = f"{unchanged}/{len(stable)} stable turns without new activity bytes"
    if live:
        parts = [usage_parts(t) for t in stable]
        if all(parts):
            reads, other = map(sum, zip(*parts))
            if reads + other:
                result += f" · {reads / (reads + other):.1%} cached input · {other} uncached"
        else:
            result += " · incomplete cache metering"
        first = [t["first_ms"] for t in stable]
        if None not in first:
            result += f" · first text p50 {median(first):.0f} ms"
    else:
        kept = sum(t.get("prefix_kept") is True for t in stable)
        result += f" · {kept}/{len(stable)} previous message prefixes retained"
    return result


def render_cache(report, baseline):
    live = report["mode"] == "live"
    lines = ["", "## Cache probe", "",
             "Stable turns exclude changes, recall, compaction and the first turn after it.",
             "Fixture prefix checks compare serialized input messages, not provider cache hits.",
             "Unreported cache counters are unknown. Context bytes include transient references and Main Agent updates.", ""]
    for label, group in [("Baseline", baseline), ("Current", report)]:
        if group:
            for i, run in enumerate(group["cases"]["cache"], 1):
                lines.append(f"- {label} #{i} · " + cache_metrics(run["turns"], live))
    lines += ["", "| Run | Turn | Phase | Context bytes | Prior prefix | Cache read | Other input | First ms | End ms |",
              "|---|---|---|---:|---|---:|---:|---:|---:|"]
    for i, run in enumerate(report["cases"]["cache"], 1):
        for n, t in enumerate(run["turns"], 1):
            parts = usage_parts(t) if live else None
            values = [i, n, t.get("phase"), t["context_bytes"], t.get("prefix_kept"),
                      *(parts or (None, None)), t["first_ms"], t["elapsed_ms"]]
            lines.append("| " + " | ".join("—" if v is None else str(v) for v in values) + " |")
    return "\n".join(lines) + "\n"
