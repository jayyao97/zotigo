"""Opt-in Main Agent behavioral benchmark. See tests/bench/README.md."""
import argparse
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

sys.dont_write_bytecode = True

from daemon import daemon, profiles, profile_name
import challenge
from report import costs, render
from scenarios import CASES
from cache_probe import cache_probe, render_cache


ROOT = Path(__file__).resolve().parents[2]
CORE_SUITE = 4
CHALLENGE_SUITE = 5


def parse():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--track", choices=["core", "challenge"], help="select all cases in one track")
    p.add_argument("--case", choices=[*CASES, *challenge.CASES], action="append", help="repeatable within a track")
    p.add_argument("--full", action="store_true", help="alias for --track core")
    p.add_argument("--cache-turns", type=int, help="run only the persistent 20–50 turn cache probe")
    p.add_argument("--repeat", type=int, default=1)
    p.add_argument("--include-extra", action="store_true", help="include both additional Ranked v2 challenge cases")
    p.add_argument("--timeout", type=int, default=90, help="seconds per foreground turn or review")
    p.add_argument("--binary", type=Path, help="existing zotigod, otherwise build current source")
    p.add_argument("--profile", type=profile_name, required=True, help="live native profile, potentially billed")
    p.add_argument("--review-profile")
    p.add_argument("--context-profile")
    p.add_argument("--config", type=Path, default=ROOT / "zotigo.e2e.yaml", help="test profiles for live mode")
    p.add_argument("--baseline", type=Path, help="previous JSON with the same mode and scenarios")
    p.add_argument("--out", type=Path, help="fresh directory for report.json and report.md")
    args = p.parse_args()
    if args.include_extra and (args.track != "challenge" or args.case):
        p.error("--include-extra requires --track challenge without individual cases")
    if args.cache_turns is not None and (args.full or args.case or args.track or not 20 <= args.cache_turns <= 50):
        p.error("--cache-turns needs 20–50 turns and runs separately")
    if args.full and (args.case or args.track):
        p.error("use --full alone for the core track")
    if args.repeat < 1 or args.timeout < 1:
        p.error("repeat and timeout must be positive")
    if args.binary:
        args.binary = args.binary.resolve(strict=True)
    # Preserve the nine-case default and historical core baselines.
    default = not (args.track or args.case or args.full)
    args.track = args.track or ("challenge" if args.case and args.case[0] in challenge.CASES else "core")
    pool = challenge.CASES if args.track == "challenge" else CASES
    args.suite = CHALLENGE_SUITE if args.track == "challenge" else CORE_SUITE
    defaults = challenge.DEFAULT_CASES if args.track == "challenge" else CASES
    args.cases = list(dict.fromkeys(args.case or (pool if args.include_extra else defaults)))
    if not set(args.cases) <= pool.keys():
        p.error("score core and challenge separately")
    if default:
        args.cases.remove("memory")
    if args.cache_turns:
        args.cases, args.track = ["cache"], "cache"
    return args


def run_case(case, args, selected):
    start = time.monotonic()
    run = {"checks": {}, "turns": [], "reviews": [], "summaries": []}
    try:
        with daemon(args, selected) as d:
            run = d.out
            if case == "cache":
                cache_probe(d, args)
            elif case in challenge.CASES:
                challenge.CASES[case](d, args)
            else:
                CASES[case](d, args)
    except Exception as error:
        # Do not record provider/configuration payloads or authentication headers.
        run["error"] = type(error).__name__
        if isinstance(error, (TimeoutError, RuntimeError, KeyError)):
            run["error"] += " " + str(error)[:160]
    run["elapsed_ms"] = round(1000 * (time.monotonic() - start))
    run["passed"] = not run.get("error") and bool(run["checks"]) and all(run["checks"].values())
    run["costs"] = costs(run)
    return run


def main():
    args = parse()
    mode = "live"
    baseline = json.loads(args.baseline.read_text()) if args.baseline else None
    if args.baseline and (not baseline or baseline.get("suite") != args.suite or baseline.get("mode") != mode
                          or baseline.get("cache_turns") != args.cache_turns or baseline.get("repeat") != args.repeat
                          or set(baseline["cases"]) != set(args.cases)
                          or any(not runs or len(runs) != baseline.get("repeat")
                                 for runs in baseline["cases"].values())):
        sys.exit("Baseline must match suite, mode, cases, repetitions and probe length.")
    try:
        selected = profiles(args)
    except Exception as error:
        sys.exit(f"Cannot load test profiles ({type(error).__name__}). Check --config, profile names and PyYAML.")
    stamp = dt.datetime.now(dt.timezone.utc).strftime("%Y%m%dT%H%M%S.%fZ")
    out = args.out or ROOT / "build" / "main-bench" / stamp
    os.umask(0o077)
    out.mkdir(parents=True, exist_ok=False)
    with tempfile.TemporaryDirectory(prefix="main-bench-build-") as build:
        if not args.binary:
            args.binary = Path(build) / "zotigod"
            subprocess.run(["go", "build", "-o", args.binary, "./cmd/zotigod"], cwd=ROOT, check=True)
        roles = dict(main=args.profile, review=args.review_profile or args.profile,
                     summary=args.context_profile or args.profile)
        models = {role: f"{name}/{selected[name]['model']}"
                  for role, name in roles.items()}
        report = dict(suite=args.suite, track=args.track, mode=mode, started=stamp, repeat=args.repeat,
                      profiles=models, binary_sha256=hashlib.sha256(args.binary.read_bytes()).hexdigest(),
                      cases={case: [] for case in args.cases})
        if args.cache_turns:
            report["cache_turns"] = args.cache_turns
        if baseline:
            report["baseline"] = {k: baseline[k] for k in ("started", "binary_sha256", "profiles")}
        print(f"{mode} · {models} · {out}", flush=True)
        for i in range(args.repeat):
            for case in args.cases:
                result = run_case(case, args, selected)
                report["cases"][case].append(result)
                print(f"{case} #{i+1} {'PASS' if result['passed'] else 'FAIL'} {result['elapsed_ms']} ms",
                      result.get("error", ""), flush=True)
                (out / "report.json").write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n")
        summary = render(report, baseline)
        if args.cache_turns:
            summary += render_cache(report, baseline)
        (out / "report.md").write_text(summary)
        print(summary)
        return int(any(not r["passed"] for runs in report["cases"].values() for r in runs))


if __name__ == "__main__":
    sys.exit(main())
