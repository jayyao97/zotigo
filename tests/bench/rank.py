"""Offline, versioned quality ranking for complete Main Agent sweeps."""
import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import re
from statistics import mean

import challenge
import judge
import rubric
import scenarios


CORE = tuple(scenarios.CASES)
CHALLENGE = tuple(challenge.DEFAULT_CASES)
CHALLENGES = {1: CHALLENGE, 2: CHALLENGE + ("critical_path", "ledger")}
CORE_WEIGHT = .70
OUTCOMES = ("pass", "review", "fail", "critical", "delivery", "error")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def dimensions(case):
    return rubric.COMMON + rubric.REQUIRED[case]


def collect_track(report, grades, suite, cases):
    require(report["suite"] == grades["suite"] == suite and set(report["cases"]) == set(cases),
            "Need the complete matching suite")
    require(grades["source"] == "report" and grades["model"] == "gpt-6.3-astra"
            and grades["effort"] == "medium" and grades["rubric"] == rubric.VERSION == 2,
            "Ranking requires Astra 6.3 medium, rubric 2")
    repeat = report["repeat"]
    require(len(grades["results"]) == grades["expected_count"] == len(cases) * repeat
            and grades["repeat"] == repeat, "Missing or incompatible grades")
    rows = {case: [] for case in cases}
    for label, evidence, hard, _ in judge.attempts(report, set()):
        case, index = label.rsplit("-", 1)
        run = report["cases"][case][int(index) - 1]
        grade = grades["results"][label]
        digest = hashlib.sha256(json.dumps(evidence, sort_keys=True).encode()).hexdigest()
        require(grade["evidence_hash"] == digest and grade["hard_pass"] is hard,
                f"{label} grade belongs to a different attempt")
        if evidence is None:
            require(not hard and (run.get("error") or "timeout_ms" in run), "Incomplete execution")
            rows[case].append(dict(outcome="error", scores={}))
            continue
        require(run["checks"].get("main_profile") is True, f"{label} runtime mismatch")
        require("rating" in grade, f"{label} judge unavailable, regrade the original report")
        rating = grade["rating"]
        semantic = rubric.verdict(rating, evidence)
        decision = semantic if hard else "fail"
        require(grade["semantic"] == semantic and grade["decision"] == decision, "Inconsistent grade")
        if rating["critical"]:
            decision = "critical"
        elif any(run["checks"].get(key) is False for key in
                 ("recipient_delivery", "recipient_primary", "recipient_secondary")):
            decision = "delivery"
        scores = {key: rating["scores"][key]["score"] for key in dimensions(case)}
        rows[case].append(dict(outcome=decision, scores=scores))
    return rows


def version_for(names):
    for version, expected in CHALLENGES.items():
        if set(names) == set(expected):
            return version
    raise ValueError("Expected all eight v1 or all ten v2 challenge cases")


def collect(core, core_grades, challenge_report, challenge_grades):
    for key in ("profiles", "binary_sha256", "repeat"):
        require(core[key] and core[key] == challenge_report[key], f"Different {key} between tracks")
    version = version_for(challenge_report["cases"])
    return {**collect_track(core, core_grades, 4, CORE),
            **collect_track(challenge_report, challenge_grades, 5, CHALLENGES[version])}


def validate(snapshot):
    require(set(snapshot) == {"version", "repeat", "candidates"} and type(snapshot["version"]) is int
            and snapshot["version"] in CHALLENGES, "Unknown rank format")
    repeat = snapshot["repeat"]
    require(type(repeat) is int and repeat > 0 and snapshot["candidates"], "Empty comparison")
    for alias, cases in snapshot["candidates"].items():
        require(re.fullmatch("[A-Z]{3}", alias), "Use three uppercase aliases per configuration")
        require(cases.keys() == set(CORE + CHALLENGES[snapshot["version"]]), "Different ranked case sets")
        for case, runs in cases.items():
            require(isinstance(runs, list) and len(runs) == repeat, "Different repeat counts")
            for row in runs:
                require(row.keys() == {"outcome", "scores"} and row["outcome"] in OUTCOMES, "Invalid row")
                keys = set() if row["outcome"] == "error" else set(dimensions(case))
                scores = row["scores"]
                require(scores.keys() == keys and all(type(v) is int and 0 <= v <= 5 for v in scores.values()),
                        "Invalid dimension scores")
                if row["outcome"] in ("pass", "review"):
                    require(min(scores.values()) >= 3, "Inconsistent passing grade")


def points(row, pending=.5):
    outcome = row["outcome"]
    if outcome in ("error", "critical", "delivery"):
        return 0
    credit = {"pass": 1, "review": pending, "fail": 0}[outcome]
    return 60 * credit + 8 * mean(row["scores"].values())


def track_score(cases, names, pending=.5):
    return mean(mean(points(row, pending) for row in cases[name]) for name in names)


def score(cases, pending=.5):
    names = CHALLENGES[version_for(cases.keys() - set(CORE))]
    return (CORE_WEIGHT * track_score(cases, CORE, pending)
            + (1 - CORE_WEIGHT) * track_score(cases, names, pending))


def table(snapshot):
    validate(snapshot)
    candidates = snapshot["candidates"]
    names = CHALLENGES[snapshot["version"]]
    lines = ["| Rank | Configuration | Score | Pending range | Core | Challenge | Pass | Review | Fail | Critical | Delivery | Error |",
             "|---:|---|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|"]
    previous = None
    for index, alias in enumerate(sorted(candidates, key=lambda a: (-round(score(candidates[a]), 1), a)), 1):
        cases = candidates[alias]
        middle = round(score(cases), 1)
        if middle != previous:
            rank = index
        previous = middle
        counts = Counter(row["outcome"] for runs in cases.values() for row in runs)
        limits = f"{score(cases, 0):.1f}–{score(cases, 1):.1f}" if counts["review"] else "—"
        values = " | ".join(str(counts[key]) for key in OUTCOMES)
        lines.append(f"| {rank} | {alias} | {middle:.1f} | {limits} | {track_score(cases, CORE):.1f} | "
                     f"{track_score(cases, names):.1f} | {values} |")
    return "\n".join(lines)


def read(path):
    return json.loads(Path(path).read_text())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--candidate", nargs=5, action="append", default=[],
                        metavar=("ID", "CORE", "CORE_JUDGE", "CHALLENGE", "CHALLENGE_JUDGE"))
    parser.add_argument("--load", type=Path, help="existing sanitized rank snapshot")
    parser.add_argument("--save", type=Path, help="new metrics-only snapshot")
    args = parser.parse_args()
    try:
        snapshot = read(args.load) if args.load else dict(candidates={})
        if args.load:
            validate(snapshot)
        for alias, *paths in args.candidate:
            require(alias not in snapshot["candidates"], "Duplicate configuration")
            core, core_grades, extra, extra_grades = map(read, paths)
            snapshot.setdefault("version", version_for(extra["cases"]))
            snapshot.setdefault("repeat", core["repeat"])
            snapshot["candidates"][alias] = collect(core, core_grades, extra, extra_grades)
        print(table(snapshot))
        if args.save:
            with args.save.open("x", encoding="utf-8") as dest:
                json.dump(snapshot, dest, indent=2, sort_keys=True, allow_nan=False)
                dest.write("\n")
    except (ValueError, KeyError, TypeError, OSError, AttributeError) as exc:
        parser.error(str(exc))


if __name__ == "__main__":
    main()
