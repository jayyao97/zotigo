"""Rebuild the Ranked v2 metrics table from the three exports per configuration."""
import json
from pathlib import Path
from statistics import median

HERE = Path(__file__).parent


def table():
    snapshot = json.loads((HERE / "ranked/v2.json").read_text())
    yield "| Roles | Core rules | Challenge rules | Extra rules | End p50 ms | Business tokens |"
    yield "|---|---:|---:|---:|---:|---:|"
    for alias, ranked in sorted(snapshot["candidates"].items()):
        links = []
        seen = set()
        runs = []
        for suite, label in ((4, "model-routing"), (5, "challenge"), (5, "extra")):
            path = Path(f"v{suite}/live/{alias}-{label}.json")
            report = json.loads((HERE / path).read_text())
            cases = report["cases"]
            if (report["mode"] != "live" or report["suite"] != suite or seen.intersection(cases)
                    or report["repeat"] != snapshot["repeat"]):
                raise ValueError(f"Incompatible metrics in {path}")
            seen.update(cases)
            batch = [run for attempts in cases.values() for run in attempts]
            passed = sum(run["passed"] for run in batch)
            links.append(f"[{passed}/{len(batch)}]({path})")
            runs.extend(batch)
        if seen != ranked.keys():
            raise ValueError(f"Metrics do not cover the ranked cases for {alias}")
        times = [turn["elapsed_ms"] for run in runs for turn in run["turns"]]
        tokens = [cost["total_tokens"] for run in runs for stage, cost in run["costs"].items()
                  if stage != "executor_fixture"]
        complete = all(not run.get("error") and "timeout_ms" not in run for run in runs)
        latency = f"{median(times):,}" if complete and times else "—"
        usage = f"{sum(tokens):,}" if complete and tokens and None not in tokens else "—"
        yield f"| {alias} | {' | '.join(links)} | {latency} | {usage} |"


if __name__ == "__main__":
    print("\n".join(table()))
