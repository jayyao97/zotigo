**English** | [简体中文](zh-CN/configuration.md)

# Configuration

This page is the reference for `config.yaml`, model profiles, approval and
safety settings, skills, hooks and the request limits applied to native
providers. The [README](../README.md#configure-a-model) has the minimal setup.

## Files and precedence

| Source | Path | Notes |
| --- | --- | --- |
| Global config | `~/.zotigo/config.yaml` | Created as a template the first time `zotigo` runs. The template has no profiles; the CLI exits after creating it so you can add one. |
| Project config | `<cwd>/zotigo.yaml`, or `<cwd>/.zotigo/config.yaml` when the first file is absent | Merged over the global config for sessions started in that directory. |
| Environment | `ZOTIGO_<KEY>`, for example `ZOTIGO_DEFAULT_PROFILE` or `ZOTIGO_PROFILES.NAME.MODEL` | Applied last. |

Zotigo has no built-in model profiles. The available profiles are exactly the
ones in the global and project files. Desktop and Web can also edit the global
profiles in **Settings → Models**; that writes the same file on the daemon host.

Most settings are read when a session worker starts, so start a new session
after editing the file. Existing workers keep the configuration they started
with.

## Model favorites

Desktop, Web and Mobile share the favorites of the connected daemon. The daemon
stores the list in its state directory (`~/.zotigo/model-favorites.json` by
default). Adding or removing a favorite leaves `config.yaml` and active sessions
unchanged. New lists start empty. Add favorites manually in Settings.

## Main Agent preview

Describe the work conversationally. The assistant uses the conversation and
session history to choose recipients and can ask about ambiguous references.
You can give a name or an ID for clarity. Text in a message does not lock
the destination. Check the task board to see where work went. A correction
does not recall work that has already been accepted or queued.

Use **Settings → Main Agent** on the selected host. All three switches default to
off. Choose a global Zotigo profile or a Codex model and reasoning effort before
first open. The first launch creates a dedicated project, workspace and
conversation. Change models within the same runtime beside the message box.

On first enable, compatible clients preselect **Full access** and ask for
confirmation. This lets the assistant and newly delegated sessions run tools
without asking. Choose **Auto** to keep approval checks. Existing sessions keep
their settings across upgrades, restarts and runtime switches. Local Main Agent
can send to a session with equal or stricter approval and identical prompt
settings. The recipient runs with its own access.

To move between Zotigo and Codex, choose **Switch runtime** in Main Agent
settings. For an ordinary workspace conversation, open the model picker
beside the message box and choose a model from the other runtime. On desktop
or Web, find **Switch runtime** under **Custom**. This works with Main Agent
off. Finish active turns, approvals, queued inputs and terminal jobs first.
Channel sessions and ordinary sessions with pending callbacks, watches or
schedules cannot switch.

Up to eight visible messages (1,200 UTF-8 bytes each and 4,096 total)
transfer directly. For longer conversations, check both models and choose
how to transfer context. Opening the preview makes no model call.

For Main Agent, check which background features follow the switch and
where they send excerpts from other conversations. A global profile can
point to a different service from the workspace profile of the same name.
If those settings change before the switch finishes, review a fresh preview.

* **Current model** (default) generates a summary before the switch.
* **Target model** receives the existing summary, if available, and a larger
  selection of visible dialogue before the switch. Choose this only if you
  agree to send that history to the destination service even if the switch fails.
* **No new summary** carries only the available summary and limited excerpts.
  Details may be missing. Looking up the original text later uses context.

Either new summary uses extra tokens. A failed summary leaves the runtime
and history intact. Choose a different method or retry and confirm again.
There is no automatic fallback. You can request cancellation before the
switch is saved. A request already sent may still be billed, and a retry
may cost extra. If the connection drops, check the active model first.

The session ID, history, tasks and usage remain. The new runtime starts
with a fresh model context. Its next local input includes dialogue and any
summary as reference material. It can retrieve earlier text with
`read_session`. Earlier fork points and provider caches do not transfer.
Main Agent summaries and reviews can follow the main conversation or use
a separate model.

Ordinary sessions remain available. A local user can request an empty workspace
in an existing or new project, start work, continue a compatible session in
another workspace, or track an existing input.

Both runtimes receive Main Agent instructions. In the dedicated workspace
you can optionally supply `memory/USER.md` for preferences, `memory/MEMORY.md`
for an index of relevant notes and `working/CURRENT.md` for current goals,
decisions and open questions. Keep each UTF-8 file within 2,048 bytes. Longer
notes are truncated and marked. Symlinks are skipped. These notes are sent
to the main model, so keep secrets out of them.

Local turns append changed notes, task states and session cursors to the
model history. Removing a note marks it inactive on the next local turn.
Earlier copies can remain in history. Compaction rebuilds the latest state
alongside the summary and retained dialogue. These updates use no extra
model call. Ordinary sessions retain their coding prompt.

When you send a new local message, Main Agent can see recent excerpts from
other active workspaces on this daemon, including sessions you started
yourself. The daemon uses the latest completed, failed or interrupted turn.
Channel sessions, archived sessions and internal reviews are excluded.
This lookup starts no new turn and creates no task. Excerpts can contain
private text and count toward the main model's input. The worker includes
excerpts on first sight, changes or a matching query. It keeps these
automatic excerpts and review text transient. Explicit tool results and
assistant replies can still quote them in the conversation.

Recent activity distinguishes who started the latest turn from whether you
joined it. For example, you can steer a delegated turn or start a new one in
the same session. When available, a previous assignment appears separately.
Continuing the conversation does not reopen closed work or acknowledge
a result. Automatic task review can reassess unresolved assignments.

**Update session summaries automatically** is optional. After 30 seconds of
inactivity, the summary model receives the previous summary and a bounded
selection of new dialogue. It defaults to the main model. No historical
batch is started on opt-in. Stopping summaries preserves existing summaries.
Daily usage shows summary calls separately and estimates injected context
at four bytes per token once per turn. Repeated requests can include it again.
After a crash, unfinished summaries appear on their start day as interrupted
with unknown charges. The daemon does not retry them automatically.

**Highlight important updates in chat** is off by default. Open the main
conversation once and enable automatic session summaries first. This
setting applies to new direct conversations and follow-ups on this host.
Enabling it does not replay old summaries. Turning off summaries or Main
Agent turns reminders off too. Turning either back on leaves reminders off.

During the normal summary call, the summary model can flag a new blocker,
conflict or decision. After a 30-second collection window the daemon can
send up to four flagged updates together to the **current main model**.
This includes the session names, summary, short dialogue excerpts and
recent main chat, which can contain private data. Switching the main model
changes the recipient even if you picked a separate summary profile.
This extra call has no tools. It can stay silent or leave one message in
the main conversation when idle. See **Reminder decisions** under daily
usage for these calls.

Reminders are best effort. A newer message, archival, or foreground
observation of a source can invalidate a whole suggested reminder. Other
unseen updates remain available for foreground context. For an agreed
completion report, use task delegation and automatic review. These keep
their existing delivery rules. A session with pending, silent, conditional
or closed tracked work can be excluded from unsolicited reminders.

The dedicated project and workspace are protected from deletion, even while
Main Agent is off. Already queued or admitted delegations continue after
permission checks. Unreadable tasks fail individually. If a source session
is archived or deleted, the shared review is excluded from automatic context.
When generation details are available, managed subagent tokens appear
separately. Otherwise the parent turn total already includes them.

### Tracking a goal

Each dispatch or queue-mode watch starts a separate task by default. For a
joint review, ask the assistant to track several deliveries under one goal.
State what counts as evidence. For example, ask it to check two reports
together and alert you if either is missing integration logs.

Correct a goal by naming it in the main conversation. A revision keeps the
earlier instructions, receipts and usage in history. Old results cannot
satisfy the revised goal. Ask separately for a new dispatch if needed.
Cancelling or closing tracking does not stop accepted work. A review already
in flight can still incur charges. Legacy receipts remain individually visible.

The task board shows the latest goal, criteria and related sessions. Expand
**History and usage** for instruction excerpts, execution identifiers,
external callback data and linked usage. The daemon stores bounded user
text in the task history. Review sends the goal and criteria to the review
model along with the handoff. Avoid including secrets. A badge on the task
board entry signals outstanding decisions and reports awaiting delivery.
You can ask the assistant to close a task when you have verified its outcome.

When a background notification appears in **Next turn**, select **Send now**
to pass it to the current turn. If the assistant is waiting for an approval
or answer, respond first. The notification stays in the queue until delivered.

Successful dispatches register a seven-day watch when capacity allows.
Ordinary session completion never subscribes the assistant. By default,
queue-mode results update the board without a model call or a review session.
Enable automatic review separately for newly registered tasks. One consumer
handles batches in fresh archived sessions. The selected review model
(defaulting to the main conversation's global profile) receives
the handoff, event and up to four dialogue excerpts from the watched turn.
If an excerpt is truncated, the reviewer can use a restricted `read_session`
to read that message in 32 KiB pages until it has the evidence it needs.
Each page may incur additional model calls. The review deadline and model
context window still apply. This text may be private. Other turns, tool
payloads, reasoning and attachments are excluded. No other tools are available.
Results appear in the task panel and are available via trigger history.
Reviewing a response does not verify the underlying work.

**Continuing in a delegated session.** With automatic review enabled, a
direct exchange in the same session can update an unresolved assignment
after 30 seconds of inactivity. The review model receives the original goal,
handoff, current acceptance criteria, prior assessment and excerpts from up
to six new exchanges. This can include unrelated user messages and assistant
replies. Review can incur extra charges even with summaries and reminders
off. Turn off automatic review to stop this processing.

The reviewer has no tools for these checks. It can record partial progress
or verification supported by a quoted reply. It cannot retry the assignment
or reopen closed, cancelled or superseded work. Verification is separate
from manual closure. Reports respect silence and conditions. A pending
report settles before reassessment. Only evidence in the latest unread
turn can trigger a follow-up report. Earlier results remain on the board.
An interrupted follow-up check is not automatically retried.

Managed updates wait for an active task review and leave queued reviews
for the next daemon. On direct shutdown the reviewer gets up to four
seconds to finish. If the daemon exits mid-review, the review times out
or the model stream breaks, Main Agent can retry that batch once. It
rechecks access and the task version and uses the original results without
dispatching work again. Both attempts can incur charges. Turning review
off, cancelling, closing or revising the task prevents recovery of the old
review. If recovery cannot finish, check the task board for the reason.

With automatic review enabled, new tasks delegated to a new or existing
session report back by default. Ask for silence or give a condition such as
“only tell me if the checks fail”. Silent tasks still receive a review.
Conditional reports require an explicit match from the reviewer.
If you leave reporting at its default and acknowledge the same result while
steering a delegated turn, the reviewer can skip a duplicate verified update.
This requires visible user input in every part of the batch. Explicit report
requests and unresolved decisions still get a report under the usual review
and delivery rules.
Each matching batch posts one message
in the main conversation, even if you have left it. A busy conversation
receives the message when idle. Delivery survives daemon restarts and
uses no additional model call. Separate batches can report different
parts of the same task. If review is off or cannot finish, check the board.
Closing or revising a task cancels its pending reports.
Revisions keep the notification choice and condition unless explicitly changed.
If access or prompt settings change while a watched session is working, its
outcome can still appear on the board without review or a report. Turning on
automatic review later never resends historical work or reports.
Older Codex threads may lack the conditional alert field. In that case
Main Agent should explain the limitation and keep conditional results on
the board. Unconditional reports still work.

Switch off Main Agent in Settings to hide the shortcut and disable routing
as well as summaries and reviews. Saved settings apply immediately and survive restarts. Before
the first save, `ZOTIGO_MAIN_AGENT=1` enables only the assistant. Turning off
review cancels in-flight evaluation where possible. Requests already sent may
still incur charges. Re-enabling skips previously registered tasks. Existing
sessions, dispatched work and ordinary schedules remain.

## Model profiles

OpenAI Chat Completions and Responses ignore SSE comment heartbeats such as `: keepalive` before and between tokens. Malformed JSON data and provider errors still surface.

```yaml
default_profile: gpt-5.6-sol
profiles:
  gpt-5.6-sol:
    provider: openai
    model: gpt-5.6-sol
    api_key: sk-...
    thinking_level: medium
    max_output_tokens: 65536
    context_window: 1050000
    safety:
      classifier:
        profile: gpt-5.6-luna        # cheap model used to review risky tool calls
  gpt-5.6-luna:
    provider: openai
    model: gpt-5.6-luna
    api_key: sk-...
    thinking_level: low
    context_window: 1050000
  claude-opus-5:
    provider: anthropic
    model: claude-opus-5
    api_key: sk-ant-...
    thinking_level: high
    context_window: 1000000
  gemini-pro:
    provider: gemini
    model: gemini-3.0-pro-latest
    api_key: ...
  deepseek:
    provider: deepseek
    model: deepseek-v4-flash
    api_key: ...                     # base URL and Anthropic-compatible driver are built in
```

The model IDs are examples. Use the IDs from the provider's own model list, such
as the [OpenAI model guide](https://developers.openai.com/api/docs/guides/model-guidance?model=gpt-5.6)
and the [Claude model overview](https://platform.claude.com/docs/en/about-claude/models/overview).

| Field | Meaning |
| --- | --- |
| `display_name` | Optional label shown in model pickers. A blank label uses the profile key. Editing it keeps the default and existing sessions linked to the same key. |
| `provider` | `openai`, `anthropic`, `gemini` or `deepseek`. OpenAI models whose IDs start with `gpt-5`, `o1`, `o3` or `o4` use the Responses API; other OpenAI models use Chat Completions. DeepSeek uses the Anthropic driver with base URL `https://api.deepseek.com/anthropic`. |
| `model` | Provider model ID. |
| `api_key` | Provider API key. |
| `base_url` | Optional endpoint override, for proxies and compatible servers. |
| `thinking_level` | Empty (provider default), `low`, `medium`, `high`, or `disabled` (Anthropic only). |
| `max_output_tokens` | Output cap. Defaults to `120000`; must be positive. Maps to Anthropic `max_tokens`, OpenAI Responses `max_output_tokens` and Gemini `MaxOutputTokens`. `thinking_level` never changes an explicit value. Limits a provider does not support fail when the profile is prepared. |
| `context_window` | Context size in tokens, used for the context indicator and compaction. Defaults to `200000`; set it for any model where that is wrong. |
| `safety.classifier` | See [Safety classifier](#safety-classifier). |
| `params` | Provider-specific options, for example `params.max_request_bytes`. |

For compatibility, Gemini profiles still read the old `params.max_tokens` when
`max_output_tokens` is absent. New configuration should use the top-level field,
which takes precedence.

Codex sessions do not use these profiles. They use Codex's own login and model
settings, so none of the defaults on this page apply to them.

### Resuming a Codex session

If Codex is still closing the thread when you return, Zotigo briefly retries
opening it. This does not resend your message. If you still see a closing
notice, wait a moment and send again in the same conversation.

### Session titles

The daemon names every new session, whichever client or channel started it:
first from the opening message, as soon as it is accepted, and again after the
first turn completes, when the answer makes the topic clear. A title you set,
and titles given by channels, forks and schedules, are never replaced. Codex
sessions are named the same way, and the name is also set on the Codex thread.

```yaml
title_profile: gpt-5.6-luna          # profile that writes titles; defaults to default_profile
```

`title_profile` and the profile it names are read from the global file only.
Naming runs in the background for every session, so a project file cannot
redirect session content (or your API keys) to another endpoint.

Each session costs up to two short requests with low reasoning effort, so a
small, fast profile is a good choice. If no profile can be resolved (for
example on a host that only uses Codex), sessions are not named and clients
show the opening message instead.

## Approval modes

Every session has one of three approval policies. The daemon defaults to Auto
when the client omits the policy. Desktop, Web and mobile preselect Full access
for new ordinary conversations. ACP sessions start in Manual.

| Mode | API value | Behavior |
| --- | --- | --- |
| Manual | `manual` | Every tool call not classified as safe asks for approval. |
| Auto | `auto` | Each call is classified (`safe`, `low`, `medium`, `high`, `blocked`). Calls at or above `review_threshold` are sent to the safety classifier, which approves them or asks you. |
| Full access | `bypass_permissions` | Runs every registered tool without classification, snapshots or approval, including calls a tool would otherwise block. |

In the TUI, Shift+Tab cycles Manual → Auto → Full access while the session is
idle. `zotigo --dangerously-skip-permissions` starts a session in Full access.
The policy also applies to resumed pending actions and spawned subagents. Use
Full access only where unrestricted tool execution is acceptable.

### Safety classifier

```yaml
safety:
  classifier:
    enabled: true                    # false skips the classifier entirely
    review_threshold: medium         # safe | low | medium | high | off
    profile: gpt-5.6-luna            # profile used by the classifier; defaults to the active profile
    timeout_ms: 20000                # per attempt; small reasoning models often take 10-20 s
    max_recent_actions: 6            # prior agent actions sent as context
    capture_raw_audit_context: false # store raw tool arguments in the audit log
    max_audit_context_chars: 1200    # per-entry cap when raw capture is on
```

The block is optional and the values above are the defaults. It is set per
profile, so each main model can choose its own reviewer.

## Web search

`web_search` is registered only when a search backend has a key. Tavily and
DeepSeek are supported; see [Web search backends](web-tools.md). `web_fetch` is
always available.

## Skills

Skills are folders containing a `SKILL.md`. Zotigo loads them from:

- built-in skills shipped with Zotigo;
- `~/.agents/skills/` (user);
- `<project>/.agents/skills/` (workspace).

Only an index (name, description, path) goes into the system prompt. The model
reads the full `SKILL.md` when you mention `$skill-name` or the task clearly
matches the description. In the TUI, `/skills` rescans the directories and
lists skills. Use `/skills --reload` to force a rescan on older daemons.
Invoke a skill with `/<skill-name>`. Older `~/.zotigo/skills` and
`~/.claude/skills` directories are not read.

## Project instructions

`AGENTS.md` and `CLAUDE.md` in the session's working directory are added to the
system prompt together with the working directory, platform, date, time zone and
the session or Workspace identity.

## Hooks

Hooks run local commands at session, turn and tool events. They are configured
in `~/.zotigo/hooks.yaml`:

```yaml
version: 1
hooks:
  PreToolUse:
    - command: /usr/local/bin/check-tool
      args: ["--strict"]
      matchers: ["shell"]            # tool names; "*" matches all
      timeout_ms: 5000
  PostToolUse:
    - command: /usr/local/bin/log-tool
```

| Field | Meaning |
| --- | --- |
| Event key | `SessionStart`, `SessionEnd`, `TurnStart`, `UserPromptSubmit`, `TurnEnd`, `PreToolUse`, `PostToolUse` |
| `command`, `args` | Program to run; required. The event is passed as JSON on stdin. |
| `agents` | Optional list of agent names the handler applies to. |
| `matchers` | Optional values to match: the tool name for tool events, the session source or result for session events. Not allowed for `UserPromptSubmit`. |
| `timeout_ms` | Defaults: 5 s for `PreToolUse`, 10 s for `PostToolUse`, 1.5 s for `SessionEnd` and `TurnEnd`, 3 s otherwise. |
| `async` | Run without waiting. Defaults to true for `PostToolUse`; not allowed for `PreToolUse`. |

A `PreToolUse` hook can block a call by exiting with code 2 (the first paragraph
of stderr becomes the reason) or by printing one JSON object such as
`{"decision": "deny", "reason": "..."}`. `"allow"` lets the call continue through
the normal approval policy. Invalid handlers are skipped and logged; they do not
disable the other handlers.

## Request size limits for native providers

These limits apply to the native `openai`, `anthropic`, `gemini` and `deepseek`
providers, not to Codex sessions.

Each request has a 24 MiB serialized-body budget, separate from the token
context window. Override it for an endpoint with `params.max_request_bytes`
(65536 to 67108864 bytes).

Images from user messages and tool results are prepared on a request-only copy.
Previews are at most 2048 pixels per side and 1 MiB each. Small PNGs stay
lossless; larger previews may become JPEG. Prepared images are cached, up to
32 MiB per provider instance. Half the body budget is a soft limit for images.
When images exceed it, Zotigo replaces the oldest images in batches with
text placeholders, aiming to leave a quarter of the image budget free for
later calls. It keeps current-turn images, tool-result structure and source
paths. Persisted history and original files stay unchanged.

Within one running agent turn, later requests keep the last successful image
quality and do not restore omitted images, even on a smaller retry. This
reduces changes to the prompt prefix. Further budget pressure may still
require another batch of omissions or lower quality. A new turn, profile
change, history compaction or session restore starts a fresh calculation.

The final request body, including tools, system text and base64 data, is checked
before sending. An HTTP 413 triggers at most two retries with smaller images, and
only before any response has been delivered. If the current input still does not
fit, the request fails with a message asking you to reduce it; history is not
erased. Remote image URLs and file IDs stay as references and are not downloaded.

## Multi-round subagents

Try “Use a Zotigo subagent
with my `review` profile to review the diff. Fix the findings, then ask the
same reviewer to check again.” Use a profile available to the parent session.
For Codex, start a new session after upgrading so the thread receives the tools.

The reviewer starts with the task description and defaults to the parent’s
working directory. It keeps its own history between reviews in the same session. Each round
appears in the parent's timeline. A completed reviewer stays available for an
hour of inactivity under the same caller, workspace and approval settings.
Use `list_subagents` to find it or `close_subagent` to release it. Child conversations cannot resume after a
daemon restart. To request a re-review, the parent uses `send_subagent_message`
with the original `subagent_id`. In a workspace, for work that needs an independent entry
in the session list, use `create_session` and follow up with
`send_session_message` using the persistent `session_id`.

Zotigo uses `spawn_subagent` in workspaces, standalone sessions (including
the terminal and ACP clients), and authorized Channel conversations. Channel
children inherit the sender identity and approval constraints. Choose a
working directory inside the bound workspace. Scheduled runs and trigger
callbacks cannot start children. Codex also has its own native agents.

- The default runtime matches the parent. Use `workdir` for an existing
  directory, absolute or relative to the parent. The profile still comes
  from the parent's configuration.
- The default mode is `read_only`. Choose `workspace_write` to allow edits.
  Requests for a wider working directory or actions requiring approval appear
  in the parent session with the child's name, subject to the parent's
  approval policy. A read-only Codex child cannot escalate its sandbox.
- Launch returns immediately. Use `wait_subagent` to collect the result.
  Unfinished foreground work stops when the parent turn ends. In a local workspace user turn, set `run_in_background: true`
  on `spawn_subagent` to keep the initial round running after a normal reply.
  Each session reserves six slots for outstanding background reports across
  active rounds and queued results. If all six are in use, collect a report
  or drain the queue before launching another background round.
  Usage statistics count each background round separately. While a child is running,
  wait for it to finish or close it before changing approval policy, binding the session
  to a Channel, or archiving or deleting its workspace.
  A report returned by `wait_subagent` suppresses automatic notification.
  Otherwise the daemon queues a follow-up in the parent session. Poll timeouts
  leave notification enabled. The background round cannot request approval
  once the parent finishes. Follow-up rounds run in the foreground.
  Channel, standalone and delegated inputs cannot register this follow-up.
  Existing Codex threads keep their original schema. Start a new thread if
  the option is missing.
- On launch, `timeout_ms` sets the limit per round, including approval time.
  The default is 30 minutes and the maximum is 60 minutes. The separate timeout on `wait_subagent`
  controls polling and leaves the child running.

## Subagent reports

Each successful round saves its full report under
`artifacts/subagent-reports/<content-hash>.md` in the parent workspace.
Standalone sessions use the parent's working directory as the root. The
child's working directory has no effect on this location. `wait_subagent` returns
`report_path`. If saving fails, it returns `report_error` and the report
remains available for paging until another round starts or the child closes.

## Cross-session message search

The daemon maintains a derived SQLite FTS5 file, `message-search-v1.sqlite`,
next to `catalog.sqlite`. It uses the existing conversation text projection
and checks for changes every 30 seconds. Initial indexing takes additional
time and disk space. Search stays on the selected host and uses no model
tokens. Treat this index and its SQLite side files as sensitive session data.

## Observability

Langfuse tracing is off unless enabled with both keys:

```yaml
observability:
  langfuse:
    enabled: true
    host: https://cloud.langfuse.com   # default
    public_key: pk-...
    secret_key: sk-...
```

Set `ZOTIGO_DEBUG=1` before starting a process for verbose agent and provider
logs. For an installed daemon, add `export ZOTIGO_DEBUG=1` to
`PREFIX/config/daemon.env` and restart it. Diagnostic logs are described in
[Installation](installation.md#local-diagnostic-logs).

## Feishu channel sessions

Connection settings can supply a default runtime for new sessions. Set a Zotigo profile or a Codex model and reasoning effort. A workspace alias may override that default, and a group may override the alias. Without an override at any level, new sessions use the workspace's default Zotigo profile. Binding an existing session uses its own runtime.

A bot owner can mention the bot with these commands in a group:

| Command | Effect |
| --- | --- |
| `/bind oncall shared` | Bind the workspace named by the alias and share a session for top-level mentions in an ordinary group. |
| `/allow all`, `/allow owner` | Let everyone in this bound group trigger Zotigo, or restrict it to application owners. Takes effect on the next message, including in existing topics. |
| `/bind oncall topic` | Create a session per topic. This is the initial workspace binding default and the only mode allowed in a Feishu topic group. |
| `/mode`, `/mode shared`, `/mode topic` | Show or change how new conversations start. Replies to previously bound topics in the same workspace continue their own session. Switching back to shared resumes the group's shared session. |
| `/new` | In the main chat of a shared group, release the idle shared session. The next accepted mention creates its replacement. Session history and existing topics remain available. |
| `/model` | Show the current runtime's choices. Use a Zotigo profile, or a Codex model and optional reasoning effort, within that runtime. |

When a mention in a reply starts a new session, opening a Feishu thread on that mention continues the same session. Replies under the original root can still reach it.
