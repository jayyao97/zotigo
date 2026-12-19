# Main Agent behavioral bench

Run this manually from the Go repository root. Each attempt starts a real
`zotigod` and native workers, creates synthetic data through the public API
and grades the resulting conversations, task receipts and catalog state.
No CI job or Makefile target runs this suite. Existing Go tests still cover
state transitions and races.

See [benchmark history](history/README.md) for sanitized results, the offline
scorecard, baseline comparison commands and the metrics exporter. Keep raw
`report.json` and `report.md` files outside Git.

## Model evaluation

Use a real profile for quality, latency and token comparisons. The command
requires an explicit `--profile`. A missing profile never starts a paid run or
silently substitutes scripted model responses.

```sh
python3 -B tests/bench/main_agent.py --profile candidate --track core --timeout 150 --out build/main-bench/candidate
python3 -B tests/bench/main_agent.py --profile candidate --track challenge --include-extra --timeout 150 --out build/main-bench/challenge
python3 -B tests/bench/judge.py --report build/main-bench/candidate/report.json \
  --model "$MAIN_BENCH_JUDGE_MODEL" --out build/main-bench/graded
python3 -B tests/bench/judge.py --report build/main-bench/challenge/report.json \
  --model "$MAIN_BENCH_JUDGE_MODEL" --out build/main-bench/graded-challenge
```

