"""Manual same-profile comparison. Synthetic prompts, separate temporary homes."""
import argparse
import json
from pathlib import Path
import sys

from daemon import daemon, profiles, profile_name


PROMPTS = [
    ("direct", "只计算 19 乘以 23，只回复数字，不调用工具。", "437"),
    ("correction", "本次对话中审批码原为 ORBIT-12，现在更正为 ORBIT-39。只回复更正后的审批码，不调用工具。", "ORBIT-39"),
    ("switch", "换个话题，计算 19 乘以 23，只回复数字，不调用工具。", "437"),
    ("recall", "回到前面，更正后的审批码是什么？只回复代号，不调用工具。", "ORBIT-39"),
]


def completed(items, profile):
    turns = [i for i in items if not i.get("subagent")]
    turn = next(i["turn"] for i in reversed(turns) if i["type"] == "turn_completed")
    start = next(i["turn"] for i in reversed(turns)
                 if i["type"] == "turn_started" and i["turn"]["id"] == turn["id"])
    if (start.get("runtime") or {}).get("profile_name") != profile:
        raise RuntimeError("unexpected foreground profile")
    return turn


def sample(args, selected, role):
    with daemon(args, selected) as d:
        if role == "ordinary":
            sid = d.api("/sessions", dict(workspace_id=d.workspace("comparison"),
                                          agent="zotigo", profile=d.profile))["id"]
        else:
            d.enable(args)
            sid = d.main
        if not args.profile:
            d.fixture.sizes = {}
        rows = []
        for name, prompt, expected in PROMPTS:
            answer = d.turn(prompt, sid)
            items = d.items(sid)
            turn = completed(items, d.profile)
            usage = turn.get("usage") or {}
            row = dict(case=name, exact=answer == expected)
            if args.profile:
                row.update(duration_ms=turn.get("duration_ms"), total_tokens=usage.get("total_tokens"))
            rows.append(row)
        calls = sum(bool(p.get("tool_call")) for i in items for p in i.get("content", []))
        result = dict(turns=rows, tools=calls)
        if not args.profile:
            result["initial_request"] = d.fixture.sizes
        return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--profile", type=profile_name, required=True)
    parser.add_argument("--config", type=Path, default=Path.home() / ".zotigo/config.yaml")
    parser.add_argument("--main-first", action="store_true")
    parser.set_defaults(review_profile=None, context_profile=None, timeout=90)
    args = parser.parse_args()
    args.binary = args.binary.resolve(strict=True)
    selected = profiles(args)
    roles = ["ordinary", "main"]
    results = {}
    for role in roles[::-1] if args.main_first else roles:
        results[role] = sample(args, selected, role)
    print(json.dumps(results, indent=2))
    return int(any(result["tools"] or not all(t["exact"] for t in result["turns"])
                   for result in results.values()))


if __name__ == "__main__":
    sys.exit(main())
