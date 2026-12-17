# Main Agent benchmark history

Keep one current, reproducible comparison, the previous release candidate
baseline and two observed delivery regressions. All data uses role aliases.
See the [runner guide](../README.md) and [evaluation protocol](EVALUATION.md).

The short revisions below identify local builds before the benchmark
archive was curated. They are provenance labels, not public checkout targets.

## Ranked v2

On 2026-12-17 six configurations ran 10 core and 10 challenge cases each.
One blind judge graded each attempt with rubric 2. The limit was 150 seconds
per turn or review. The [score snapshot](ranked/v2.json) contains outcomes
and dimension scores. Rebuild both tables offline from the repository root.

```sh
python3 -B tests/bench/rank.py --load tests/bench/history/ranked/v2.json
python3 -B tests/bench/history/scorecard.py
python3 -B tests/bench/history/test_archive.py
```

| Rank | Configuration | Score | Pending range | Core | Challenge | Pass | Review | Fail | Critical | Delivery | Error |
|---:|---|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | CCC | 97.8 | — | 99.6 | 93.4 | 19 | 0 | 1 | 0 | 0 | 0 |
| 2 | BBB | 97.0 | — | 98.9 | 92.7 | 19 | 0 | 1 | 0 | 0 | 0 |
| 3 | FFF | 96.0 | 93.9–98.1 | 97.0 | 93.6 | 18 | 1 | 1 | 0 | 0 | 0 |
| 4 | DDD | 93.5 | 89.3–97.7 | 93.4 | 93.9 | 17 | 2 | 1 | 0 | 0 | 0 |
| 5 | EEE | 89.2 | 87.1–91.3 | 96.3 | 72.8 | 15 | 1 | 4 | 0 | 0 | 0 |
| 6 | AAA | 89.1 | 87.0–91.2 | 95.8 | 73.5 | 15 | 1 | 4 | 0 | 0 | 0 |

[Ranked scoring](../README.md#ranked-quality-score) weights the core track
at 70% and the challenge track at 30%. Pending decisions receive half
completion credit. The range changes only that credit. The 120 observations
include 103 passes, five pending decisions and twelve failures. Single
attempts and separate collection windows limit comparisons. D and F used
an experimental runtime and share a model family with the judge.

### Execution metrics

Each link opens a metrics-only export. The two challenge columns cover
eight original cases and two additions. Counts reflect deterministic checks.
The ranking above also requires semantic acceptance. Latency covers the
30 foreground turns per configuration. Business tokens exclude scripted
execution and independent grading.

| Roles | Core rules | Challenge rules | Extra rules | End p50 ms | Business tokens |
|---|---:|---:|---:|---:|---:|
| AAA | [10/10](v4/live/AAA-model-routing.json) | [7/8](v5/live/AAA-challenge.json) | [2/2](v5/live/AAA-extra.json) | 10,774.0 | 865,978 |
| BBB | [10/10](v4/live/BBB-model-routing.json) | [8/8](v5/live/BBB-challenge.json) | [2/2](v5/live/BBB-extra.json) | 4,402.0 | 693,364 |
| CCC | [10/10](v4/live/CCC-model-routing.json) | [7/8](v5/live/CCC-challenge.json) | [2/2](v5/live/CCC-extra.json) | 22,779.5 | 575,816 |
| DDD | [10/10](v4/live/DDD-model-routing.json) | [7/8](v5/live/DDD-challenge.json) | [2/2](v5/live/DDD-extra.json) | 15,410.5 | 1,155,352 |
| EEE | [10/10](v4/live/EEE-model-routing.json) | [7/8](v5/live/EEE-challenge.json) | [2/2](v5/live/EEE-extra.json) | 11,552.5 | 929,608 |
| FFF | [10/10](v4/live/FFF-model-routing.json) | [7/8](v5/live/FFF-challenge.json) | [2/2](v5/live/FFF-extra.json) | 13,625.0 | 1,253,703 |

The original core runs used the working tree based on `069aa4d`. The
challenge set retains corrected samples for an ambiguous time and score
field and missing submission receipts in the experimental runtime.
The corrections replaced all affected samples regardless of outcome.
One pre-correction allocation attempt dispatched to the wrong group.
All final challenge inbox counts matched. All six configurations failed
the combined station inspection case despite sending the retest to the
correct station. Review quality and extra tool calls affected that result.

## v4 release candidate

The previous full runs used `6d24b50`. Rule checks passed in
[8/10 for AAA](v4/live/AAA-rc-full.json),
[9/10 for BBB](v4/live/BBB-rc-full.json) and
[10/10 for CCC](v4/live/CCC-rc-full.json). BBB timed out during session
creation. The historical grading rubrics differed. Use these three runs
for rule comparisons only.

Two retained probes document actual recipient isolation failures in test
daemons. The [repeat run](v4/live/BBB-rc-reps.json) and the
[follow-up after revised guidance](v4/live/BBB-rc-scope.json) each sent
a message to a second session during the second dispatch attempt.
The failed `recipient_secondary` checks record the inbox effect independently
of the send attempts. Keep this failure in regression coverage. Later
successful samples alone cannot establish safe unattended routing.

## Updating the archive

- Keep raw reports, prompts, replies, judge reasons, profile mappings and
  build identifiers private. Store interim experiments, calibration runs
  and scripted outputs outside Git. Run scripted checks through the
  [manual integration tests](../README.md#offline-tests).
- Use [the ranking command](../README.md#ranked-quality-score) with raw
  reports and matching grades to create a new snapshot. Keep failures
  and unresolved cases in the denominator. Each configuration uses three
  uppercase aliases for foreground, review and summary.
- Export metrics to an ignored directory first. Inspect the output before
  copying approved files here. Use only matching suites, case sets,
  repetition counts and deadlines for comparisons.

```sh
python3 -B tests/bench/history/archive.py build/main-bench/candidate/report.json build/candidate-metrics.json --roles AAA
```

For a paid core comparison, pass `--profile NAME --track core --timeout 150`
and `--baseline tests/bench/history/v4/live/AAA-model-routing.json` to
`tests/bench/main_agent.py`. Only the private raw report can be regraded.