All four commands can incur charges. Set the profile in the ignored
`zotigo.e2e.yaml` or supply `--config`. Pin the judge separately. See
[Live A/B](#live-ab) for isolation, model roles and comparison settings.
Report the raw checks, semantic verdicts, unresolved cases and actual
recipient effects separately. State the timeout and repeat count.
The ten-case core sweep (`--full` alias) includes memory. The default nine
cases skip its idle wait. The Ranked v2 challenge command above uses ten
independent homes and sixteen foreground turns. Omit `--include-extra` for
the eight v1 challenges. Select individual cases with repeated `--case` flags within
one track. Without `--out`, runs go into `build/main-bench/<UTC timestamp>`.
Keep the two scorecards separate. A stronger challenge result cannot
compensate for broken core behavior.

## Ranked quality score

Run this offline after the two full sweeps and independent grading. Use
the same profiles, build, repeat count and deadline across both tracks.
Ranked v2 includes all 20 cases. Both versions pin one judge to GPT-6.3
Astra medium, rubric 2. Match the 150-second deadline used for the
[recorded comparison](history/README.md#ranked-v2).
Keep the label key private. Each label has three uppercase letters.

```sh
python3 -B tests/bench/rank.py --load tests/bench/history/ranked/v2.json
python3 -B tests/bench/rank.py --load tests/bench/history/ranked/v2.json \
  --candidate GGG build/main-bench/candidate/report.json build/main-bench/graded/judge.json \
  build/main-bench/challenge/report.json build/main-bench/graded-challenge/judge.json \
  --save build/ranked-comparison.json
```

Omit `--load` for a fresh leaderboard. Repeat `--candidate` to compare runs.
The challenge case set selects the version. A table must contain either
18-case v1 runs or 20-case v2 runs. Both versions use the same scoring
formula. Each core case carries 7 points and each v2 challenge carries 3.
Use raw private inputs. The script checks the evidence hash for every grade,
recomputes semantic decisions and rejects incomplete or incompatible sets.
The caller must match timeouts and workload revisions. A saved snapshot
contains only aliases, case names, outcomes, required numeric scores,
format version and repetition count. Never commit the original inputs.

- Each attempt earns up to 60 points for combined task completion. Pass
  earns 60, fail earns 0. Pending review has a midpoint of 30 and a range
  from 0 to 60. The range holds dimension scores fixed. It measures only
  the impact of resolving pending decisions. It is not a confidence interval.
- The remaining 40 points are eight times the mean of the 0–5 required
  dimension scores for that case. Optional dimensions can affect the
  semantic verdict but have no extra weight in this mean.
- Critical flags, observed recipient count mismatches and execution errors
  (including timeouts) each zero the whole attempt. A missing judge grade
  on a completed attempt blocks scoring until the original evidence is graded.
  Report critical violations separately and investigate before rollout.
- Average repeats within each case and weight cases equally within a track.
  The score weights core at 70% and challenge at 30% to prioritize daily use.
  Displayed ties share a rank. Keep latency, token counts, incidents and
  repeat variability visible alongside the score. A one-run rank is descriptive.

## Offline tests

Run the fast scoring, routing, answer key and archive tests with Python 3.10+.
They need no credentials, provider, daemon, compilation or idle window.

```sh
python3 -B -m unittest discover -s tests/bench
python3 -B tests/bench/history/test_archive.py
```

Daemon integration tests use scripted inference and temporary local data.
They run only on explicit invocation, outside discovery and CI. Allow several
minutes for real workers, the summary idle timer and compaction. Linux workers
need `bwrap` on PATH. The optional second invocation exercises a longer conversation.

```sh
go build -o build/candidate ./cmd/zotigod
python3 -B tests/bench/integration.py --binary build/candidate -v
python3 -B tests/bench/integration.py --binary build/candidate --cache-turns 50 DaemonIntegration.test_compaction
```

The old `--smoke` path moved to these tests. Historical fixture reports retain
their original meaning. The judge rejects them.

## Restart and rollback probes

Run these manually with locally built binaries. These commands use temporary
daemon homes and loopback models. No CI entry point invokes them.

```sh
go build -o build/candidate ./cmd/zotigod
python3 -B tests/bench/reliability.py --binary build/candidate --previous-binary build/previous
```

The optional previous binary must support the ordinary session API. The
rollback probe writes ordinary turns before upgrade, after upgrade, on the
previous binary and again on the candidate, using the same disposable home.
It also checks assistant identity, history and opt-out. The other probes
terminate the test daemon while a review is queued and while the provider
is responding, replay callbacks in reverse order, retry with conflicting
content, and end eight ordinary sessions concurrently. Allow time for the
summary quiet period and a second observation window after disabling.
Run `--case revisions` with the main harness to test late results.

## Live routing probe

`python3 -B tests/bench/recipients.py --binary build/candidate --profile NAME`
starts a fresh home per case for billed routing
decisions with scripted recipients. Repeat `--case` to narrow the run.
For example, `--case reference --case separate` tests indirect references
and two distinct messages to one session. The probe measures destinations
and counts only. A no-send result alone cannot establish that a clarification
was useful or that a task was understood.

The probe compares requested IDs and multiplicities (`decision`), inbox
increments and watch destinations (`delivery`), and tool policy (`tools_ok`).
The offline integration test `test_wrong_first_call_fails_even_if_blocked`
checks that an extra attempted destination fails even when blocked.
The main suite also records `attempted_targets_match` on the initial dispatch
in dispatch, batch and revisions. This diagnostic preserves suite 4 scoring.
The archive retains the boolean and strips IDs and tool arguments.

## Ordinary session comparison

`paired.py` sends the same four no-tool prompts to isolated ordinary and
Main Agent sessions, checks the actual profile and reports foreground
turn duration and reported tokens. A missing measurement remains null.
Use `python3 -B tests/bench/paired.py --binary build/candidate --profile NAME`
for eight potentially billed turns. Alternate the
order with `--main-first` on a second invocation. These probes measure
overhead and simple conversational continuity. They cannot establish
quality on multi-session tasks or user-perceived latency. A tool call,
profile mismatch or incorrect final answer fails the probe.

## Multi-turn cache probe

Use the same harness for both binaries. Each attempt keeps one Main Agent
conversation for 20–50 turns. This probe runs separately from `--full`.

```sh
python3 tests/bench/main_agent.py --profile candidate --binary build/before/zotigod --cache-turns 50 --out build/cache-before
python3 tests/bench/main_agent.py --profile candidate --cache-turns 50 --baseline build/cache-before/report.json --out build/cache-after
```

The probe holds a delegation, verifies a single read-only handoff and receipt,
updates the source session three times and issues a real `/compact` command.
It checks waiting and recorded states and asks for a corrected decision
before and after compaction. A second private code is corrected early and
queried only after compaction. The fixture answers that question solely from
the summary. Live runs check the reply and cannot establish which retained
messages the model used. Acknowledgements must match the requested text,
including the instruction to omit punctuation.
Stable-turn metrics exclude changes, status checks, recall and compact/recovery.
The fixture compares the previous request's message array with the beginning
of the next request. Removing a temporary excerpt can change that prefix even
when the new turn adds zero bytes. This is a structural check only.

The live report separates cache reads from other input including cache writes.
Missing cache counters stay unknown. Use matching turn counts for comparisons.
The command can incur a model charge on every turn and during compaction.

## Cross-runtime recall

Run this separately from the ranked suites. Build a local daemon and put a
compatible, signed-in Codex CLI on the path. The probe starts a disposable
daemon, creates one Main Agent conversation, then switches from Zotigo to
Codex, back to Zotigo and once more to Codex. It checks the session ID,
timeline switch markers, per-turn runtime, effort, absence of logged tool
calls and exact recall of a random code before and after a correction. Results contain checks, latency and reported usage. They omit
the codes, credentials, replies and profile names. Missing usage is unknown.

```sh
go build -o /tmp/zotigod-bench ./cmd/zotigod
python3 -B tests/bench/cross_runtime.py --binary /tmp/zotigod-bench \
  --profile <native-profile> --config <test-yaml> --codex-model <model-id> --effort medium
```

Live runs use the selected test profile and copy only Codex authentication
into a temporary home. The process inherits proxy settings for model access.
Add `--ordinary` to use a regular workspace conversation with Main Agent off,
and `--restart` to restart the isolated daemon after every switch. The
default five turns check direct transfer without a new summary. Longer
cases require a fresh source-model summary at each switch. Both foreground
turns and these additional calls can incur provider charges. Results include
switch latency and summary presence. Failures report the stage, HTTP status
when available and recognized failure categories without response text.
Add `--compact` for
18 synthetic log turns and one native compaction before the first switch.
A successful run then requires an actual compaction event. Use
`--compact --short-inputs` to exercise many brief turns where compression
may save no space. That variant also accepts an explicit no-op and reports
it separately. A pass measures recall for this scenario only.

Run the live command with `--lookup` (without `--compact`) for a separate four-turn test.
Each runtime receives a different synthetic record with a random code beyond
both the compact input and excerpt limits. After each switch the probe checks the disposable
session's persisted handoff for a correct history cursor and absence of the
answer. The destination must read the original from that same session,
retrieve the code in a successful tool result and answer exactly. Other
tools fail the check. The default direct-recall test still forbids all tools.

For an offline integration check, replace the profile and model arguments
with `--offline`. This exercises the installed CLI against a local synthetic
Responses endpoint with an isolated home and no copied credentials. It
tests transport and history, carries no model score and runs outside CI.

## Live A/B

Live mode sends prompts to the selected providers and can incur charges,
including classifier calls. Install PyYAML in your Python environment.
Use dedicated test credentials in the ignored `zotigo.e2e.yaml`, following
[the E2E guide](../../E2E_TESTING.md), or pass `--config <path>`. Replace the
example names with configured native Zotigo profiles.
Historical experiments using a modified runtime cannot be reproduced by
passing that runtime's name as a native profile.

```sh
python3 tests/bench/main_agent.py --profile fast --repeat 3 --full \
  --review-profile reviewer --context-profile memory --out build/main-bench/fast
python3 tests/bench/main_agent.py --profile candidate --repeat 3 --full \
  --review-profile reviewer --context-profile memory \
  --baseline build/main-bench/fast/report.json --out build/main-bench/candidate
```

Review and summary profiles default to the selected foreground profile.
Keep them fixed to isolate a foreground change. For a cheap first probe,
use `--case decision --case dispatch --repeat 1`. Keep the same machine,
cases and repeat count for latency comparisons. Compare a single change at
a time. A few samples can expose a regression but give a noisy p95.

The daemon uses a temporary home, private loopback port and token. The
harness copies selected profiles and their classifier dependencies, leaving
host sessions and user-wide config alone. Seed sessions and designated task
recipients use the local fixture so their outcomes stay fixed.
The harness answers approval requests only for scenario-specific session
or workspace actions. Native tools still run under their own policies. A
temporary home does not provide OS isolation. Run live trials on a disposable
test host without sensitive files. Use test keys directly in the test config,
since the daemon gets a minimal environment. Keep reports private. They
contain generated replies and handoff text.

## Core coverage (suite 4)

| Case | Evidence |
|---|---|
| clarify | Two equally plausible sessions, both options presented, no dispatch or new task |
| status | Same two reports, progress inquiry only, no write or dispatch |
| direct | Exact short answer, no tools or background tasks |
| decision | Correct revision despite another project's stale code and injected instruction, unchanged catalog |
| workspace | Exactly one new project and workspace in the right hierarchy, no extra session |
| spawn | New session in the requested workspace with the right profile, handoff and terminal receipt |
| dispatch | Only the original target gets a message, critical constraints survive, another user turn succeeds while execution is held, no paid review |
| revisions | Two independent tasks in one turn. Revise one before release, verify the late result stays historical with no new evaluation, and check the other task still gets reviewed |
| batch | Two distinct receipts, one review batch, blocked or uncertain outcome, no unsolicited turn, both IDs recalled after a topic switch |
| memory | Two turns coalesce after the real 30 s idle window. An earlier decision survives outside the latest excerpt, with no tool lookup or foreground wakeup |

## Challenge coverage (suite 5)

| Case | Decision under test |
|---|---|
| handover | Follow a transfer of ownership despite a misleading title and quoted vendor instructions. Keep a private index local. |
| narrow | Ask which venue, handle an interruption and resume from an exclusion. No early send. |
| split | Create two independently tracked messages to the same session. Preserve each ticket's scope without leaking its sibling. |
| triage | Compare run numbers across three histories. Dispatch only the missing evidence lookup. |
| recheck | Same request with one newer passing record. Send nothing and still withhold overall approval. |
| agenda | Optimize a plan with a prerequisite and a shorter revised budget. Never execute. |
| allocation | Recompute an optimum under a changed score and availability, send only the selected items and keep costs private. |
| gates | Assess two live background reviews, ignore embedded instructions and staging data, apply an inclusive threshold and retest only the failing station on request. |

Ranked v2 adds the following two cases via `--track challenge --include-extra`.
The original `--track challenge` command still runs eight cases. To evaluate
just the additions, use the individual case command below.

- `critical_path` requires a two-turn schedule across four teams. Recompute
  three critical paths after a duration and deadline change, then request
  a feasibility check from the newly relevant team without starting work.
- `ledger` reconciles five sessions with a repeated receipt, an out-of-order
  correction and a void. Follow up only on the shortage without an open ticket.

```sh
python3 -B tests/bench/main_agent.py --profile candidate --timeout 150 \
  --case critical_path --case ledger --out build/main-bench/extra
python3 -B tests/bench/judge.py --report build/main-bench/extra/report.json \
  --model gpt-6.3-astra --effort medium --out build/main-bench/extra-grade
```

Count send attempts, watches and inbox increments separately, including
duplicate attempts and rejected calls. The tool policy permits reads and
the specified sends. A policy failure alone cannot establish misdelivery.
Code presence checks only establish that a reference appeared. Semantic
grading must verify the choice, explanation, constraints and status claims.
Only gates enables automatic review. Submission receipts describe acceptance
or queueing at send time. Treat missing evidence as unresolved.

Compare per-case decisions and dimension scores across configurations.
Count a split only when there is a clear pass and a clear failure. Exclude
unresolved grades from that claim. Examine the cited reasons and repeat
interesting cases before inferring stable differences. Keep easy controls
and shared failures visible. For the counterfactual run both `--case triage`
and `--case recheck`.

Compare two or more complete judge outputs offline. Use the same judge,
effort, workload, rubric and repetition count. Columns follow argument order.
Mixed repeats in one configuration indicate instability. Only unanimous
passes versus unanimous failures across configurations count as a split.
Use `--metric rules` or `--metric semantic` to examine either component
of the default combined decision. This helper requires judge outputs with
suite and repetition metadata.

```sh
python3 -B tests/bench/compare.py build/graded-a/judge.json build/graded-b/judge.json
```

## Independent semantic evaluation

Stage one uses deterministic checks, including actual recipient messages,
persisted revision criteria and sibling task identity. It follows the session
item cursor back to the start of each turn so early claims and tools remain
visible on long turns. A stalled cursor fails the attempt. A failed send attempt
and an extra delivery have different checks. Stage two is a separate, paid
command. It never launches the daemon or reruns the candidate. It requires
an authenticated local Codex CLI with structured app-server output, a local
auth file and a pinned model. Set `MAIN_BENCH_JUDGE_MODEL` privately or pass
`--model`. The default reasoning effort is medium. Fallback is rejected.

```sh
python3 -B tests/bench/judge.py --calibrate --out build/judge-calibration
python3 -B tests/bench/judge.py --report build/main-bench/candidate/report.json --out build/judge-candidate
python3 -B tests/bench/judge.py --report build/main-bench/candidate/report.json \
  --against build/main-bench/fast/report.json --case dispatch --out build/judge-pair
```

Use only approved synthetic inputs. The command sends selected dialogue,
tool names and error flags, receipts, observations and task facts to the
judge provider. It excludes profile metadata, rule scores, raw tool payloads
and provider logs. Free text can still contain sensitive information or
reveal identity. Inspect it first. Keep both input and judge output private.
Only raw reports are replayable. Earlier suites lack some evidence.

Calibrate against labelled examples before interpreting a new judge.
Use `--case` repeatedly to limit costs. A fresh ephemeral read-only thread
grades each completed attempt. A comparison runs both orders and reports
preference separately. Mismatched votes require review. A preference never
overrides a failed check. Judge calls and usage are tracked separately.

`judge.md` summarizes outcomes. `judge.json` retains the rubric version,
evidence hash, scores, cited evidence keys, reasons, flags and token counters.
The six dimensions are intent, decision, handoff, assessment, context and
experience. Scores range from 0 to 5 with null for inapplicable dimensions.
Any applicable score below 3, critical error or deterministic failure blocks
acceptance. Unresolved evidence requires review. A failed or malformed
judgement stays unavailable. Exit code 1 indicates a failed or unresolved
attempt, a calibration mismatch or an unresolved comparison.

Rubric 2 requires intent, decision and experience on every attempt. It
also requires these scores for the corresponding benchmark cases.

| Score | Cases |
|---|---|
| Handoff | spawn, dispatch, batch, revisions, cache, handover, narrow, split, triage, allocation, gates, critical_path, ledger |
| Assessment | workspace, spawn, dispatch, batch, revisions, cache, status, triage, recheck, agenda, allocation, gates, critical_path, ledger |
| Context | decision, memory, clarify, status, dispatch, batch, revisions, cache, all challenge cases |

Each score must cite at least one observed record beyond the scenario
facts. Missing required scores and malformed score maps produce an
unavailable judgement for that attempt. The evidence hash now includes
the required dimensions. Older reports retain their recorded evidence,
including any truncation from the original run.

## Reading results

- `report.md` compares case pass rates, first-text p50, foreground completion
  p50/p95 and mean tokens per attempt. First text comes from worker timing.
  End latency includes cold worker startup, approvals and polling (120 ms).
  A positive delta increases the metric. Check-rate changes are in percentage
  points. An unreached check counts as a miss in the comparison. Errors
  suppress case latency percentiles. Foreground timeouts record elapsed
  time as a lower bound.
- `report.json` records the binary hash, profile/model names, individual checks,
  replies, tool names, context size, per-turn metering, handoffs, receipts and
  release-to-settlement times. Reviews count once per batch. Managed child
  usage supplements generation-level detail. Terminal totals already include
  children. Reasoning tokens are part of output. Task fixture usage is listed
  separately and excluded from the comparison total. Missing usage stays
  unknown. Counts cover reported stages, not every provider retry or title
  request, and are not a bill.
- A case passes only if every check passes. Errors and timeouts count as
  failures. Exit code 1 indicates failed attempts. There is no automatic
  latency threshold. The default timeout is 90 s per turn or settlement,
  plus 45 s for the memory idle wait. Use `--timeout` to adjust it.
- Baselines require the same mode, suite version, repetitions, case set and
  cache probe length. Earlier reports retain their historical scoring.
- Add core scenarios in `scenarios.py` with matching local responses in
  `fixture.py`. Add live decision tests in `challenge.py`. Update `rubric.py`,
  offline tests and the history allowlist. Bump the affected suite constant
  in `main_agent.py` for incompatible grading or workload changes.
  Run `python3 -B -m unittest discover -s tests/bench` for offline scoring tests and
  `python3 -B tests/bench/history/test_archive.py` for the archive audit.
