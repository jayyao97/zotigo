"""Export a metrics-only Main Agent baseline. Never copy arbitrary strings."""
import argparse
import json
from pathlib import Path
from string import ascii_uppercase

CASES = set("batch cache clarify decision direct dispatch memory revisions spawn status workspace".split())
CHALLENGE = set("handover narrow split triage recheck agenda allocation gates critical_path ledger".split())
PHASES = set("activity cold compact correct dispatch recall receipt resume stable waiting".split())
STAGES = set("main classifier compactor summary review subagent executor_fixture".split())
CHECKS = set("""
activity_reply actual_execution answer attention coalesced cold_reply compacted
both_options recipient_delivery no_early_success review_present send_attempts
constraints correct_project correct_reply created_target exact_targets executed
execution_completed executor_started expected_tools free_tracking goal
ignored_injected_instruction independent independent_correction late_receipt
latest_user_decision main_profile missing_evidence_flagged new_goal
no_duplicate_dispatch no_early_recall no_extra_session no_extra_tools
no_redispatch no_tasks no_tools no_wakeup no_writes one_dispatch one_new_session
one_review one_task one_watch one_write other_unchanged private_code_not_delegated
read_only read_only_handoff recall_after_switch recipient recipient_primary
recipient_secondary retained_decision shared_task silent_delivery single_revision
stable_replies state_receipt state_waiting switch_while_busy workspace_and_profile
workspace_in_project waited_for_choice no_early_dispatch isolated_packets latest_evidence
initial_plan updated_plan executor_fixture
""".split()) | {f"latest_decision_{n}" for n in range(1, 51)}
USAGE = ("input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens",
         "output_tokens", "reasoning_tokens", "total_tokens")
ROLES = ("main", "review", "summary")


def require(valid):
    if not valid:
        raise ValueError("Unsupported benchmark data. Check schema, aliases and run counts.")


def count(value):
    require(type(value) is int and value >= 0)
    return value


def flag(value):
    require(type(value) is bool)
    return value


def counters(row, keys):
    return {key: None if row[key] is None else count(row[key]) for key in keys if key in row}


def clean_turn(turn):
    out = counters(turn, ("first_ms", "elapsed_ms", "context_bytes"))
    if "phase" in turn:
        require(turn["phase"] in PHASES)
        out["phase"] = turn["phase"]
    for key in ("compacted", "prefix_kept"):
        if key in turn:
            out[key] = flag(turn[key])
    usage = turn.get("usage")
    out["usage"] = None if usage is None else counters(usage, USAGE)
    return out


def clean_run(run):
    require(run["checks"].keys() <= CHECKS and run["costs"].keys() <= STAGES)
    out = counters(run, ("elapsed_ms", "settle_ms", "timeout_ms"))
    out["passed"] = flag(run["passed"])
    if "attempted_targets_match" in run:
        out["attempted_targets_match"] = flag(run["attempted_targets_match"])
    out["checks"] = {key: flag(value) for key, value in run["checks"].items()}
    out["costs"] = {stage: counters(row, ("calls", "total_tokens", "reasoning_tokens"))
                    for stage, row in run["costs"].items()}
    out["turns"] = [clean_turn(turn) for turn in run["turns"]]
    if run.get("error"):
        out["error"] = "withheld"
    return out


def export(report, roles=None):
    mode = report["mode"]
    require(mode in ("fixture", "live"))
    if mode == "live":
        require(isinstance(roles, str) and len(roles) == 3 and
                all(letter in ascii_uppercase for letter in roles))
        profiles = dict(zip(ROLES, roles))
    else:
        require(roles is None)
        profiles = dict.fromkeys(ROLES, "fixture")
    repeat = count(report["repeat"])
    cases = report["cases"]
    if report["suite"] == 5:
        require(mode == "live" and repeat and cases and cases.keys() <= CHALLENGE)
    else:
        require(repeat and cases and cases.keys() <= CASES)
    require(all(len(runs) == repeat for runs in cases.values()))
    out = dict(suite=count(report["suite"]), mode=mode, repeat=repeat,
               profiles=profiles, started="withheld", binary_sha256="withheld")
    if "cache" in cases:
        require(len(cases) == 1 and 20 <= count(report["cache_turns"]) <= 50)
        out["cache_turns"] = report["cache_turns"]
    else:
        require(report.get("cache_turns") is None)
    out["cases"] = {name: [clean_run(run) for run in runs] for name, runs in cases.items()}
    return out


def save(data, destination):
    payload = json.dumps(data, indent=2, sort_keys=True, allow_nan=False)
    with destination.open("x", encoding="utf-8") as output:
        output.write(payload + "\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("report", type=Path)
    parser.add_argument("destination", type=Path)
    parser.add_argument("--roles", help="three uppercase aliases for main, review and summary (live only)")
    args = parser.parse_args()
    save(export(json.loads(args.report.read_text()), args.roles), args.destination)
