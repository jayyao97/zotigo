# Main Agent preview

Give the assistant a goal once. The user should be able to change topics,
check progress and see what still needs a decision without remembering
which session ran each step.

## Scope and identity

Each daemon owns a single protected project, workspace and long-lived
native conversation. This also gives non-project work a home. Use the
regular session protocol for history, steering, model selection and
approvals. Keep ordinary projects and sessions usable with the assistant
off. The client selects a host before resolving any session ID. A later
multi-host design must carry a trusted host identity with every target.
Cross-host delegation and live runtime migration are outside this preview.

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
