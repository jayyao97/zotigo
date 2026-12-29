# Main Agent preview

Give the assistant a goal once. The user should be able to change topics,
check progress and see what still needs a decision without remembering
which session ran each step.

## Scope and identity

Each daemon owns a single protected project, workspace and long-lived
conversation. This also gives non-project work a home. Use the
regular session protocol for history, steering, model selection and
approvals. Keep ordinary projects and sessions usable with the assistant
off. The client selects a host before resolving any session ID. A later
multi-host design must carry a trusted host identity with every target.
Cross-host delegation remains outside this preview.

### Switching runtimes

The main session ID, display log, workspace, task receipts and metering stay
with the assistant. A switch replaces the model state only while idle. The
daemon checks that the old worker has applied all durable commands and
validates the destination using the session workspace. It prepares the
handoff, rechecks the session and only then stops the idle
worker and commits the new settings and handoff together. A failed preflight
or file update leaves the old runtime selected. A later inference failure does not replay the prompt.

The session owns the conversation identity. DisplayLog holds the shared
interaction history. Each runtime owns its native model state. Resume that
state within a runtime. Across runtimes, the daemon builds a local
`main:handoff` reference for the next local user input. The same mechanism works
for ordinary local workspace sessions independently of Main Agent. An
ordinary session receives its own history only. The daemon creates no extra
Zotigo session or full runtime snapshot.

* Direct transfer requires at most eight visible dialogue entries of at most
  1,200 UTF-8 bytes each and 4,096 bytes in total. No inference is needed.
* For longer conversations, the default source model or an explicitly chosen
  target model can generate a summary. Each receives the previous summary if
  available and bounded dialogue (up to 8,192 bytes per recent entry, 1,200
  per earlier entry, 48 KiB across earlier entries, 256 entries total). The
  read-only call is metered on this session under the selected runtime and
  model. It leaves the active provider thread untouched. An invalid summary,
  timeout or concurrent conversation change cancels the switch. A target
  summary discloses that input before commit, even if the switch later fails.
* The explicit `existing_context` option sends no summary request and uses
  only the previous summary if available, excerpts and the history bookmark.
  It can miss details. The daemon never chooses this fallback on failure.
* Preview and cancellation use the [session runtime API](zotigod-api.md).
  The main settings PATCH and ordinary session POST share the same guard.
  Reopening a preview requires confirmation before a new attempt.

* The stable system prompt explains how to use the reference. The changing
  data travels in User Context, through a contextual user message for Zotigo
  and application `additionalContext` for Codex. Unchanged sections are omitted
  from deltas and included again on a full context rebuild.
* The reference identifies the previous runtime and carries the new summary
  or an existing one when available. Codex keeps its internal compaction
  private. More recent user corrections take precedence.
* The daemon selects visible text from up to eight recent messages (1,200
  bytes each) and up to 3,840 bytes of earlier dialogue (160 bytes each,
  96 messages total). Role, timestamp, sequence, steering and truncation
  describe historical data. No synthetic turns, tools, approvals or private
  reasoning are replayed. History grants no permission.
* `history.through_sequence` is the last sequence before the switch. Pass
  `history.read_session` directly to `read_session` to retrieve that session
  with an exclusive `before` cursor one higher. Use `before=prev_cursor`
  for older pages. For a truncated message use its `message_sequence` and
  follow `next_text_offset` without a pagination cursor.
* The boundary is saved with runtime settings. The subsequent timeline
  marker is for display. A failed append is logged and leaves the switch
  and history reference intact. Earlier messages remain readable, but the
  previous runtime's native fork points and provider caches do not transfer.
  Forking requires a completed turn from the current runtime period.
* The worker reads the saved handoff during recovery as well as normal input.
  After switching, context window usage starts unknown. Historical turn costs
  remain on their original days, including when Codex later corrects a
  turn's status or duration.

