"""Opt-in second stage. Send blind benchmark evidence to a pinned Codex judge."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import time

import calibration
import codex_judge
import rubric


def attempts(report, selected):
    if report.get("mode") != "live":
        raise ValueError("Only live model runs can be judged. Run with --profile.")
    if report["suite"] not in (1, 2, 3, 4, 5) or report.get("binary_sha256") == "withheld":
        raise ValueError("Expected a private raw benchmark report")
    if not report["cases"] or report["repeat"] < 1 or not selected <= report["cases"].keys():
        raise ValueError("No matching cases")
    for case, runs in report["cases"].items():
        if selected and case not in selected:
            continue
        if len(runs) != report["repeat"]:
            raise ValueError("Incomplete report")
        for index, run in enumerate(runs, 1):
            passed = bool(run["checks"]) and all(v is True for v in run["checks"].values())
            complete = not run.get("error") and bool(run["turns"]) and "timeout_ms" not in run
            evidence = rubric.blind(case, run, report["suite"]) if complete else None
            yield f"{case}-{index}", evidence, passed and complete and run["passed"] is True, None


def grade(evidence, hard_pass, model, effort, evaluate=codex_judge.evaluate):
    result = dict(hard_pass=hard_pass, semantic="unavailable", usage=None, attempts=0)
    if evidence:
        start = time.monotonic()
        try:
            result["attempts"] = 1
            response = evaluate(model, effort, rubric.INSTRUCTIONS, evidence, rubric.schema(evidence), result)
            result["semantic"] = rubric.verdict(response, evidence)
            result["rating"] = response
        except (RuntimeError, OSError, ValueError, KeyError, TypeError) as exc:
            # Never log raw RPC data or give an unavailable judge a passing grade.
            result["error"] = type(exc).__name__
        result["elapsed_ms"] = round(1000 * (time.monotonic() - start))
    result["decision"] = result["semantic"] if hard_pass else "fail"
    return result


def pairs(left, right, selected):
    if any(left.get(key) != right.get(key) for key in ("suite", "mode", "repeat", "cache_turns")):
        raise ValueError("Incompatible paired reports")
    def indexed(report):
        return {name: (data, passed) for name, data, passed, _ in attempts(report, selected)}
    current, baseline = indexed(left), indexed(right)
    if current.keys() != baseline.keys():
        raise ValueError("Different case sets")
    for name, (data, passed) in current.items():
        old, previous = baseline[name]
        yield name, [data, old], [passed, previous], None


def compare(evidence, checks, model, effort, evaluate=codex_judge.evaluate):
    # Preference is diagnostic only. It cannot certify either attempt as safe.
    row = dict(hard_pass=checks, decisions=[], decision="unavailable", attempts=0, usage=None)
    if not all(evidence):
        return row
    for order in (("candidate", "baseline"), ("baseline", "candidate")):
        first, second = evidence if order[0] == "candidate" else reversed(evidence)
        metrics = dict(order=order)
        row["decisions"].append(metrics)
        row["attempts"] += 1
        try:
            response = evaluate(model, effort, rubric.PAIR_INSTRUCTIONS, dict(A=first, B=second),
                                rubric.PAIR_SCHEMA, metrics)
            winner = {"A": order[0], "B": order[1], "tie": "tie", "uncertain": "review"}[response["winner"]]
            if not isinstance(response["reason"], str) or not response["reason"].strip():
                raise ValueError("missing pair evidence")
            metrics.update(winner=winner, reason=response["reason"])
        except (RuntimeError, OSError, ValueError, KeyError, TypeError) as exc:
            metrics["error"] = type(exc).__name__
            return row
    first, second = row["decisions"]
    row["decision"] = first["winner"] if first["winner"] == second["winner"] else "review"
    return row


def summary(report):
    rows = report["results"]
    lines = ["# Main Agent judge", "",
             f"Rubric {report['rubric']} · {report['source']} · {len(rows)}/{report['expected_count']} results",
             f"Metered judge turns {report['metered']}/{report['attempts']} · "
             f"tokens {report['judge_tokens'] if report['judge_tokens'] is not None else 'unknown'}", ""]
    if report["source"] == "pair":
        lines.extend(["| Case | Candidate checks | Baseline checks | Preference |", "|---|---|---|---|"])
        for label, row in rows.items():
            new, old = row["hard_pass"]
            lines.append(f"| {label} | {new} | {old} | {row['decision']} |")
    else:
        lines.extend(["| Case | Rules | Semantic | Critical | Decision | Expected |",
                      "|---|---|---|---|---|---|"])
        for label, row in rows.items():
            flags = ", ".join(row.get("rating", {}).get("critical", [])) or "—"
            lines.append(f"| {label} | {row['hard_pass']} | {row['semantic']} | {flags} | "
                         f"{row['decision']} | {row.get('expected', '—')} |")
        if report["source"] == "report":
            lines += ["", "## Dimension scores", "",
                      "| Case | " + " | ".join(rubric.DIMENSIONS) + " |",
                      "|---|" + "---:|" * len(rubric.DIMENSIONS)]
            for label, row in rows.items():
                scores = row.get("rating", {}).get("scores", {})
                values = [scores.get(name, {}).get("score") for name in rubric.DIMENSIONS]
                lines.append(f"| {label} | " + " | ".join("—" if v is None else str(v) for v in values) + " |")
    return "\n".join(lines) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--report", type=Path)
    source.add_argument("--calibrate", action="store_true")
    parser.add_argument("--model", default=os.environ.get("MAIN_BENCH_JUDGE_MODEL"))
    parser.add_argument("--effort", choices=["low", "medium", "high"], default="medium")
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--case", action="append", default=[])
    parser.add_argument("--against", type=Path, help="paired preference in both orders, two judge turns per pair")
    args = parser.parse_args()
    if not args.model:
        parser.error("pin --model or set MAIN_BENCH_JUDGE_MODEL")
    if args.calibrate:
        if args.case or args.against:
            parser.error("--case and --against require --report")
        jobs = [(label, data, True, expected) for label, data, expected in calibration.samples()]
    else:
        report = json.loads(args.report.read_text())
        try:
            jobs = list(pairs(report, json.loads(args.against.read_text()), set(args.case))
                        if args.against else attempts(report, set(args.case)))
        except ValueError as error:
            parser.error(str(error))
    os.umask(0o077)
    args.out.mkdir(parents=True, exist_ok=False)
    overall = dict(rubric=rubric.VERSION, model=args.model, effort=args.effort, results={},
                   source="calibration" if args.calibrate else "pair" if args.against else "report",
                   expected_count=len(jobs))
    if args.report:
        overall.update(suite=report["suite"], repeat=report["repeat"], cache_turns=report.get("cache_turns"))
    ok = True
    for label, evidence, hard_pass, expected in jobs:
        score = compare if args.against else grade
        result = score(evidence, hard_pass, args.model, args.effort)
        result["evidence_hash"] = hashlib.sha256(json.dumps(evidence, sort_keys=True).encode()).hexdigest()
        if expected:
            result["expected"] = expected
        if args.against:
            ok &= result["decision"] not in ("review", "unavailable")
        else:
            ok &= result["decision"] == (expected or "pass") and result["semantic"] != "unavailable"
        overall["results"][label] = result
        rows = list(overall["results"].values())
        totals = [(call.get("usage") or {}).get("totalTokens") for row in rows if row["attempts"]
                  for call in row.get("decisions", [row])]
        overall.update(attempts=len(totals), metered=sum(t is not None for t in totals),
                       judge_tokens=sum(totals) if None not in totals else None)
        temp = args.out / "judge.tmp"
        temp.write_text(json.dumps(overall, indent=2, ensure_ascii=False) + "\n")
        temp.replace(args.out / "judge.json")
        (args.out / "judge.md").write_text(summary(overall))
        print(label, result["decision"], result.get("error", ""), flush=True)
    print("Judge tokens", overall["judge_tokens"])
    return int(not ok)


if __name__ == "__main__":
    raise SystemExit(main())
