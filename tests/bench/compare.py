"""Offline comparison of complete single-candidate judge reports."""
import argparse
from collections import defaultdict
import json
from pathlib import Path

STATES = ("pass", "fail", "review", "unavailable")


def group(report, metric):
    rows = report["results"]
    if (report["source"] != "report" or not rows or len(rows) != report["expected_count"]
            or not report.get("suite") or report.get("repeat", 0) < 1):
        raise ValueError("Expected complete single-candidate grades with suite and repeat metadata")
    groups = defaultdict(list)
    for label, row in rows.items():
        case, _, index = label.rpartition("-")
        if metric == "rules":
            if type(row["hard_pass"]) is not bool:
                raise ValueError("Missing rule result")
            value = "pass" if row["hard_pass"] else "fail"
        else:
            value = row[metric]
        if (not case or str(int(index)) != index or not 1 <= int(index) <= report["repeat"]
                or value not in STATES):
            raise ValueError("Invalid attempt")
        groups[case].append(value)
    if any(len(values) != report["repeat"] for values in groups.values()):
        raise ValueError("Missing repetitions")
    return groups


def compare(reports, metric="decision"):
    if len(reports) < 2:
        raise ValueError("Supply at least two reports")
    groups = [group(report, metric) for report in reports]
    for report in reports[1:]:
        keys = ("suite", "rubric", "model", "effort", "repeat", "cache_turns")
        if (any(report[key] != reports[0][key] for key in keys)
                or report["results"].keys() != reports[0]["results"].keys()):
            raise ValueError("Different workload, judge or rubric")
    columns = [f"Run {n + 1}" for n in range(len(groups))]
    lines = [f"Counts per case · {metric} (pass / fail / review / unavailable)", "",
             "| Case | " + " | ".join(columns) + " | Split |",
             "|---|" + "---:|" * len(columns) + "---|"]
    for case in sorted(groups[0]):
        samples = [g[case] for g in groups]
        consistent = {values[0] for values in samples if len(set(values)) == 1}
        split = "yes" if {"pass", "fail"} <= consistent else "—"
        counts = ["/".join(str(values.count(s)) for s in STATES) for values in samples]
        lines.append(f"| {case} | " + " | ".join(counts) + f" | {split} |")
    return "\n".join(lines)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reports", nargs="+", type=Path)
    parser.add_argument("--metric", choices=["decision", "semantic", "rules"], default="decision")
    args = parser.parse_args()
    try:
        print(compare([json.loads(path.read_text()) for path in args.reports], args.metric))
    except (OSError, KeyError, ValueError) as error:
        parser.error(str(error))