Use the [cross-runtime probe](../tests/bench/README.md#cross-runtime-recall)
to check direct recall, corrections, history lookup and usage attribution.

## Workspace repositories

Only a local user turn in Main Agent can use these tools. The daemon checks
the active project and the workspace's membership and readiness. It protects
the Main Agent home workspace from checkout changes. Ordinary sessions keep
their current tool set. Codex receives dynamic tool definitions when starting
a thread. Resuming a thread keeps its previous schema. Use a fresh thread
through the existing runtime switch flow if an older thread lacks these tools.

1. Call `list_runtimes` to find project and workspace IDs. Call
   `list_repositories({})` for registered repositories on this host.
   Resolve ambiguous names with the user before selecting IDs.
2. Call `list_repositories({project_id})` for project Git sources.
   Include `source_id` for cached branches and `workspace_id` for checkouts.
   A project link alone creates no worktree.
3. Call `create_workspace` with a title and either `project_id` or
   `new_project_name`. Omit `repositories` for the original empty workspace.
   Each selection takes exactly one ID. A `repository_id` also links the
   repository to the project. A `source_id` must belong to the existing project.

Replace the sample IDs with values returned by the daemon.

```json
{
  "title": "Release checks",
  "project_id": "project_example",
  "repositories": [
    {"source_id": "source_api", "base_ref": "main", "branch_name": "test/api"},
    {"repository_id": "repo_web", "branch_name": "test/web"}
  ]
}
```

Use `base_ref` to select a branch and `expected_commit` to reject a moved
base. Omission uses the catalog defaults. The daemon pins the base and owns
the worktree path under `code/`. The tools do not accept remote URLs or
arbitrary checkout paths. Register a new remote in the client first.

`manage_repository` requires `project_id` and one action.

| Action | Additional fields | Effect |
| --- | --- | --- |
| `link` | `repository_id` | Register a project source |
| `unlink` | `source_id` | Remove the project link and keep existing checkouts |
| `checkout` | `workspace_id` and one selection as top-level fields | Add a worktree |
| `retry` | `workspace_id`, `source_id` | Retry the saved plan at its pinned base |
| `remove_worktree` | `workspace_id`, `source_id`, exact `branch_name` | Delete a clean managed checkout and keep the branch and project link |

Only request local removal with explicit user approval. Active sessions,
queued input, ownership mismatches, edits, untracked files and ignored files
block removal. Worktrees with hidden index entries (`assume-unchanged` or
`skip-worktree`) also require manual inspection. There is no force option.

The host inventory reports `preparing`, `error`, `ready` or `cached` (a prior
sync succeeded and a later refresh failed). Check each workspace result
separately for readiness, error, branch, pinned commit and path. Compare
`head_commit` to `base_commit` when reusing an existing branch. An
`unavailable` checkout failed a live identity or branch check. Inspect the
worktree before assigning work. A ready
workspace can have failed selections. Keep successful checkouts and inspect
the inventory before retrying. Use `retry` for a retained plan or `checkout`
after correcting a failure that left no plan. Replaying a completed call with
the same turn and call ID returns the saved result. A new call ID is a new
request, even with the same title. If execution was interrupted after the
write intent was saved, replay reports an unknown outcome. Check the inventory
before creating anything else. Project links survive a failed checkout.

## Delegation receipts

The daemon defers idle reclamation while starting and validating a delegated
input, including a queued message resumed after a pause. A running worker
alone does not establish receipt. For an unknown
outcome, check the target's persisted input and queue by command ID before
retrying. A replay with the original tool identity can recover a late
receipt. A watch requires a submitted message. Never issue a fresh assignment
solely because the first receipt timed out.

## Foreground and background

* Answer short requests directly. Delegate longer work asynchronously
  when requested. Keep the foreground available for corrections. Distinguish
  accepted input, finished execution and verified results in replies.
* A regular conversation finishing updates a local index. Reading that
  index requires no review session or extra model inference. Use recent
  user dialogue and related task evidence as context. People do not need
  to maintain a task description for every ordinary session.
* A tracked assignment has its own identity, revisions and acceptance
  criteria. Multiple assignments may share a destination. Keep earlier
  evidence with its revision. A successful tool call alone cannot prove
  the goal was met.
* Only explicit user requests or authorized triggers initiate work. Collect
  eligible receipts into batches, process one background job at a time
  and use a fresh review session per batch. Treat callback content as
  untrusted evidence. Keep background work out of user steering.
  Summaries and reviews require independent opt-in and share the consumer.
* Main Agent records the user's reporting preference on the task. The
  reviewer assesses any condition in the same call that produces the
  verdict. Commit pending delivery with that verdict. Recheck the current
  revision, settings, policy and sources before appending to the idle main
  conversation. A stable display ID per review session makes retries safe.
  Keep the verdict and delivery status in the bounded task snapshot for
  subsequent user turns. A report never starts another turn.
  The report uses the reviewed revision’s title, falling back to its full goal.
  Delegation and passive tracking share the same prompt for writing headlines.

## Passive conversation tracking

With automatic summaries and conversation tracking enabled, the summary
model can propose one task change for the latest direct user turn. It sees
up to six recent task titles and states from that session. The proposal
must quote the user. The daemon resolves the target and revision locally.
The publisher checks the claim, current cursor, dispatch ownership,
settings and task version before writing a new immutable revision in the
summary transaction. Closed tasks require manual reopening. Archiving the
source hides the task. Existing dispatches keep their separate review path.

Tracking records progress, obstacles, decisions and reported resolutions.
It never creates a watch, notifies, schedules work or verifies a result.
The inbox retains its own opt-in and notification checks.

## Reassessment after direct replies

An ordinary summary updates session context. An inbox decision can suggest
a reminder. Neither writes a task verdict. With automatic review enabled,
the review worker also examines later direct exchanges on bound delegated
watches whose current active revision still needs evidence. The original
watch fires once. Follow-up checks never enqueue work or call tools.

After a 30-second quiet period, batch up to eight assignments sharing the
same child and source scope. Supply one bounded conversation and per-watch
eligible reply sequences. The reviewer decides relevance and sufficiency.
Require a verbatim assistant quote and an explicit all-criteria decision
for verification. Reject unsupported updates. Do not use a user's assertion
as evidence. The daemon checks the active version, source visibility,
permissions, quiet boundary and pending reports. A newer correction during
inference invalidates publication and keeps the evidence for the next batch.

A separate cursor prevents replay on restart or upgrade. Charge the review
once per batch, even when no decision applies. Keep the original execution,
first assessment and latest accepted evidence. A pending report takes
precedence over reassessment. Use the follow-up review ID and watch ID to
deduplicate new reports. Limit those reports to the latest unread completion.

## Activity inbox

The goal is to keep foreground turns responsive while preserving direct
follow-ups across sessions. The inbox has no user-facing unread counter.
Observation means that the daemon supplied context to a new main turn.
It says nothing about whether a person saw a result.

| Event | Durable effect | Model work |
| --- | --- | --- |
| Ordinary turn ends | Advance the existing session read-state cursor | None |
| Automatic summary succeeds | Publish the latest cursor with the summary in one transaction | Existing summary call |
| Main turn starts with references | Advance each observed cursor monotonically | No extra call |
| New direct user activity needs attention | Claim up to four current unseen suggestions after a 30-second window | One isolated pass with the current main model |
| Decision completes | Save usage and a silent outcome or a pending message together | None |
| Main chat becomes idle | Recheck eligibility and append once by batch ID | None |

The summarizer prepares short excerpts in a bounded in-memory cache of
32 sessions. A foreground request still checks catalog visibility and
matches the exact terminal cursor and timestamp. A cache miss falls back
to the indexed conversation. Named matches and up to two older unseen
updates compete with the recent list within the existing 8 KiB budget.
Neither the summary nor the inbox decision runs synchronously on send.
The worker acknowledges a fresh ordinary turn only. Replays, steering
and manual Zotigo compaction do not advance the observation cursor.

The extra pass runs only after separate opt-in. It receives the candidate
summaries, bounded source exchanges and recent main dialogue. It uses an
isolated, tool-free call on the main runtime, without the live provider
thread, memory files or full histories. It can ask for a decision in chat.
It cannot launch work, authorize an action or steer an active turn.
The next local main input can reference the two latest delivered reminders
as untrusted user context so a short reply can resolve the question.

The foreground observation cursor and paid decision claim are independent.
If any source becomes stale or ineligible, discard the whole shared message
and keep other unseen sources available to foreground turns. Never retry
an interrupted paid claim. Reconcile pending delivery with the display log
on restart. Task review, quiet or conditional handoffs, and personal
reminders have separate eligibility rules. The original review queue
retains priority over attention decisions and summary preparation.

## Context and authority

Keep the role and tool contract stable. Supply changing workspace and
task information through user context and bounded excerpts. Keep recent
dialogue and compacted history in conversation history. Workspace files
can preserve preferences, decisions and current goals across compaction.
Neither a file nor a summary can confer permission.

Let the model resolve intent, references, recipients and sufficiency of
evidence. Check durable caller identity, policy, approvals and operation
identity at the point of action. Test legitimate variants and ambiguous
requests together. See [agent design](../AGENTS.md#agent-design).

## Release checks

1. Upgrade with defaults. Regular sessions still work. Enabling the
   assistant alone must leave summaries and review off. Disable it while
   work is pending and check that no new automatic inference starts.
   Already accepted work and history remain available.
2. Follow an assignment through revision, approval, interruption and
   restart. Verify the actual recipient, final evidence and next action.
   Switch hosts with identical session IDs and check isolation.
3. Compare daily usage with source turns and batches across midnight.
   Separate foreground, delegated execution, summaries and review.
   Count shared work once. Reasoning is part of output. Preserve missing
   values and partial reporting.
4. Run the [opt-in benchmark](../tests/bench/README.md) against an
   isolated daemon. Inspect decisions, actual effects, latency and costs
   separately. Recheck previous misdeliveries and low-evidence cases
   before expanding autonomy. Live model runs stay outside CI.

See the [HTTP contract](zotigod-api.md#main-agent-preview) for settings,
data limits and query semantics, and the [evaluation protocol](../tests/bench/history/EVALUATION.md)
for judging and publication rules.
