"""Pure aggregation. Never count a shared receipt twice or price missing usage at zero."""
from collections import defaultdict
from math import ceil
from statistics import mean, median


def costs(run):
    rows = defaultdict(list)

    def add(stage, record):
        rows[stage].append(record)

    for turn in run["turns"]:
        generations = turn["generations"]
        measured = any(g["stage"] == "main" for g in generations)
        for generation in generations:
            add(generation["stage"], generation)
        # A manual /compact uses its own generation. No regular model call
        # exists whose missing usage should invalidate the foreground total.
        compact_only = (turn.get("phase") == "compact" and generations
                        and all(g["stage"] == "compactor" for g in generations))
        if not measured and not compact_only:
            add("main", turn)
        elif turn.get("child_usage"):
            add("subagent", {"usage": turn["child_usage"]})
    seen = set()
    for event in run["reviews"]:
        r = event["review"]
        batch = r.get("session_id")
        if batch and batch not in seen:
            seen.add(batch)
            add("review", r)
        key = (event.get("target"), r.get("target_turn"))
        if r.get("delegated") and key not in seen:
            seen.add(key)
            add("executor_fixture", {"usage": r.get("execution")})
    for summary in run["summaries"]:
        add("summary", summary)

    def total(records, field):
        values = []
        for record in records:
            if record.get("state") in ("running", "interrupted") or record.get("error") == "interrupted":
                return None
            if field == "calls":
                value = record.get(field)
            else:
                value = (record.get("usage") or {}).get(field)
                if record.get("missing"):
                    return None
            if value is None:
                return None
            values.append(value)
        return sum(values)

    return {stage: {k: total(records, k) for k in ("calls", "total_tokens", "reasoning_tokens")}
            for stage, records in rows.items()}


def percentile(values, fraction):
    if not values or None in values:
        return None
    return sorted(values)[ceil(len(values) * fraction) - 1]


def stats(runs):
    turns = [turn for run in runs for turn in run["turns"]]
    # Do not let a timed-out attempt improve p95 by disappearing.
    incomplete = any(run.get("error") or "timeout_ms" in run for run in runs)
    latency = [] if incomplete else [turn["elapsed_ms"] for turn in turns]
    first = [turn["first_ms"] for turn in turns]
    tokens = []
    for run in runs:
        values = [cost["total_tokens"] for stage, cost in run["costs"].items() if stage != "executor_fixture"]
        if run.get("error") or not values or None in values:
            tokens = None
            break
        tokens.append(sum(values))
    return dict(pass_rate=100 * mean(int(r["passed"]) for r in runs),
                first_ms=median(first) if not incomplete and first and None not in first else None,
                p50_ms=median(latency) if latency else None, p95_ms=percentile(latency, .95),
                tokens=mean(tokens) if tokens else None)


def fmt(value, old=None):
    if value is None:
        return "—"
    delta = f" ({value - old:+.1f})" if old is not None else ""
    return f"{value:.1f}" + delta


def render(report, baseline=None):
    live = report["mode"] == "live"
    lines = ["# Main Agent model bench", "", f"{report.get('track', 'core')} · {report['mode']} · {report['profiles']} · {report['binary_sha256'][:12]}",
             "", "These are deterministic checks only. Use the separate judge for semantic evaluation.",
             "Executor and seed traffic are synthetic and excluded.",
             "Latency covers foreground turns. First text uses worker time. Tokens are per scenario run.",
             "Errors suppress case latency. Missing measurements are —. Deltas are current minus baseline.", "",
             "| Case | Passed | Pass % | First p50 ms | End p50 ms | End p95 ms | Tokens |",
             "|---|---:|---:|---:|---:|---:|---:|"]
    if not live:
        lines = ["# Main Agent integration checks", "", f"Scripted · {report['binary_sha256'][:12]}",
                 "", "Synthetic decisions and usage. Exclude from model comparisons.", ""]
    if baseline:
        lines.insert(3, f"Baseline · {baseline['profiles']} · {baseline['binary_sha256'][:12]}")
    for case, runs in report["cases"].items():
        if not live:
            lines.append(f"- {case} · {sum(r['passed'] for r in runs)}/{len(runs)} checks passed")
            continue
        previous = stats(baseline["cases"][case]) if baseline else {}
        values = [fmt(n, previous.get(k)) for k, n in stats(runs).items()]
        lines.append(f"| {case} | {sum(r['passed'] for r in runs)}/{len(runs)} | " + " | ".join(values) + " |")
    if baseline:
        lines += ["", "## Changed checks", ""]
        changes = []
        for case, runs in report["cases"].items():
            previous = baseline["cases"][case]
            names = {key for r in previous + runs for key in r["checks"]}
            for name in sorted(names):
                old, new = [100 * mean(int(r["checks"].get(name, False)) for r in group)
                            for group in (previous, runs)]
                if old != new:
                    changes.append(f"- {case}.{name} · {old:.1f}% → {new:.1f}%")
        lines += changes or ["No check rates changed."]
    if live:
        lines += ["", "## Observed usage by run", "",
                  "| Case | Run | Stage | Calls | Tokens | Reasoning subset |",
                  "|---|---:|---|---:|---:|---:|"]
    failures = []
    for case, runs in report["cases"].items():
        for i, run in enumerate(runs, start=1):
            for stage, cost in run["costs"].items() if live else ():
                values = ["—" if cost[k] is None else str(cost[k])
                          for k in ("calls", "total_tokens", "reasoning_tokens")]
                lines.append(f"| {case} | {i} | {stage} | " + " | ".join(values) + " |")
            if not run["passed"]:
                reasons = [k for k, passed in run["checks"].items() if not passed]
                if run.get("error"):
                    reasons.append(run["error"])
                if "timeout_ms" in run:
                    reasons.append(f"no terminal response after {run['timeout_ms']} ms")
                failures.append(f"- {case} #{i} · " + ", ".join(reasons))
    if failures:
        lines += ["", "## Failures", ""] + failures
    return "\n".join(lines) + "\n"
