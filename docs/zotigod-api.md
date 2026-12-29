# zotigod HTTP API

`zotigod` exposes a small HTTP API for desktop clients. The TUI and the ACP adapter use the same API; see [TUI and ACP on the session service](terminal-and-acp-clients.md). It listens on `127.0.0.1:8766` by default. Desktop may cache responses locally, but zotigo remains the source of truth for session state and display history.

## Remote access and authentication

A non-loopback listen address requires a bearer token file. Generate a token on the daemon host and start zotigod on a concrete private address:

```sh
umask 077
openssl rand -base64 32 > ~/.zotigo/daemon.token
zotigod \
  --addr 10.20.30.40:8766 \
  --auth-token-file ~/.zotigo/daemon.token
```

Desktop sends the token on every public request, including the SSE event stream:

```http
Authorization: Bearer <token>
```

`GET /health` is intentionally unauthenticated so clients can distinguish an unreachable daemon from an authentication failure. Its data includes `status: "ok"`, `protocol_version: "1"`, and running build identity fields `version` (the code-owned release constant) and `commit` (optional Go VCS metadata, `unknown` when unavailable), plus `process_id` (the daemon PID as a string, for local service verification), and `features`, a list of behaviors clients can rely on without comparing versions (`session_titles`: the daemon names sessions itself, see [Session titles](#session-titles)). These fields are additive; older daemons may omit them. All other public endpoints return `401` with code `unauthorized` when the token is missing or incorrect. Clients that discover an occupied daemon address must validate this complete health envelope; an arbitrary HTTP `200` is not a compatible zotigod. Starting on an address owned by another service fails immediately with `daemon_port_occupied` in the daemon log.

Plain HTTP authenticates the caller but does not hide tokens, prompts, or results from the network. Use a trusted private network, a VPN, or an HTTPS reverse proxy when the network is not trusted. Do not put the token in a query parameter.

The daemon generates a separate worker token for each daemon process and passes it only to workers that it launches. `/internal/*` HTTP endpoints and the internal worker WebSocket accept that worker token, not the desktop token.

When `--addr` uses a wildcard host, locally spawned workers dial loopback by default. `--worker-daemon-url` can override that callback independently of the listen address, for example:

```sh
zotigod \
  --addr 0.0.0.0:8766 \
  --auth-token-file ~/.zotigo/daemon.token \
  --worker-daemon-url http://127.0.0.1:8766
```

## Public endpoints

- `GET /health`
- `GET /agents`
- `GET /skills`
- `POST /agents/codex/prepare`
- `GET /config/profiles`
- `GET /config/models/favorites`, `PUT /config/models/favorites`
- `GET /config/models`, `PUT /config/models`, `POST /config/models/test`
- `POST /sources/inspect`
- `POST /projects`
- `GET /projects?status=active|archived|all` (`active` is the default)
- `GET /projects/{id}`
- `PUT /projects/{id}`
- `GET /projects/{id}/archive-preview`
- `POST /projects/{id}/archive`
- `POST /projects/{id}/unarchive`
- `GET /projects/{id}/delete-preview`
- `POST /projects/{id}/delete`
- `POST /projects/{id}/sources`
- `DELETE /projects/{id}/sources/{source_id}`
- `POST /projects/{id}/workspaces`
- `GET /projects/{id}/workspaces?include_archived=true`
- `GET /workspaces/{id}`
- `GET /workspaces/{id}/sources`
- `POST /workspaces/{id}/sources`
- `POST /workspaces/{id}/retry`
- `GET /workspaces/{id}/archive-preview`
- `POST /workspaces/{id}/archive`
- `POST /workspaces/{id}/unarchive`
- `GET /workspaces/{id}/delete-preview`
- `POST /workspaces/{id}/delete`
- `POST /sessions`
- `GET /sessions`
- `GET /sessions/{id}`
- `PUT /sessions/{id}/profile`
- `PUT /sessions/{id}/approval-policy`
- `POST /sessions/{id}/start`
- `PUT /sessions/{id}/codex-settings`
- `GET /sessions/{id}/items`
- `GET /sessions/{id}/events`
- `GET /catalog/activity`
- `GET /usage/activity`, `GET /usage/sessions`
- `POST /sessions/{id}/title-suggestion`
- `POST /sessions/{id}/messages`
- `POST /sessions/{id}/fork`
- `POST /sessions/{id}/pause`
- `POST /sessions/{id}/steering`
- `POST /sessions/{id}/approvals/{approval_id}`
- `GET|POST /channels/connections`
- `GET|PUT|DELETE /channels/connections/{id}`
- `GET /channels/connections/{id}/groups`
- `GET /channels/connections/{id}/groups/{chat_id}/members`
- `GET /channels/conversations?connection_id={id}`
- `GET|PUT /channels/conversations/{id}`
- `GET /channels/conversations/{id}/messages`

Internal worker endpoints under `/internal/sessions/...` are not public desktop API and may change without compatibility guarantees.

For `POST /sessions/{id}/fork`, idempotency and runtime compatibility, and the Session tools' time filters, see [Session time queries and fork](session-tools-time-and-fork.md).

### Channels

Channels are daemon-owned IM connections. All endpoints use the normal daemon Bearer token and therefore expose owner configuration, including prompt text and observed sender IDs, only to authenticated daemon clients. App secrets are stored separately in `~/.zotigo/channel-secrets.json` with mode `0600`; API responses expose only `has_secret`.

`DELETE /channels/connections/{id}` returns `409` while any conversation still has a bound Session, including disabled or dormant topics. Clients confirm deletion first; the server checks the binding before stopping the connection or removing credentials. Unbound Session history is retained.

Channel metadata is stored in `~/.zotigo/channels.sqlite`. Its first released schema is version 1. zotigod creates that schema atomically for a fresh store and rejects unversioned development databases instead of guessing their shape. Additive settings with defaults (`progress_detail`, `bind_aliases`) are added as columns at startup without raising the schema version, so an older zotigod can still open the store and leaves those values untouched.

`POST /channels/connections` creates a connection. `PUT` replaces its editable configuration. An omitted `app_secret` keeps the stored value; a supplied value replaces it, and `clear_secret: true` removes it. An enabled connection requires a nonempty secret. The first provider is `feishu` and uses the official Go Channel SDK long connection. `progress_mode` accepts `auto`, `cot`, or `interactive_card`. New UI connections default to `auto`; omitted values retain the connection's current mode. `cot_available` reports that this daemon build implements the COT protocol; an individual app may still be rejected by Feishu if it lacks COT entitlement. `owner_sender_ids` is a read-only connection-level list resolved from the provider application owner when the adapter starts. For Feishu this uses the application's own `app_id` and requests `open_id`; IDs are application-scoped. The Feishu app needs `application:application:self_manage` to resolve its own owner. The resolved list determines the trusted `owner` actor role.

`cot_domain` optionally sets the trusted HTTPS hostname for Feishu COT requests per connection. Omission on update preserves the setting; an empty string uses the built-in host.

`progress_detail` sets how much of a run the chat sees: `brief` (the default) shows tool kinds only; `detailed` adds a one-line argument summary for each tool (a command, path, pattern, query or URL, at most 80 characters) and the assistant's interim text between tool calls; `full` also adds the model's thinking. Narration and thinking are trimmed to 1200 characters. Assistant text without tool calls is held until later activity in the same turn shows it was not the final answer, which is sent separately as before. Tool results and file contents are never sent at any level. An omitted value keeps the current level. `bind_aliases` is a list of `{ "name", "target" }` pairs: `target` is a Session (`sess_…`) or Workspace (`workspace_…`) ID, and `name` is a single word without any Unicode white space (as `/bind` splits its words there), unique without regard to case, that does not itself look like an ID. Omitting `bind_aliases` keeps the saved list; an empty list clears it.

`GET /channels/connections/{id}/groups` asks the running adapter for the group chats the bot currently belongs to and merges each group with its rootless configuration record. Each result includes official group metadata, `chat_mode` (`group` or `topic`), `available`, `conversation_id`, and the current Workspace binding. The Feishu implementation pages through `GET /im/v1/chats`; direct messages are not returned or supported in this version. A connection can therefore run before any group is authorized.

`GET /channels/connections/{id}/groups/{chat_id}/members` returns provider member IDs and display names for an authorization picker. Feishu apps need the `im:chat.members:read` scope. This endpoint is configuration-time discovery; message admission never performs a provider member-list request.

Connections expose `default_runtime` (null when unset), and workspace bind aliases may supply `runtime`. Either runtime object names `agent` plus `profile_name` for Zotigo or `model` and `reasoning_effort` for Codex. On connection update omit the default to keep it, or send an empty object to clear it. The same rule applies to the runtime on an unchanged alias name and target. Group runtime updates accept `runtime_mode` (`inherit` or `replace`). New sessions resolve group override, matching bind alias, connection default, then workspace default in that order. The response's flat runtime fields describe the effective choice and `runtime_source` identifies its origin. When selecting an existing shared session and changing the group default together, send `runtime_mode: replace` and a separate `runtime_override` object for future sessions. The flat fields identify the selected session’s runtime. Conversation responses also expose the configured group default as `runtime_override` when present, including while a shared session has a different live model. Existing sessions retain their own runtime.

Switching mode within a workspace preserves existing topic bindings and the shared session. Replies to an existing bound topic keep its session in either mode. In shared mode other authorized mentions use the group session and receive a direct reply. A top-level `/new` releases an idle shared session; the next accepted mention provisions a replacement. A topic group only supports topic mode.

The daemon discards messages from groups without an enabled rootless binding, and messages rejected by that binding's `sender_policy`, before retaining their content. Owners can mention the bot with `/bind [target [shared|topic]]`, `/unbind`, `/allow all|owner`, `/mode [shared|topic]`, or `/new`. The daemon consumes these commands, including malformed arguments, before dispatch. Bare `/bind` reports the binding and aliases. Targets can be a Session ID, Workspace ID or case-insensitive alias. Workspace bindings start in topic mode unless explicitly set to shared, and repeating the same binding preserves the chosen mode. Binding a Session selects shared mode and uses its existing runtime. Both pass the same validation as `PUT /channels/conversations/{id}`. A group that has no senders configured starts with `sender_policy: owners`. `/unbind` disables the group and clears its Workspace and shared Session. Commands write onto the group as stored when they finish, changing only the fields they own, so edits made meanwhile (such as disabling the group or narrowing its senders) are kept; if the binding a command decided on changed meanwhile, it replies so and writes nothing. `/unbind` still clears a group that was only disabled, or whose shared Session was archived meanwhile. A group that gained a Session meanwhile (chosen on the Channel page or created by a mention; the two are not told apart), or was moved to another Workspace or strategy or enabled again, keeps that newer binding; the reply says the binding changed, and sending `/unbind` again clears it. `/model` on a Session rechecks the group's binding and that the Session still belongs to it after resolving the choice, and holds the binding until the switch is recorded, so a group disabled or rebound meanwhile keeps its Session's model. Members' commands and commands without a mention are ignored like any other message in an unbound group. Owners can also send `/model` in a bound group. It applies to the message's scope: the shared Session of a `shared` group, the Session of the topic a reply belongs to, or, for a top-level message in a `topic` group, the runtime of Sessions created for new topics. `/model` alone reports the current model and lists the choices; `/model <profile>` switches a Zotigo runtime and `/model <model> [reasoning effort]` a Codex runtime (an omitted effort keeps the current one when the model supports it). It never changes the agent. A Session switch uses the same path as `PUT /sessions/{id}/profile` or `PUT /sessions/{id}/codex-settings` and requires the Session to be idle; existing topics keep their own Sessions' models. `sender_policy` is `owners`, `all`, or `selected`; `selected` uses `allowed_sender_ids`, while `owners` uses the provider-resolved connection owners. Sender policy changes apply immediately to existing topics. A group binding requires a ready Workspace, a valid Session runtime selection, and at least one allowed sender only when `sender_policy` is `selected`. The runtime fields are `agent`, `profile_name`, `model`, and `reasoning_effort`. `agent` defaults to `zotigo`. A Zotigo binding may leave `profile_name` empty to follow the Workspace `default_profile`, or select a named profile from that Workspace; `model` and `reasoning_effort` must then be empty. A Codex binding requires a model and supported reasoning effort reported by the daemon's Codex runtime, while `profile_name` must be empty. For group chats, the stable binding key is `(connection_id, chat_id, root_id)`: a new top-level message uses its own `message_id` as `root_id`, and later replies use Feishu's `root_id` to return to that Conversation. `thread_id` is optional delivery metadata because Feishu may create the topic only after the bot first replies. Direct-message events are ignored. The conversation resource exposes optional `root_id` and `thread_id`, while `chat_id` remains the containing group used for authorization checks and delivery. `chat_name` is the containing group name resolved from Feishu and is independent of the topic `display_name`. The first observed top-level message supplies a bounded display-name suggestion; owners may rename it without later messages overwriting that choice. When a message mentions the bot in a topic without a bound Session and its sender is allowed by the rootless group binding, zotigod creates a fresh Session (including when the first mention is a reply in an existing topic) in the group's Workspace using the selected runtime. It resolves an empty Zotigo profile to the Workspace default and copies the resolved Agent/Profile or Codex Model/Reasoning effort, together with the group policy, into the rooted conversation before dispatch. Later group runtime changes affect only new topic Sessions. Replies in the same Feishu topic continue that Session without requiring another mention. Authorized follow-up messages steer an active turn or start a new turn when idle; the worker decides at input admission. Steering receives an acknowledgment rather than a duplicate turn result. If the active task originated in Channel, its original delivery continues reporting the result; steering a Desktop-started task does not create a new Channel result subscription. Changed approval policy or prompt revisions must still pass the existing admission checks. Existing rooted conversations still require an enabled Session binding and an allowed sender. Other authorized-group events remain visible in channel history with a rejection reason. Existing events are never executed after an owner later changes the allowed senders. Cached messages are pruned to seven days and the newest 500 rows per conversation. The receive event supplies a stable sender ID but no display name. After all early type/self-message checks, the adapter makes a bounded `GET /im/v1/messages/{message_id}?with_sender_name=true` lookup for an uncached sender name, or when a reply event lacks the root needed for safe routing. A top-level message does not require a thread lookup: its own message ID is the root. A reply whose event and lookup both lack a usable root is rejected instead of being routed into the rootless group binding. Successful names are cached per connection; a failed optional name lookup leaves `display_name` empty so clients fall back to the stable sender ID. After the same authorization checks, an exact `@bot /stop` is routed to the durable session pause command instead of starting or steering an agent turn. It is idempotent when the session has no active turn or is already stopping.

Before dispatch, the adapter creates either a COT message or an interactive-card reply anchored to the incoming message. `auto` falls back to a card only when Feishu explicitly rejects COT creation; transport errors and malformed success responses remain delivery-unknown and never start an agent. Channel dispatch uses automatic input admission: an active turn receives steering, while an idle session starts a turn. Steering acknowledgment emits its own run-start and completion events without subscribing to the original turn result. At the default `brief` level, COT receives a fixed projection of durable run, tool-name/status, and approval events; it never receives reasoning, prompts, tool arguments, tool results, secrets, or file contents. The `detailed` and `full` levels opt into argument summaries in tool titles, and into narration and thinking as reasoning nodes (Feishu does not render `TOOL_CALL_ARGS`); interactive cards at those levels list the latest 15 steps under the status text. Feishu requires the final answer to be a separate message, so it is sent as a Markdown interactive card using a strict reply in the same thread before `RUN_FINISHED`. Interactive-card mode keeps the final answer in the card. The public API intentionally has no arbitrary send-message endpoint. Public failures use fixed text; detailed runtime/provider errors remain in the owner-authenticated local message status and daemon log.

Before creating provider-side progress, the daemon persists a provider-opaque cleanup intent. The Feishu adapter then best-effort adds an `OnIt` reaction to the inbound message and replaces that intent with the returned reaction ID. The marker is removed at every terminal outcome. Startup retries cleanup for interrupted and previously completed deliveries, including an uncertain create response, so the remote-success/local-crash window remains recoverable. Reaction failure never blocks an otherwise authorized task. Final cards render runtime attribution from the durable `turn_started` item for that exact turn; older items fall back to the bound Session runtime snapshot. The Feishu app needs `im:message` for the recoverable indicator lifecycle. Create/delete-only reaction permission is insufficient because uncertain-create and idempotent-delete recovery must list the bot's reactions on the message.

Channel connections accept `approval_policy: "auto" | "bypass_permissions"` (default `auto`). Conversations accept the same values, or an explicitly empty value to inherit the connection policy. An omitted `approval_policy` preserves the existing value on both connection and conversation updates; new connections default to Auto and new conversations default to inheritance. Full access (`bypass_permissions`) skips runtime tool approval; it does not change allowed senders, channel bindings, or host-side authorization. Each new turn applies the current effective policy together with the prompt revision, recycling an idle worker when either changes. An active turn or pending human request retains its current policy. The Channel continues to own approval policy. Model and profile selection can be changed on the individual Session. Existing channel databases migrate to Auto; no historical configuration is promoted to Full access.

Connection prompt fields are owner additions. Zotigo appends system additions after its immutable built-in system prompt and appends approval additions after the immutable classifier protocol. In Auto mode, `review_all_tools` routes otherwise-safe calls through the classifier; hard blocks and mandatory approvals still take precedence. Conversation prompt modes are `inherit` or `replace`; `replace` changes only the owner addition and supports an explicitly empty string. Prompt configurations apply to both Zotigo and Codex Sessions. Each Channel turn resolves the current group override against the current Connection defaults. Before admitting a new turn from either the Channel or Session API, zotigod synchronizes that effective configuration to the bound Session under the session operation lock and increments its prompt revision when it changed. An active turn or pending human request keeps its current configuration; steering continues that turn, and the update is applied when a later new turn can be admitted. Native workers also check the revision before accepting the command.

For a Codex Channel Session, zotigod passes the effective agent and approval guidance to Codex app-server as thread `developerInstructions`. This guidance does not grant approval or replace Codex's own approval and safety policies. When the effective configuration enables `review_all_tools`, zotigod also selects Codex's `auto_review` approvals reviewer. On both `thread/start` and `thread/resume`, zotigod passes `config.auto_review.policy` as a complete policy made from the current immutable Zotigo security baseline plus the effective owner guidance. This is necessary because Codex treats that field as a replacement policy. The baseline can be strengthened for existing Sessions by a zotigod update; the owner portion is refreshed on the next admitted Channel turn and may only add restrictions. The reviewer evaluates only approval requests surfaced by Codex; selecting it does not route every tool call through the reviewer, widen the sandbox, or turn owner guidance into an approval grant. Each Channel turn carries its host-attributed `RequestContext` separately in `turn/start.additionalContext` under `zotigo.request_context`, with kind `application`; the user message body remains unchanged, and a later local turn does not inherit an earlier Channel identity. This field is part of the Codex app-server experimental API negotiated by zotigod during `initialize`; the deployed Codex build must expose the corresponding `additionalContext` capability. The context includes the provider-resolved bot ID and display name, the provider group ID and current group name, the current sender identity and owner/member role, and current/parent/root/thread message IDs. The optional `external_parent_message_id` identifies the message directly referenced or replied to by the current input. Display names are untrusted metadata; IDs and roles are host attributed.

`GET /channels/conversations` lists cached conversations ordered by recent activity. `PUT /channels/conversations/{id}` sets display name, binding, allowed senders, Session runtime, prompt overrides, `progress_detail`, and `session_strategy`. A group's `progress_detail` overrides the connection level; an empty string inherits it and an omitted field keeps the saved value. A rootless group is enabled with a Workspace and at least one sender ID. Strategy `topic` (the default when omitted) clears the rootless `session_id`; each top-level mention provisions a rooted Session and topic replies continue it. Strategy `shared` keeps one Session on the rootless group: an empty `session_id` provisions it on the first mention, while a supplied ID must name an idle, unbound Session assigned to the selected Workspace. Existing history and the Session's runtime are retained. The selected group's effective prompt is applied on the next admitted Channel turn. Every shared-mode input requires an @mention and is routed to that one Session. An accepted mention receives a direct reply in the main group, including when the message quotes or replies to another message. Previously rooted Sessions remain dormant while the group uses `shared`, preserving their history and binding if the group later returns to `topic`. Feishu topic-mode groups require the `topic` strategy; both the daemon and clients reject `shared` for those groups. Omitting a runtime field preserves its current value so callers can update unrelated settings; send an explicit empty string when switching agents requires clearing an incompatible field. A rooted topic is enabled with its generated Session and at least one sender ID. Its runtime fields are an immutable resolved snapshot while that Session stays bound. The snapshot records the initial selection. Subsequent turns use the bound Session’s current model settings, including changes made from Desktop. A Session may have at most one active rooted channel binding. `GET /channels/conversations/{id}/messages` returns up to 100 recent cached messages (maximum 200 when `limit` is supplied). Delivery records expose `reply_message_id`, the actual `delivery_mode`, optional `cot_id`, optional `processing_marker_id`, optional `final_message_id`, and the last durable `projected_sequence` for owner-side diagnosis.

`POST /sessions/{id}/archive` requires an idle Session and removes its Channel binding under the same configuration/admission fence. Clients confirm this side effect before archiving. A shared group retains its configuration and creates a new Session on the next mention; a rooted topic is disabled and no longer continues the archived Session. Unarchiving does not restore a binding. If the binding write fails, the daemon attempts to restore the prior archive state and reports the error; the operation is retryable. Session and Channel records live in separate stores, so this is not a crash-atomic transaction.

After any unbinding (including replacement, disconnect, or archive), the next new Session turn clears its Channel prompt and automatic-review overrides and restarts an idle worker if needed. An existing active turn retains its current configuration until it ends. Codex receives explicit empty `developerInstructions` and `approvalsReviewer: "user"` on resume to remove previous Channel overrides; its registered dynamic tools remain present but cannot read without an authorized binding.

New threads use provider-specific history guidance. Existing Codex threads with a registered channel.read_messages tool retain the legacy authenticated handler. Only the current authorized Channel request may use it. The daemon supplies current and directly quoted content in request context, with validated image inputs ordered current first. A missing quote or unavailable quoted image does not block delivery. The Feishu adapter supplies file and media metadata and prompts the agent to consult lark-im and use lark-cli with a matching bot for additional authorized reads. The local delivery log remains available for diagnostics and legacy calls.

Channel Session tools recheck the current connection owner on every call. Owners may list and read other active Sessions within the bound Workspace; other Channel senders may only list and read their bound Session. Owners may also fork these readable Sessions through a completed turn, subject to existing runtime, approval and prompt compatibility checks. Other write/control permissions are unchanged, and cross-Workspace reads or forks remain forbidden. Ownership is resolved from the stored connection and trusted input actor, never a model argument or claimed actor role.

Idle existing Sessions, including started and forked Codex threads, can bind without a Channel tool manifest. The compatibility field `channel_tools_eligible` is true. Channel restrictions are recorded separately from legacy tool versions.

Successful Channel replies include the producing runtime plus the completed turn's measured duration and provider-reported current-turn input and output tokens when available. Cached input is shown as a subset of total input so the compact attribution does not present it as fresh input. Missing usage is omitted rather than estimated.

On daemon startup, inbox rows left in `received` are failed before adapters start. A `claimed` row without a persisted reply receipt is marked `delivery_unknown`, because a remote carrier may have been created immediately before the crash. A `running` row with a receipt is never replayed as a new agent turn. After its connection starts, the daemon closes that same COT/card as failed; if a final receipt was already persisted, it instead restores the completed carrier state. If that recovery send cannot be confirmed, the row is `delivery_unknown`.

### Shared navigation

Navigation belongs to the daemon catalog; client selection and expansion state remain client-local.

- `GET /catalog/navigation` returns `{projects, workspaces, pinned, legacy_order_imported}`. Each list contains `{kind: "project" | "workspace" | "session", id}` entries in display order. Projects/workspaces include active nodes, and Pinned mixes all three kinds. Session order inside a workspace remains exposed through `organization.workspace_position`. Newly assigned Sessions receive a position before existing workspace Sessions, atomically with assignment, regardless of whether they are created by a client, Channel, Session tool, or fork. Clients do not need a separate position update after creation. Existing positions and pinned ordering are preserved.
- `PUT /catalog/navigation/pin` takes `{item: {kind, id}, pinned: boolean}`. Repeating a pin preserves its position. Pinning never changes membership or regular tree position. Archiving clears the pin. The existing session `/pinned` endpoint uses the same storage.
- `PUT /catalog/navigation/order` takes `{scope: "projects" | "workspaces" | "sessions" | "pinned", parent_id?, items: [{kind, id}]}`. Workspace/session scopes require their project/workspace parent ID respectively. Other scopes must omit it. A visible subset may be reordered; hidden nodes retain their slots. Duplicate items return 400 and stale, wrong-kind, or out-of-scope items return 409. Validation and writes are atomic. A manual reorder prevents subsequent legacy import.
- `POST /catalog/navigation/import` takes `{orders: [{scope, parent_id?, items}]}` for projects, workspaces and pinned only. The first import wins atomically; later imports are no-ops. Clients materialize their full legacy display order first, including new nodes absent from their saved preferences. Deleted/unpinned IDs are ignored. Existing session pins survive schema migration. If clients have different old local orders, the first connecting client determines the initial shared order.

Catalog schema 8 adds project/workspace position and pin columns plus a one-time import marker; schema 9 normalizes historical catalog structures for generated SQL migrations. Deploy the new daemon before the paired UI and update the UI repository's `daemon-version` to that daemon revision before release. Old binaries reject newer schemas. An explicit offline `zotigod catalog-migrate --root <root> --to 7` can prepare a rollback while preserving sessions, but discards the new project/workspace navigation preferences. Stop all daemons and take a consistent backup first. See [catalog migrations](catalog-migrations.md) for generation, version compatibility, dirty recovery and the old-daemon locking boundary. Old UI preferences are retained but no longer consulted after import.

### Workspace Sources

`DELETE /projects/{id}/sources/{source_id}` deregisters a Source from the Project's Source list and future Workspace Source selections. It does not remove files, Git branches, worktrees, existing Workspace bindings, or session history. Repeating the request for a deregistered Source succeeds. Existing bindings retain their Source metadata and support normal Workspace lifecycle operations. Adding the same path again reactivates the original Source ID when its repository identity and binding defaults still match; conflicting identity changes are rejected.

`GET /workspaces/{id}/sources` returns the Sources currently bound to a Workspace together with their binding mode, target path, status, and Git checkout configuration when applicable.

Git bindings also expose an optional top-level `repository_id` for repository identity. It is retained for pre-migration local checkouts even when `source.repository_id` is absent; clients should use it to exclude already-bound managed repositories. It does not change the existing checkout path or make the local Source managed.

`POST /workspaces/{id}/sources` adds one Source to an existing `ready` Workspace. The request uses the same Source selection shape as Workspace creation:

```json
{
  "source_id": "source_...",
  "base_ref": "main",
  "branch_name": "feature/oncall"
}
```

For Git Sources, `base_ref` defaults to `HEAD`. `branch_name` is optional; when omitted, zotigod generates a stable `feat/<workspace-slug>-<short-id>` branch when the Workspace is created. This default applies to both managed repositories and local sources; for a local source the branch is created in the user's original Git repository. Adding a Git Source to an existing Workspace reuses its branch name if all existing checkouts share one; otherwise it generates the default name. Explicit branch names take precedence. Previously created branches are unchanged; later Workspace display-name changes do not rename branches. Folder Sources require an explicit `mode` of `direct`, `reference`, or `copy`.

The Source must be currently registered in the Workspace's Project. A Source registered under another Project is rejected with `400`; register that path as a new Source under the target Project before binding it. Duplicate bindings and Workspaces that are not `ready` return `409`. Failures before Zotigo creates any owned Git ref or folder target roll back the planned binding, so the request can be corrected and submitted again. Failures after owned state exists remain visible on the binding and can be retried through `POST /workspaces/{id}/retry`.

### Workspace deletion

Workspace deletion removes managed Workspace files and linked Git worktree registrations, but preserves original Source directories, runtime session history, and all local and remote Git branches. Its sessions are self-archived, unpinned, and detached from the deleted Workspace and Project in the same catalog transaction that completes deletion. Titles and history remain available; these sessions no longer appear in active navigation or Previous sessions. Already self-archived timestamps are preserved. The current checkout may be on a different branch or detached HEAD; no branch switch or branch deletion is performed. Project deletion uses the same Workspace deletion behavior. This applies to future deletions; it does not guess ownership for sessions detached by older versions.

Both delete-preview responses advertise `preserves_local_branches: true` and return an empty `local_branches` deletion-target list. Clients promising branch preservation must reject a daemon whose preview omits this flag or returns false. Dirty worktree files can still be discarded after explicit deletion confirmation. Owner markers, managed paths, repository identity, and active session protection remain enforced. An interrupted deletion can be retried; already removed worktrees do not require their branches to be removed.

Source deregistration migrates the catalog to schema version 7, with existing Sources initially registered. Upgrade zotigod and CLI catalog readers together; older binaries reject the newer schema. Before upgrading, stop catalog writers and take a consistent backup of the catalog. Database rollback requires that backup or an explicit reverse migration; restoring the catalog alone cannot restore Workspace files deleted after the backup.

Current internal worker endpoints include:

- `GET /internal/workers/connect?session_id={id}`
- `POST /internal/sessions/{id}/worker/attach`
- `POST /internal/sessions/{id}/worker/finish`
- `GET /internal/sessions/{id}/commands`
- `POST /internal/sessions/{id}/turn/interrupted`

## Response envelope

Public HTTP endpoints return a JSON envelope in addition to the HTTP status code. Successful responses use `code: "ok"` and put the endpoint-specific DTO in `data`:

```json
{
  "code": "ok",
  "message": "",
  "data": {
    "id": "sess_8f0e12ab34cd56ef"
  }
}
```

Errors keep the non-2xx HTTP status and return a stable error body:

```json
{
  "code": "invalid_request",
  "message": "message requires text or images"
}
```

Current error codes include `unauthorized`, `invalid_request`, `not_found`, `method_not_allowed`, `conflict`, `request_too_large`, `session_not_live`, `session_in_use`, `profile_not_found`, `active_turn`, `approval_pending`, `runtime_occupied`, `runtime_closing`, `turn_stopping`, `command_pending`, `no_active_turn`, `turn_mismatch`, `command_id_conflict`, `workspace_not_ready`, `workspace_ambiguous`, `service_unavailable`, and `internal_error`.

Internal HTTP endpoints also use this envelope, except `GET /internal/sessions/{id}/commands` successful responses. The commands endpoint intentionally returns the raw command page so replayed HTTP commands and live WebSocket command frames can share the same command DTO. Command endpoint errors still use the structured `{ "code", "message" }` shape.

Unless a section explicitly says "raw response", response examples below show the endpoint-specific `data` payload.

## Read profiles

`GET /config/profiles?working_directory=/Users/me/workspace/project` returns the effective profiles for a project after merging the global and project Zotigo configuration. An explicit `working_directory` must be an absolute path to an existing directory. If omitted, zotigod uses its current working directory.

For a new Scratch session, use `GET /config/profiles?scope=global`: it reads global configuration only, matching the initial configuration of the new isolated Scratch directory. `scope=global` cannot be combined with `working_directory`; other scope values return `400`. For an existing session, pass its persisted `working_directory`, including Scratch sessions, so later local configuration changes and legacy directories are respected.

The response is safe for desktop clients and does not expose API keys, base URLs, provider parameters, or safety configuration:

```json
{
  "default_profile": "gpt-5.6-sol-high",
  "profiles": [
    {
      "name": "gpt-5.6-sol-high",
      "provider": "openai",
      "model": "gpt-5.6-sol",
      "thinking_level": "high",
      "max_output_tokens": 120000
    }
  ]
}
```

Profiles are ordered by `name`, and `max_output_tokens` is the effective native Zotigo value after applying the 120000 default. This endpoint only reads configuration and does not start a worker or create a session. Codex app-server model settings are separate and do not inherit this value.

## Model favorites

`GET /config/models/favorites` returns the ordered list in `data.items` (empty
array initially). Both methods require the usual daemon authentication and
return `Cache-Control: no-store`. The list belongs to the daemon state directory,
independent of workspaces and the global model settings revision.

`PUT /config/models/favorites` applies one idempotent change under a file lock
and returns the updated list. Example request to add a favorite:

```json
{"action":"add","items":[{"agent":"codex","model":"example","reasoningEffort":"high"}]}
```

`add` and `remove` take exactly one entry. Identity is the profile name for
Zotigo and the model ID plus reasoning effort (defaults to empty) for Codex.
For example, a Zotigo entry is `{"agent":"zotigo","profile":"dev"}`.
Profiles can be project-specific, so
clients determine availability against their current catalog. Malformed,
empty or oversized changes (over 256 KiB) return 400.

## Manage global model profiles

These endpoints configure the connected daemon's `~/.zotigo/config.yaml`, not
the client's machine or a project override. They use the same public API
authentication as other daemon operations. Responses use the normal API envelope
and `Cache-Control: no-store`. Older daemons return 404; clients must show an
upgrade/unavailable message rather than treating that response as an empty list.

`GET /config/models` returns `revision`, `default_profile`, `profiles`, and
`defaults` (`context_window`, `max_output_tokens`) from the runtime constants.
Each profile exposes `name`, `display_name`, `provider`, `model`, `base_url`, `thinking_level`,
`context_window`, nullable `max_output_tokens`, `mode` (OpenAI `params.mode`),
and `has_api_key`. The optional `default_max_output_tokens` is the value used
when that profile’s explicit output limit is cleared, including Gemini’s legacy
`params.max_tokens`. Clients must not treat these defaults as detected model limits;
OpenAI Chat Completions sends this limit as `max_completion_tokens` (including reasoning tokens); Responses sends `max_output_tokens`. The key itself and unrelated provider/safety fields are not
returned. This management projection is distinct from `/config/profiles`, which
continues to return the effective model selector catalog.

`PUT /config/models` accepts:

```json
{
  "revision": "revision returned by GET",
  "action": "create",
  "profile": {
    "name": "my-model", "provider": "openai", "model": "model-id",
    "base_url": "", "thinking_level": "", "context_window": 0,
    "max_output_tokens": null, "mode": "", "has_api_key": false
  },
  "api_key": "new-key"
}
```

Both model settings and `GET /config/profiles` return the effective `display_name`,
which defaults to `name`. Always use `name` for references and mutations. Labels
may repeat. Send `profile.display_name` only when the model settings response
advertises `supports_display_name: true`. Create and save accept up to 128 Unicode
characters without control characters. Surrounding whitespace is trimmed.
Omit the field to preserve an existing label or send an empty string to reset it.

Profile actions are `create`, `save`, `delete`, and `default`. Create rejects an existing
name; save requires an existing profile. Names cannot be renamed through this
API. Delete/default identify the profile by `profile.name`. Omit `api_key` to
retain the stored value; send an empty string to clear it. Environment-based
provider credentials can still apply after clearing the file's key.

The GET response also includes `web_search` with `provider`, `has_tavily_key`,
and `has_deepseek_key`. To update search settings, send the current `revision`,
`action: "web_search"`, and a `web_search` object with `provider` set to
`"tavily"`, `"deepseek"`, or `""` for the default. Omit `tavily_key` or
`deepseek_key` to keep the stored credential, or send an empty string to clear
it. Whitespace-only input also retains the stored key. Line breaks are invalid.
Selecting a provider explicitly requires a stored key or its host
environment variable. A missing key returns HTTP 400 with code `search_api_key_required`.

The first profile becomes the default. Deleting the current default requires
choosing another first, except when deleting the last profile. References from
other profiles' safety classifiers prevent deletion. Sessions, channel bindings,
and project overrides are not rewritten; clients should warn that existing
references may require another profile after deletion.

Writes patch YAML nodes, retain unrelated fields/comments, and atomically replace
the file with mode 0600. An advisory lock serializes management writers. A stale
revision or detected external file edit returns 409 without saving. Arbitrary
external editors do not share that lock: a simultaneous external replacement
after the final check cannot be excluded. YAML anchors/merge keys and symlinked
configuration files require manual editing. Existing workers retain their loaded
configuration; new workers load the saved values. Model lists can be refreshed
immediately. Codex login and model settings are independent.

`POST /config/models/test` accepts the same draft/revision shape, resolves an
omitted key server-side, and makes a short model request without tools or saving.
The request has a 20-second deadline and can incur provider charges. It returns
`{ "ok": true }`, or `{ "ok": false, "reason": "authentication" }` with reasons
`authentication`, `quota`, `model`, `timeout`, or `connection`. Raw provider errors
and generated text are not returned. It verifies a basic model response, not all
model capabilities. Configuration conflicts still return 409.

## Discover Agent Skills

`GET /skills` returns builtin and canonical user Skills from `~/.agents/skills`. Pass a Session ID to also merge Skills from the Session's saved semantic working directory at `<workspace>/.agents/skills`:

```http
GET /skills?session_id=sess_8f0e12ab34cd56ef
```

```json
{
  "skills": [
    {
      "name": "review-taste",
      "description": "Review code for correctness and maintainability.",
      "scope": "workspace",
      "enabled": true
    }
  ],
  "diagnostics": []
}
```

`force_reload` defaults to `true`. Each request rescans the applicable directories so newly added, moved, or removed Skills appear in the correct scope. Pass `force_reload=false` to reuse the cached list for that working directory when available.

Discovery priority is builtin, then user, then workspace, with a higher-priority same-name Skill replacing the lower-priority definition and adding a diagnostic. Responses never expose local Skill paths. Legacy `.zotigo/skills` and client-specific directories such as `.claude/skills` are not scanned.

## Create sessions

`POST /sessions` creates a zotigod session for a project directory. Desktop clients should pass the project root selected by the user:

```json
{
  "working_directory": "/Users/me/workspace/project",
  "profile": "gpt-5.6-sol-high",
  "approval_policy": "auto"
}
```

For workspace-bound creation, the response includes `workspace_position`, the position assigned at the front by the daemon. Clients should preserve it and skip their legacy post-creation position update. Older daemons omit this field; clients may retain that update only when it is absent.

Sessions default to `agent: "zotigo"`. A Codex-backed Session selects a concrete model and reasoning effort. Workspace assignment is optional; when supplied, the Workspace must be ready. For example, to create a Workspace-bound Codex Session:

```json
{
  "workspace_id": "workspace_...",
  "agent": "codex",
  "model": "gpt-5.6-luna",
  "reasoning_effort": "medium"
}
```

`profile` is valid only for Zotigo Sessions. `model` and `reasoning_effort` are valid only for Codex Sessions and are checked against the paginated `model/list` catalog using the runtime model slug. Creating a Codex Session does not create, reuse, or modify a Codex local Project. The worker uses the Session working directory as `cwd`. For a Workspace session this is the complete Workspace root, so `code/`, `notes/`, `artifacts/`, and root-level instructions share one context boundary; a Scratch session uses its own persistent directory. The first message creates a thread without `projectId`, and zotigod persists the returned thread ID as the Session backend binding. Resume uses the same `cwd` and does not change any existing Codex Project assignment.

Codex Sessions translate `approval_policy` to the Codex `approvalPolicy` (see "Change a session approval policy") and surface Codex approval requests through the same approval flow as Zotigo Sessions.

`GET /agents` performs binary discovery without starting app-server. `POST /agents/codex/prepare` starts the local UDS app-server and returns the model/reasoning catalog. Discovery checks `ZOTIGO_CODEX_BINARY` (an absolute executable path), then `codex` on `PATH`, then the standard per-user and system-wide ChatGPT.app locations on macOS. When discovery or startup initialization fails, Codex is omitted from the selectable `agents` list and reported in `unavailable_agents` with `availability: "unavailable"` and a diagnostic `reason`. Native Zotigo remains selectable. Restart zotigod after changing its environment or installing a runtime so the runtime registry is rebuilt.

`PUT /sessions/{id}/codex-settings` updates `model` and `reasoning_effort` for a Codex Session. The values apply to the next turn; the Codex thread and Project binding do not change. This also applies to Channel-bound Sessions.

An explicit `working_directory` must be an absolute path that resolves to an existing directory. Session ownership (Project/Workspace) and execution `cwd` are separate:

- `workspace_id` alone runs the session at the Workspace root.
- `workspace_id` with `working_directory` keeps that directory as `cwd` (for example `<workspace>/code/backend`). It must be the root or a descendant of the Workspace root, compared both lexically and after resolving symlinks; otherwise the request returns `400`.
- `working_directory` alone creates a directory session. When the directory is inside a Workspace, the session is bound to it automatically and keeps the given `cwd`. A directory outside every Workspace stays an ordinary directory session: it has no `session_organization` row until a title, pin or archive operation creates an unowned one, and no Project or Workspace directory structure is created. If the containing Workspace is not ready (for example archived) the request returns `409 workspace_not_ready`; if more than one Workspace claims the directory it returns `409 workspace_ambiguous` and the client must pass `workspace_id`. Without a usable catalog the daemon keeps its previous behavior and creates an unowned session.

Session ownership is reported by `GET /catalog/sessions/{id}` (`organization.workspace_id`, `organization.project_id`); the session DTO itself is unchanged apart from the additive `last_prompt` preview used by terminal resume pickers. A Workspace-owned session whose `cwd` is inside the Workspace reports availability `ready`; only a `cwd` outside its Workspace reports `cwd_mismatch`. A new session without either `workspace_id` or `working_directory` receives its own `<session-store-root>/scratch/<session-id>` directory (normally `~/.zotigo/scratch/<session-id>`); persistent session storage is required. Its profile is resolved against that directory and global configuration, not the daemon's launch directory. Existing sessions and explicitly supplied directories are unchanged. The directory is persisted and returned as `working_directory`. This directory selection applies to both Zotigo and Codex sessions; Codex does not require `workspace_id`. An explicitly selected Workspace must still be ready.

`profile` is an optional profile name returned by `GET /config/profiles`. When it is omitted, zotigod resolves the project's current `default_profile` during session creation. The resolved profile is persisted and returned as `profile`, so worker restarts and offline session recovery keep using the profile selected for that session. An unknown explicit profile returns `400`. Legacy sessions without a stored profile continue to resolve the current project default when a worker starts.

Changing the project default later does not change new-format sessions. Use the profile endpoint below to change the profile selected for an existing session.

For Zotigo Sessions, `approval_policy` is optional and defaults to `auto`. Clients may also set `manual` (ask before every action above the safe level, without the classifier) or `bypass_permissions` for Full access. The value is persisted with the session and restored by replacement workers. Channel connections and conversations still accept only `auto` and `bypass_permissions`, so a `manual` session cannot be bound to a Channel.

Workers launched for the session use this directory as their process working directory and as the source for project config, skills, project instructions, tools, shell execution, and LSP state. Legacy sessions without a stored working directory fall back to the worker process current directory.

## Change a session profile

`PUT /sessions/{id}/profile` changes the profile used by subsequent model generations:

```json
{
  "profile": "gpt-5.6-sol-high"
}
```

A Channel-bound Session must be idle to switch its Zotigo profile. An active turn returns `409`; if a new turn wins the race at the worker, the pending change reports `profile_failed`. An applied change takes effect on subsequent turns on that Session, including turns started from IM.

Offline and not-yet-started sessions apply the change immediately and return `200` with `status: "applied"`. Live sessions accept a durable profile command and return `202` with `status: "pending"`:

```json
{
  "profile": "gpt-5.6-sol-high",
  "status": "pending",
  "command_id": "item_sess_8f0e12ab34cd56ef_8"
}
```

An offline session can still be owned by a worker or CLI process that survived a daemon restart. In that case profile changes return `409` with code `session_in_use`; zotigod does not modify metadata while that process holds the session lock.

Profile changes do not cancel an in-flight model stream, tool execution, or approval. The worker prepares the new provider and applies the latest pending profile before the next model generation. A pending approval and its eventual tool execution continue with the old profile. Multiple requests accepted before durable apply starts use last-request-wins semantics, including when the latest request fails validation or provider construction. Durable apply is the linearization point: a request received while a commit is active is processed after that commit. When no further generation is needed, the latest valid request is applied as the current runtime activity exits.

After preparing the complete runtime profile, the worker updates the session's durable `profile_name` and appends `profile_changed` immediately before applying the prepared runtime in memory. If either durable write fails, the worker keeps the old runtime profile and appends `profile_change_failed`. Invalidated configuration and requests superseded before this apply boundary also append `profile_change_failed`. API keys and provider-specific configuration never appear in commands or display items.

The stored session `profile_name` is the recovery source of truth. The display item is the completion marker for the durable profile command. If the worker stops after updating session metadata but before appending the marker, command replay completes the pending command; if it stops after appending the marker, the next worker starts directly from the stored profile.

If both marker append and metadata rollback fail, the worker treats the profile state as uncertain. It does not append `profile_change_failed`, exits while leaving the command pending, and lets the next worker replay reconcile the durable profile and completion marker. An offline retry for the already stored target profile similarly repairs a missing marker before returning success.

Starting or resuming a session validates its stored `profile_name` against the current effective configuration. If that profile was removed, startup returns `409` with code `profile_not_found` and does not launch a worker. Select an available profile with `PUT /sessions/{id}/profile` before retrying.

## Change a session approval policy

`PUT /sessions/{id}/approval-policy` changes how subsequent tool calls are approved:

```json
{
  "approval_policy": "bypass_permissions"
}
```

The accepted values are `manual`, `auto` and `bypass_permissions`. For Codex Sessions `manual` maps to Codex `untrusted`, `auto` to `on-request` and `bypass_permissions` to `never`. `bypass_permissions` skips tool safety classification and approval for the session, so clients should label it clearly as Full access.

Session responses report the policy selected by the client. A profile may make the effective runtime policy more restrictive—for example, `auto` may fall back to manual approval when its classifier is unavailable. Clients should therefore label `auto` as Auto or Default, not as approval-free operation.

The change is accepted only while the session is idle. An open turn, pending approval, or queued first message returns `409`. Offline and not-yet-started sessions apply the change immediately and return `200` with `status: "applied"`. A running worker receives a durable command and the API returns `202` with `status: "pending"` and a `command_id`.

The worker applies changes in a fail-safe order, ranking the policies `manual` < `auto` < `bypass_permissions`. A change to a lower policy updates the in-memory Agent before persisting it; a change to a higher policy updates the Agent only after persistence succeeds. It then appends an `approval_policy_changed` completion item. Command replay uses that item to distinguish an applied command from one interrupted by a worker crash. The stored session value is used when a replacement worker starts.

Persistence is ordered fail-safe by permission direction. Enabling Full access updates the list/index views before the authoritative session JSON; returning to Auto updates the authoritative JSON first. A crash can therefore make list views temporarily report a more permissive policy than the worker will use, but never a less permissive one. Retrying the same Auto selection repairs those derived views.

## Session liveness and recovery

Session history and session runtime are separate. The session store on disk can contain old sessions and display logs even when the current `zotigod` process has no worker running for them.

For a live registry session, `GET /sessions/{id}` prefers durable profile and approval-policy metadata. If the store is temporarily unavailable, it falls back to the live registry DTO rather than failing the whole read.

Read APIs do not start workers:

- `GET /sessions`
- `GET /sessions/{id}`
- `GET /sessions/{id}/items`

If a session exists only on disk, `GET /sessions` and `GET /sessions/{id}` return it as offline:

```json
{
  "id": "sess_8f0e12ab34cd56ef",
  "state": "offline",
  "live": false,
  "working_directory": "/Users/me/workspace/project",
  "approval_policy": "auto",
  "context_usage": {
    "tokens": 82416,
    "window": 512000,
    "status": "available",
    "source": "provider",
    "updated_at": "2026-01-02T03:04:05Z"
  },
  "created_at": "2026-01-02T03:04:05Z"
}
```

`context_usage.tokens` is context occupancy, never cumulative session usage. Codex reports its provider snapshot (`source: "provider"`). Native sessions use the last valid API input plus a local estimate of retained assistant output and subsequent user/tool messages (`source: "provider_estimate"`); a request fingerprint validates the history prefix and model configuration. After history replacement/compaction, a model change, or when legacy usage has no fingerprint, native sessions fall back to a local estimate (`source: "estimate"`). Dormant sessions reuse the last worker's static prompt estimate; the worker revalidates system/tool definitions before its next request. `updated_at` identifies the last measurement's time. A session with no context has `{"status":"unavailable"}`; clients must not infer zero usage. Clients may ignore the additive source field, but should distinguish estimates and show over-limit token counts honestly.

For an idle native session, sending the bare text `/compact` (or `/compress`) through the normal message endpoint performs manual compaction without forwarding the command to the model. It bypasses the automatic token threshold, persists the rewritten history, and reports either a `context_compacted` event or a message explaining that the history cannot be reduced further. Commands with attachments/skills or channel provenance remain ordinary prompts. During an active turn manual compaction is rejected; wait for the turn to finish or stop it first. The normal client message ID deduplication applies.

Native automatic and manual compaction summarize the older history with the active profile's LLM, without tools. Switching profiles also switches the summarizer. Summary requests honor cancellation and have a five-minute upper bound. While any native compaction is running, immediate steering is rejected with `active_turn` before admission; it is not persisted as accepted input. Stop remains available to cancel the summary. A provider error, interrupted stream, truncated output, or empty summary fails compaction without replacing the original model history; it does not silently substitute a local template. Automatic compaction errors fail the current turn instead of continuing with an over-budget request. A successful `context_compacted` marker is emitted only after the smaller history has been persisted. Summary generations are recorded as `compactor` in configured observability traces.

`GET /sessions` is an index-backed catalog read: it does not load each session snapshot or display log. Live `working` and `active_tool` values come from the in-memory runtime registry; `active_tool` is cleared once that tool's result is persisted, while `working` stays set until the turn ends. Clients that need history-derived context usage or other detail for the selected session should use `GET /sessions/{id}`.

Session list/detail responses include `read_state`: `{ "version": 2, "read_version": 1, "completed_sequence": 42, "unread": true }`.
This state is shared across clients and persists in the daemon catalog. A completed,
failed, or interrupted top-level turn advances the version; streaming chunks and
metadata changes do not. `completed_sequence` identifies the last terminal display
record so a client can wait for that content to load before acknowledging it.

`PUT /sessions/{id}/read-state` accepts exactly one of `{ "read_version": 2 }`
(acknowledge an observed version) or `{ "unread": true }` (manual unread).
It returns the current read state in the usual envelope. Acknowledgements never
move backwards or clear a newer version. Manual unread always advances the version,
including when already unread, to invalidate other clients' pending acknowledgements.
These operations do not change session activity/order.
Clients refresh this state through the existing session-list polling; no SSE
subscription is required. Schema migration 14 initializes existing indexed history
as read and does not import browser-local unread flags. New completions are tracked
even with no client connected. Downgrading to schema 13 discards shared read state
but preserves session history.

Desktop may request an on-demand best-effort refresh of externally changed Codex histories with `GET /sessions?sync_codex=true` or the catalog projection `GET /catalog/sessions?sync_codex=true`. The daemon reads the saved Codex conversation IDs, merges completed turns into each session display log, and returns the normal session list. A refresh failure does not hide the list; the response `data` includes a `diagnostics` array such as:

```json
{
  "sessions": [],
  "diagnostics": [
    {
      "session_id": "sess_8f0e12ab34cd56ef",
      "code": "codex_history_sync_failed",
      "message": "Codex history refresh failed"
    }
  ]
}
```

Successful checks are throttled briefly. Failed checks are not throttled, so a later request can retry. The daemon never starts a session worker to perform this refresh. Read-only history refresh is allowed while a Codex thread has an external active writer and while the Zotigo runtime is active; only Zotigo's isolated per-session history-sync lock or a concurrent display-log append can defer the commit, in which case the response contains a retryable per-session diagnostic instead of reporting false success. If `thread/items/list` is not supported, zotigod falls back to `thread/turns/list` with full items and atomically imports only completed turn boundaries. Failures use `codex_history_sync_failed`, or `codex_history_api_unsupported` when neither history API is available, and do not change the existing session state or backend checkpoint.

`live: false` means desktop may render history but should not show turn-scoped controls as usable. Sending a new message or explicitly starting the session can make it live again. Stored-only sessions are never reported as `running`; `running` means the current daemon has accepted a worker connection for that session.

`POST /sessions/{id}/start` is an explicit runtime resume/pre-warm operation. It loads a stored session into the daemon registry when needed, launches a worker, and waits for that worker to connect. It does not append a user message.

`POST /sessions/{id}/messages` also resumes an offline session before accepting the message. Desktop's normal chat flow can call `messages` directly instead of calling `start` first. While a prior turn is stopping, an accepted message gets `202`, remains durable and replayable, and starts after the worker's turn-done barrier; its command cursor is not advanced before `turn_started`.

Worker lifetime is independent of Desktop lifetime. Runtime adapters declare an idle policy: Codex workers are released shortly after a completed turn so the same Codex thread can be opened by another app-server process, while native Zotigo workers remain warm for five minutes before release. A newer durable command cancels a pending idle release. The next message relaunches the worker and restores the stored runtime state or Codex thread binding.

When Codex explicitly rejects `thread/resume` because the thread is closing,
the worker briefly retries that RPC before accepting input. If the thread
is still closing, startup returns HTTP 409 with code `runtime_closing`.
The next start or message can retry the same session. This is distinct from
an active writer in another application and does not trigger a steering request.

The Codex UDS app-server is lease-managed with its workers. With zotigod's current `StopWhenIdle` host policy enabled, the last released lease also stops the app-server so its thread writer locks are immediately available to Codex App. The policy is an internal host option and can be disabled later if keeping the app-server warm is more important than immediate cross-application handoff.

Codex uses a short 250 ms idle grace period so a `start` immediately followed by `messages` can reuse the same worker. If another Codex app-server process already owns the thread writer lock, start or message returns `409` with code `runtime_occupied`. This failure is retryable: after the other application releases the thread, the next start or message attempts resume again.

Pause, steering, and approval decisions do not auto-resume offline sessions because they refer to a currently running turn or a live pending approval. For a stored-only session they return `409` with `code: "session_not_live"`.

## Read session display items

`GET /sessions/{id}/items` returns a paginated, read-only display log for a session. This log is a persistent read model for CLI and desktop replay; it is not `AgentSnapshot.History`, and desktop clients must not read `.zotigo/sessions` directly.

Clients may send `X-Zotigo-Runtime-Updates: true` on `/items` and `/events` to
receive two additional durable native-agent item types. Without this header,
these items are omitted, preserving compatibility with older clients:

- `model_usage_updated`: `context_usage` uses the same calibrated occupancy
  estimate as native compression. It is updated before a request (including
  newly added tool/user content) and after a completed model call. Optional
  `turn.usage` is a **cumulative snapshot for that turn**, including completed
  calls before a later failure, cancellation or timeout. Do not add snapshots
  together or add them to terminal `turn.usage`; use the latest snapshot for
  each turn. The history WAL remains the recovery source for agent state.
- `request_retry`: `retry.attempt` is the upcoming retry number (1 or 2) and
  `retry.delay_ms` is the planned backoff. This records a transient failure,
  not a failed turn. It does not guarantee the retry executed: cancellation
  or the original deadline can end the wait.

  Each retry lifecycle now also carries a stable `retry.request_id` for one
  model invocation and `retry.status`: `waiting` (backoff), `retrying` (request
  dispatched), `recovered` (output resumed), `failed` (retry policy ended),
  `canceled` (caller canceled/deadline), or `context_recovery` (request retry
  ended and the agent handed the failure to context compaction recovery).
  `context_recovery` ends that request's retry indicator; it does not promise
  that compaction or the subsequent model request succeeds.
  Clients should fold records with the
  same request ID into one row, preserving its first position and replacing
  its status with the newest record. Different model invocations must not be
  merged. Final errors still use the existing error/turn-failed events; these
  retain the diagnostic details. Older records without ID/status retain their
  original meaning. If a worker exits before a retry terminal update, the
  enclosing turn terminal event ends any outstanding retry indicator.

Native adapters share a maximum of two retries for transient HTTP/network or
structured SSE errors **before any model output is published**. Backoff uses
exponential delay with jitter and honors `Retry-After`; a server-requested wait
over one minute ends the request rather than retrying early. SDK retries are
disabled to prevent nested retry budgets. Once text, reasoning, a tool call or
finish has been published, the request is not replayed automatically. Permanent
errors and caller cancellation/deadlines are not retried. Calls that fail without
returning usage remain unknown; recorded usage is not a billing guarantee.

During an active native turn, session detail reads use the newest compatible
progress record rather than the previous turn's full snapshot. Clients can also
apply live `context_usage` updates directly. Model/profile changes and a new
turn invalidate older progress; idle sessions continue to use their saved
history. Codex's external runtime keeps its existing retry and usage behavior.

Codex `fileChange` records use `apply_patch` as a backwards-compatible display tool name, not as an executable Zotigo core method. The durable tool result keeps `json.changes` entries with `path`, `kind`, and `diff`. The public tool-call arguments expose only scalar `files` and `change_count` summary fields, avoiding JavaScript object coercion such as `[object Object]`; richer clients should build file-level diff views from the structured tool result.

The current file-store implementation reads the per-session append log before applying pagination, so `limit` bounds the HTTP response size but is not yet a tail-read optimization for very long sessions. A future store-level query can optimize this without changing the public API.

Query parameters:

- `limit`: number of items to return. Defaults to the most recent `50`, maximum `200`.
- `after`: return items with `sequence` greater than this cursor.
- `before`: return items with `sequence` lower than this cursor.

Assistant items and streaming deltas may carry `before_input_id`. Render that
output before the input identified by this field, preserving output order. This boundary
is persisted on completed items, so reconnects and other clients use the same
ordering. `sequence` remains the storage/pagination cursor. If the referenced
input is outside the loaded page (or absent), preserve sequence order; older
items without this field also retain sequence order.

`after` and `before` are mutually exclusive. Responses are always ordered by `sequence` ascending, including the default recent page.

Response data:

```json
{
  "items": [
    {
      "id": "item_sess_8f0e12ab34cd56ef_1",
      "sequence": 1,
      "type": "user_message",
      "role": "user",
      "content": [
        { "type": "text", "text": "hello" },
        {
          "type": "image",
          "image": {
            "media_type": "image/png",
            "size_bytes": 1024,
            "width": 640,
            "height": 480,
            "url": "/sessions/sess_8f0e12ab34cd56ef/images/0123456789abcdef0123456789abcdef.png"
          }
        }
      ],
      "created_at": "2026-01-02T03:04:05Z"
    },
    {
      "id": "item_sess_8f0e12ab34cd56ef_2",
      "sequence": 2,
      "type": "assistant_message",
      "role": "assistant",
      "content": [
        {
          "type": "tool_call",
          "tool_call": {
            "id": "call_123",
            "name": "shell",
            "arguments": "{\"command\":\"git status\"}"
          }
        },
        {
          "type": "tool_result",
          "tool_result": {
            "tool_call_id": "call_123",
            "tool_name": "shell",
            "result_type": "execution-denied",
            "reason": "User denied",
            "is_error": true
          }
        }
      ],
      "created_at": "2026-01-02T03:04:06Z"
    },
    {
      "id": "item_sess_8f0e12ab34cd56ef_3",
      "sequence": 3,
      "type": "turn_completed",
      "turn": {
        "id": "turn_123",
        "status": "completed",
        "provider_finish_reason": "stop",
        "last_agent_message": "done",
        "duration_ms": 1200,
        "usage": {
          "input_tokens": 700,
          "output_tokens": 50,
          "total_tokens": 1000,
          "cache_read_input_tokens": 250
        }
      },
      "created_at": "2026-01-02T03:04:06Z"
    }
  ],
  "next_cursor": "",
  "prev_cursor": "",
  "has_more": false
}
```

Terminal turn items expose provider-reported current-turn `usage` when it is available. The field is omitted when the runtime did not report usage; clients must not interpret an omitted field as zero tokens.

Current item types include:

- `user_message`
- `steering_message`
- `session_command`
- `assistant_message`
- `error`
- `turn_started`
- `turn_paused`
- `turn_completed`
- `turn_failed`
- `turn_interrupted`
- `approval_request`
- `approval_decision`
- `context_compacted`
- `profile_changed`
- `profile_change_failed`
- `approval_policy_changed`

New `turn_started` items may include a `turn.runtime` object with `agent`, `profile_name`, `model`, and `reasoning_effort`. These values record the runtime selected for that turn and remain stable if Workspace or Channel defaults later change. Clients must accept older turn items without this object.

`context_compacted` marks the durable point where the runtime replaced older model history with a summary. Display history remains intact. New markers include the measured before/after values; clients must also accept older markers without `context_compaction`:

```json
{
  "type": "context_compacted",
  "context_compaction": {
    "original_tokens": 183421,
    "compressed_tokens": 91736,
    "messages_before": 108,
    "messages_after": 19
  }
}
```

Profile result items expose the command correlation and transition without provider credentials:

```json
{
  "id": "item_sess_8f0e12ab34cd56ef_9",
  "sequence": 9,
  "type": "profile_changed",
  "profile": {
    "command_id": "item_sess_8f0e12ab34cd56ef_8",
    "from": "gpt-5.6-terra-low",
    "to": "gpt-5.6-sol-high"
  },
  "created_at": "2026-01-02T03:04:12Z"
}
```

`profile_change_failed` uses the same `profile` object and includes a public `error` string.

`turn_paused` with `reason: "need_approval"` is not a completed turn. Desktop should use explicit turn lifecycle items instead of inferring turn completion from runtime state.

`approval_request` and `approval_decision` are display-log items, not command messages. Desktop clients render approval UI from these items, but submit the user's decision through the public approval endpoint below.

`steering_message` is a user-visible correction sent while a turn is already running. The worker writes it only when the correction is applied, after the current provider response and any interrupted tool results, and before the next provider response.

Channel-originated `user_message` items include `command.request_context` with the provider, connection, containing external conversation ID, optional external root-message ID, optional external thread ID, external message ID, and host-resolved actor (`id`, optional `display_name`, and `role`). This is the same immutable context supplied separately to the main Agent as a contextual user message and to the safety classifier as trusted request context. The daemon derives the role from `owner_sender_ids`; user-authored claims never alter it. Ordinary Desktop/Web inputs omit this object; when one follows a Channel turn, the Agent inserts an explicit context-clear marker so the previous external actor does not carry into the local request. Clients may use the durable object as a compact origin label while rendering the message body unchanged.

`session_command` records durable control requests such as pause. It is a command request, not proof that the worker already applied the command. Lifecycle confirmation still comes from explicit turn items such as `turn_interrupted`.

Message content parts are zotigod display DTOs, not runtime protocol structs. Current part types include `text`, `reasoning`, `image`, `tool_call`, and `tool_result`. For structured parts such as `tool_call` and `tool_result`, desktop clients should use the structured `tool_call` and `tool_result` objects for rendering, state, filtering, and details. `text` is reserved for actual text content parts. Complete `tool_call` and `tool_result` parts are persisted as soon as their runtime events finish, rather than waiting for the whole turn. A single model turn may therefore produce multiple ordered `assistant_message` items. Text and reasoning are persisted once per completed content block instead of creating one durable item per token.

Completed Codex `imageGeneration` items and image-bearing dynamic/MCP tool results are copied into the session image store. Their display items contain a stable session image URL plus `media_type`, dimensions, and byte size; inline Base64/data URLs are not retained in the display WAL. The same media reference is returned by live events and `/sessions/{id}/items`, including after a daemon restart or Codex history synchronization.

Historical `spawn` results may contain `tool_result.metadata.subagent` with
the complete public child history. Older `assistant_message` items reference
that call through `subagent.tool_call_id`. Render them in the child transcript.
For new turns, see [multi-round subagents](#multi-round-subagents).

A display-only Codex activity carries the optional boolean `codex_activity: true` on its `tool_call`. The client can render the activity summary and matching JSON result without inferring tool semantics from a name prefix. These activities have no execution journal entry.

Immediately before invoking a registered tool, the worker appends an internal `tool_execution_started` journal item containing `turn_id`, `tool_call_id`, and `tool_name`. The worker waits until the corresponding complete `tool_call` is durable, then persists this marker, and only then invokes the tool. A durable `tool_result` completes that execution for recovery purposes. Internal journal items are intentionally filtered before `/items` pagination and are not sent as public SSE `item` events, so existing Desktop item parsers remain compatible. Once a new worker has written this journal type, downgrading that session to an older zotigod is not supported: an older daemon may expose the unknown item to clients. Display-log format upgrades are forward-only unless a release states otherwise.

If a worker stops after `tool_execution_started` but before a matching durable result, the replacement worker treats the outcome as unknown. When a paused snapshot ends with the corresponding assistant tool-call batch, it appends matching synthetic error tool results; otherwise it appends an internal user-role reminder. Both forms tell the model that the operation may have produced side effects and must not be repeated automatically. The worker clears stale pending actions and does not replay the call. Repeated restarts do not duplicate the same turn-scoped reminder.

This execution barrier covers worker-process failures and control-channel disconnects. The current append-only file store does not call `fsync` for each display item, so it does not claim exactly-once recovery across an OS crash, power loss, or storage failure. Tools that need that stronger guarantee still require their own idempotency key or externally queryable operation ID.

Old sessions that do not have a per-session display log return an empty item list. zotigo may later add an explicit best-effort migration path, but this endpoint does not reconstruct display history from runtime `AgentSnapshot.History`.

Status codes:

- `200`: items returned. A known session with no display log returns an empty `items` array.
- `400`: invalid pagination parameters.
- `404`: session not found.
- `405`: method not allowed.

## Stream session display events

`GET /sessions/{id}/events` is a raw Server-Sent Events stream carrying durable display items plus best-effort live text and reasoning deltas. The display log returned by `/items` remains the recovery source of truth. Desktop must retain its durable sequence cursor and may use `/items` for explicit history pagination or recovery.

Each persisted item is sent with its durable sequence as the SSE event ID and the same public item DTO used inside the `/items` response:

```text
id: 42
event: item
data: {"id":"item_sess_8f0e12ab34cd56ef_42","sequence":42,"type":"assistant_message","role":"assistant","content":[{"type":"tool_call","tool_call":{"id":"call_123","name":"shell","arguments":"{\"command\":\"git status\"}"}}],"created_at":"2026-01-02T03:04:06Z"}

```

While a parent or subagent text or reasoning block is being generated, the worker may also send volatile `delta` events:

```text
event: delta
data: {"item_id":"item_550e8400-e29b-41d4-a716-446655440000","role":"assistant","part_type":"reasoning","delta":"Checking the repository"}

```

Historical subagent deltas reference the original `spawn` tool call through `subagent.tool_call_id`.

All deltas for one block use the same worker-generated UUID. When the block finishes, its complete durable `assistant_message` uses that UUID as its item ID and receives the next durable sequence. Desktop should append deltas to a temporary block keyed by `item_id`, then replace that block with the durable `item` event carrying the same ID.

Delta events intentionally have no SSE `id` and never advance `Last-Event-ID`: they are not persisted or included in `/items`. The daemon retains unfinished text/reasoning prefixes in memory (including subagent blocks) and replays them on each new subscription before sending later deltas. Snapshot capture and subscription registration are atomic. Completed blocks are removed from this cache; idle/disconnected workers release their remaining previews. Tool-progress previews remain live-only. They may be dropped if a worker, daemon, connection, or slow client fails. On reconnect, Desktop should discard unresolved temporary blocks and rebuild from durable items and the replayed unfinished prefixes. It should also ignore a late delta whose `item_id` is already durable.

Reconnect semantics:

- `?after=42` replays durable items whose `sequence` is greater than `42`, then continues streaming new items.
- If `after` is omitted, a valid `Last-Event-ID` header is used instead.
- If both are present, the `after` query parameter takes precedence.
- If neither is present, the stream replays the complete durable display log.
- Items are emitted in ascending sequence order. Clients should still dedupe by sequence so reconnects remain idempotent.

Durable-item notifications contain no display payload; they only wake active SSE handlers to read the durable log. Workers enqueue those wake requests through a bounded, coalescing sender, and zotigod also performs low-frequency durable catch-up, so a lost wake delays an item briefly but cannot permanently omit it.

Volatile deltas travel from the worker over its existing internal control WebSocket and are fanned out directly to active SSE subscribers. Their bounded queues never block model generation; overload may drop preview data, while the complete durable block still repairs the UI. Comment-only heartbeat frames keep idle connections alive and do not advance the event cursor.

Unlike ordinary JSON endpoints, a successful SSE response is not wrapped in the `{ "code", "data" }` envelope. Validation failures before streaming use the normal structured error response.

Status codes:

- `200`: event stream opened for a known session, including sessions whose log is currently empty.
- `400`: invalid `after` or `Last-Event-ID` cursor.
- `404`: session not found.
- `405`: method not allowed.

## Session titles

The daemon names sessions itself; clients do not need to. When input is
accepted into a session that has no title yet (sent directly or from the
queue, by a client, channel, schedule or session tool), it generates one from
the session's opening message. After the session's first successfully
completed turn it generates the final title from that turn's prompt and
answer. Turns imported from Codex are named when they are synchronized. Each
step runs once, in the background, with up to two retries; a failure never
affects the session. A session has at most one naming job at a time, so its
steps are written in order.

A title set through `PUT /sessions/{id}/title`, by a channel, fork, schedule
or session tool is explicit: automatic naming never replaces it. The write is
conditional, so a rename that lands while a title is being generated wins.
The one exception is the exact title `New session` sent without
`"explicit": true`, which older Desktop builds write as a placeholder when
they create a session: it is only stored when the session has no title, and
stays replaceable. A client renaming a session sends
`{"title": "...", "explicit": true}` so that any text, including
`New session`, is stored as given. A client that generated a title for a
daemon it believed does not name sessions sends `"suggested": true`; this
daemon stores nothing and returns the session unchanged, so a client that
checked before an upgrade can never turn its suggestion into a permanent
explicit title. Older daemons ignore both fields.

Titles are generated with `title_profile`, or the default profile when it is
unset, read from the host's global configuration only: a project's
configuration cannot change where session content is sent (see the
configuration guide). Codex threads also receive the current title through
`thread/name/set`, best effort.

## Generate a conversation title suggestion

`POST /sessions/{id}/title-suggestion` generates a short title from the first successfully completed turn. The request has no body. Zotigod reads the first `user_message` associated with that turn and the last visible `assistant_message` before its `turn_completed` marker from the durable display log. Failed and interrupted turns are skipped.

Response data:

```json
{
  "title": "修复 DeepSeek Safety 配置"
}
```

Automatic naming (above) makes calling this endpoint unnecessary; it remains
for older clients and an explicit "regenerate" action. It uses the same
profile as automatic naming (`title_profile` or the default profile, from
the global configuration only) for a separate, tool-free provider request with low reasoning effort. It does not call the main Agent or append anything to `Agent.History`, `AgentSnapshot`, or the display log. It also does not start a worker, so a stored completed session can generate a suggestion while remaining offline.

Only text content from the selected successfully completed turn is used. Reasoning, tool calls, tool results, steering, later turns, and dynamic user context are excluded. For an image-only prompt, the final assistant text may provide the title source.

Status codes:

- `200`: title suggestion generated.
- `404`: session not found.
- `405`: method not allowed.
- `409`: no turn has completed successfully, or the first successfully completed turn has no usable text.
- `500`: session, display log, or effective configuration could not be read.
- `502`: provider construction, streaming, or output validation failed.
- `504`: title generation exceeded 15 seconds.

## Submit, pause, and steering

Desktop can submit user input, request a running session to pause the current turn, or explicitly add steering text for the worker to apply at the next provider interruption point. zotigod makes sure a worker is online before accepting these requests. Messages, pauses, and steering are durable commands.

zotigod first ensures that the session worker owner is online, then sends one input-admission request to that owner. The owner chooses message or steering and durably records the accepted command before acknowledging the HTTP request. After a command is recorded, the command log is the recovery source of truth; workers replay both message and steering commands after reconnecting.

Starting a session launches an internal worker process from the current `zotigod` executable (or, for an embedded service, from the host `zotigo`/`zotigo-acp` executable through its hidden `__zotigod-worker` entrypoint). The worker connects back over WebSocket; connecting a `starting` session transitions it to `running`. If zotigod launched a worker but it does not connect before the startup timeout, the session is marked `failed` and the start or message request returns `503`.

Worker launch belongs to the daemon rather than to the HTTP request that first triggered it. If that request is canceled, the shared launch continues and a later request can observe the same `starting` session. A daemon-owned startup timeout still marks the session `failed` even when no request remains waiting.

Each worker constructs the configured observability backend once from the effective project configuration. The main Agent and classifiers created by later profile changes reuse that observer, so one session keeps a consistent trace lineage across model changes. Without configured credentials the shared observer is a no-op.

Native worker startup also acquires the same per-session file lock used by the CLI session manager. If another CLI, daemon worker, or local process already owns that session lock, the worker exits instead of reusing the session concurrently. Codex workers retain this runtime session lock and also respect the app-server thread writer lease; read-only Codex history refresh uses a separate history-sync lock. Native workers store a per-session command cursor under `.zotigo/sessions`; cursor writes are atomic renames. Codex workers recover their applied sequence from durable display lifecycle markers. In both runtimes, pending accepted commands are replayed rather than skipped after restart.

Workers attach a live control channel by dialing:

`GET /internal/workers/connect?session_id={id}`

This is a WebSocket endpoint. zotigod keeps one active worker connection per session ID, so multiple sessions can run concurrently on independent worker processes. Reconnecting the same session replaces the old connection. Connecting a `starting` session transitions it to `running`; `running` and `pausing` or `paused` sessions may reconnect. `pausing` means the previous turn is still stopping and remains `working: true`; it becomes `running` and idle only after the worker reports the runtime stopped. `created`, `ended`, and `failed` sessions are rejected. A worker WebSocket disconnect only removes that live connection; it does not by itself end the session.

zotigod sends WebSocket ping frames to workers and expects pong responses. A worker connection that stops responding is closed and unregistered, so later public commands can relaunch or reconnect a worker instead of writing to a stale socket. When a worker reports session finish, zotigod closes and unregisters the live worker connection immediately.

Workers also send WebSocket ping frames to zotigod and require pong responses. If the worker cannot write a ping or does not receive a pong before its read deadline, it closes the WebSocket, cancels any active turn, and exits. Workers do not continue tool or model execution after the control channel is lost. If a display-log turn is active, the worker appends `turn_interrupted` with reason `control_channel_closed` before closing. This prevents a desktop user from seeing a disconnected session while tools keep running in the background.

Worker command delivery is split into a WebSocket reader and a durable-log consumer. The reader handles ping/pong traffic, decodes command notifications, and enqueues them into a bounded in-process buffer. A notification only wakes the consumer; the consumer fetches commands from the durable log at its saved offset and applies them in sequence order. This prevents concurrent HTTP handlers from changing execution order through WebSocket scheduling. The buffer is intentionally bounded at 32 items; if it fills, the worker treats itself as unhealthy and exits instead of staying connected but not applying control commands.

After a durable message has produced `turn_started`, workers send an explicit `working` lifecycle notification. Ordinary output wakes and deltas do not guess lifecycle transitions. Failure to deliver this advisory notification never cancels an already-durable turn.

If the daemon process restarts, old workers are not treated as still live. Stored sessions are returned as `offline` until `POST /sessions/{id}/start` or `POST /sessions/{id}/messages` starts a new worker. Worker crash recovery is intentionally limited in this version. Final runtime states such as `ended` or `failed` are not persisted across daemon restarts; after restart, stored-only sessions are reported as `offline` and can be continued by starting a new worker. Once a worker accepts a message command and starts a turn, the command cursor may be advanced before that turn completes. If the worker process crashes mid-turn, zotigod does not currently reconstruct and resume that in-flight turn. When a new bundled worker starts and finds an old open display-log turn, it appends `turn_interrupted` with reason `worker_restarted` before accepting new control commands.

Server-to-worker command frame:

```json
{
  "type": "command",
  "command": {
    "id": "item_sess_8f0e12ab34cd56ef_4",
    "sequence": 4,
    "type": "pause",
    "pause": {
      "turn_id": "turn_123",
      "reason": "user_pause"
    },
    "created_at": "2026-01-02T03:04:07Z"
  }
}
```

Submit a user message:

`POST /sessions/{id}/messages`

Text-only payloads remain supported:

```json
{
  "text": "Build the desktop runtime."
}
```

To explicitly enable one or more discovered Agent Skills for this turn, pass their names. The daemon resolves them against the Session's saved working directory and persists the normalized, deduplicated selection with the command:

```json
{
  "text": "Review this change.",
  "skills": ["review-taste"]
}
```

Clients cannot submit Skill paths. Unknown, disabled, or invalid Skills return `400`; omitting `skills` or sending an empty list preserves the existing message behavior.

Messages may also include image input:

```json
{
  "text": "What is shown in this image?",
  "images": [
    {
      "mime_type": "image/png",
      "data_base64": "..."
    }
  ]
}
```

`text` is optional when `images` is non-empty. Requests must include at least one non-empty text value or one image. `images` is optional. The first image-input version only accepts `image/png`, `image/jpeg`, and `image/webp`. A request may include at most 5 images; each decoded image is capped at 5 MiB, total decoded image bytes are capped at 20 MiB, and the JSON request body is capped at 28 MiB. Invalid base64, unsupported MIME types, and images whose decoded bytes do not match their declared MIME type return `400`. PNG and JPEG validation decodes image config; WebP validation is limited to basic RIFF/WebP header sniffing in this first version. Oversized request bodies return `413`.

Accepted messages append one durable `user_message` display item with a `command` payload of `type: "message"`. Workers consume that same item as the command source of truth; UI clients render it as the visible user message. This keeps the visible transcript and executable command atomic.

For image messages, the live worker command includes the image payload so the runtime receives real `image` content parts. The display log and public `/sessions/{id}/items` response do not persist or return full image base64. Image bytes are stored separately as per-session blobs for command replay, and public responses only include metadata such as `mime_type`, `size_bytes`, `width`, `height`, and an image read `url` when available.

Historical image bytes are read through a separate public endpoint:

`GET /sessions/{id}/images/{name}`

The `{name}` value is the random image name returned in `/items` image URLs. This endpoint does not wrap the response in JSON; it returns the original image bytes with `Content-Type` set to `image/png`, `image/jpeg`, or `image/webp`. The image must be recorded in zotigod's session image index when the message is accepted. Missing sessions, unknown image names, unreferenced blob files, and deleted blobs return `404`. This keeps `/items` small and prevents base64 image payloads from becoming part of the transcript API.

`POST /sessions/{id}/messages` is the normal start-or-steer input endpoint. It starts or resumes the session when needed, then atomically derives the command type inside the session worker owner that also owns the live runtime. Native workers make the admission decision under the agent state lock. Codex workers make one `turn/start` call and use app-server's start-or-steer admission result. If there is no active turn, zotigod records one `message` command. If a turn is active, including while paused for approval or while pausing, zotigod records one `steering` command tied to that turn. The endpoint no longer returns `active_turn` merely because a turn is open. A pending message that has not yet started still returns `command_pending`; this endpoint does not model a queue.

Clients that retry a submission may include `client_message_id`. Reusing the same ID with the same input returns the original command response without appending or dispatching another command. Reusing it for different input returns `409 command_id_conflict`.

Response data:

```json
{
  "id": "item_sess_8f0e12ab34cd56ef_4",
  "sequence": 4,
  "type": "message",
  "text": "Build the desktop runtime.",
  "images": [
    {
      "mime_type": "image/png",
      "size_bytes": 1024,
      "width": 640,
      "height": 480,
      "url": "/sessions/sess_8f0e12ab34cd56ef/images/0123456789abcdef0123456789abcdef.png"
    }
  ],
  "created_at": "2026-01-02T03:04:07Z"
}
```

Pause current turn:

`POST /sessions/{id}/pause`

Optional request body:

```json
{
  "turn_id": "turn_123"
}
```

If `turn_id` is omitted, zotigod uses the last open display-log turn. A pause request without an open turn is rejected. When `turn_id` is present, it must match the open turn. An accepted pause request appends `session_command` with `type: "pause"` and `reason: "user_pause"`. It does not mark the session `ended`; the bundled worker applies the command and confirms the lifecycle by appending `turn_interrupted`.

Response data:

```json
{
  "id": "item_sess_8f0e12ab34cd56ef_4",
  "sequence": 4,
  "type": "pause",
  "turn_id": "turn_123",
  "reason": "user_pause",
  "created_at": "2026-01-02T03:04:07Z"
}
```

Submit steering input:

`POST /sessions/{id}/steering`

```json
{
  "text": "Use the smaller fix and avoid changing the parser.",
  "images": [
    {
      "mime_type": "image/png",
      "data_base64": "..."
    }
  ],
  "expected_turn_id": "turn_123"
}
```

`text` and `images` follow the same input rules as `POST /messages`: either field may be omitted, but at least one must be present. Steering images use the same limits and accepted MIME types as normal message images. Public responses and display items only include image metadata and image read URLs; worker commands hydrate the original image bytes.

`expected_turn_id` is optional. When present, it must match the currently open display-log turn or the request returns `409 turn_mismatch`. The legacy `turn_id` field remains accepted as the same precondition for compatibility. When both are supplied, they must match. When neither is supplied, zotigod uses the currently open turn. Steering without an open turn returns structured `409 no_active_turn`. An open turn remains steerable while paused for approval or while pausing. Explicit steering also accepts `client_message_id` with the same idempotency semantics as `/messages`.

Response data:

```json
{
  "id": "cmd_8f0e12ab34cd56ef",
  "sequence": 5,
  "type": "steering",
  "turn_id": "turn_123",
  "text": "Use the smaller fix and avoid changing the parser.",
  "images": [
    {
      "mime_type": "image/png",
      "size_bytes": 1024,
      "width": 640,
      "height": 480,
      "url": "/sessions/sess_8f0e12ab34cd56ef/images/abcdef0123456789abcdef0123456789.png"
    }
  ],
  "created_at": "2026-01-02T03:04:08Z"
}
```

Workers poll durable commands with a display-log cursor. Pending steering is stored as an internal `session_command`; once applied, the worker appends the visible `steering_message` with the same command ID. Applied steering display items are not replayed as commands. `after` is a sequence cursor kept for compatibility; workers should prefer the byte `offset` cursor because it avoids re-reading the full display log on long sessions.

Queueing is intentionally separate from steering. A future queue feature should use its own durable model and API for input that runs after the current turn; ordinary `/messages` input while a turn is open remains start-or-steer.

`GET /internal/sessions/{id}/commands?after=0&limit=200`

or:

`GET /internal/sessions/{id}/commands?offset=0&limit=200`

Raw response:

```json
{
  "commands": [
    {
      "id": "item_sess_8f0e12ab34cd56ef_4",
      "sequence": 4,
      "type": "message",
      "message": {
        "text": "Build the desktop runtime."
      },
      "created_at": "2026-01-02T03:04:07Z"
    },
    {
      "id": "item_sess_8f0e12ab34cd56ef_5",
      "sequence": 5,
      "type": "pause",
      "pause": {
        "turn_id": "turn_123",
        "reason": "user_pause"
      },
      "created_at": "2026-01-02T03:04:08Z"
    },
    {
      "id": "item_sess_8f0e12ab34cd56ef_8",
      "sequence": 8,
      "type": "profile",
      "profile": {
        "name": "gpt-5.6-sol-high"
      },
      "created_at": "2026-01-02T03:04:11Z"
    }
  ],
  "next_cursor": "8",
  "next_offset": 8123
}
```

`next_offset` is the next display-log byte offset after the complete lines that were scanned. Workers persist both `next_offset` and the highest command sequence they have applied, so replay can skip already-applied commands while still advancing through the append-only log. If the log ends with a partial line, the offset cursor stops at the last complete line and the partial line is ignored until it is completed or truncated by a later append.

Profile commands are complete only after the worker records either `profile_changed` or `profile_change_failed`. The worker does not advance the durable command cursor past an in-progress or uncertain profile command, and it does not execute later commands until that result is known. This keeps replay ordered when profile metadata and its display-log completion marker cannot be committed consistently.

The worker runtime owns steering coalescing. Multiple corrections received before the next provider request are merged into one normal `role=user` message. The current provider stream finishes first; tool calls that have not started are recorded as interrupted, and running tools are canceled when possible. The worker then persists each applied `steering_message` and starts the next provider request. Stale steering for a completed or different turn is ignored.

After applying a pause command, the bundled worker writes `turn_interrupted` directly to the display log. The internal endpoint below exists for worker implementations that report lifecycle confirmation over HTTP. `turn_id` is required and must match the current open display-log turn.

`POST /internal/sessions/{id}/turn/interrupted`

```json
{
  "turn_id": "turn_123",
  "reason": "user_pause",
  "duration_ms": 1200
}
```

Response data:

```json
{
  "id": "item_sess_8f0e12ab34cd56ef_7",
  "sequence": 7,
  "type": "turn_interrupted",
  "turn": {
    "id": "turn_123",
    "status": "interrupted",
    "reason": "user_pause",
    "duration_ms": 1200
  },
  "created_at": "2026-01-02T03:04:10Z"
}
```

Status codes:

- `202`: pause or live profile command accepted.
- `201`: message or steering command created, or worker lifecycle confirmation appended.
- `200`: internal command list returned, or an offline/created profile change applied.
- `400`: invalid request body, invalid image input, missing `turn_id`, empty steering text, unknown profile, or invalid command query.
- `413`: message or steering request body exceeds the public API size limit.
- `404`: session not found.
- `409`: command submitted in an incompatible state, a reused client message ID has different input, or an explicit steering precondition mismatches. Stable state codes include `runtime_occupied`, `runtime_closing`, `turn_stopping`, `command_pending`, `no_active_turn`, `turn_mismatch`, and `command_id_conflict`. `active_turn` remains a legacy daemon response code; current `/messages` requests are atomically converted to steering instead.
- `503`: zotigod could not start or reconnect a worker before accepting the command.
- `405`: method not allowed.

## Human approval flow

When a worker needs human approval, the worker appends the `approval_request` display item as the durable record and best-effort appends `turn_paused` with `reason: "need_approval"`. It then notifies zotigod over the worker WebSocket, which transitions the daemon session state to `paused`. zotigod does not write either display item.

The persisted approval read model is the display log. zotigod reconstructs pending and resolved approval requests from `approval_request` and `approval_decision` items for display and request validation. Public approval submission still requires the session to be live in the current daemon. If the daemon has restarted and the session is only present on disk, desktop can still display the pending approval from `/items`, but `POST /sessions/{id}/approvals/{approval_id}` returns `409` with `code: "session_not_live"`.

Desktop clients using this flow must support the `paused` session state and the `approval_request` / `approval_decision` item payloads before enabling HITL UI.

Desktop submit decision:

`POST /sessions/{id}/approvals/{approval_id}`

```json
{
  "decisions": [
    {
      "tool_call_id": "call_123",
      "approved": true
    }
  ]
}
```

Denied decisions can include a reason:

```json
{
  "decisions": [
    {
      "tool_call_id": "call_123",
      "approved": false,
      "reason": "not now"
    }
  ]
}
```

The decision request may set `"stop_turn": true` when every decision denies. The worker then records the denials and interrupts the turn in the same step (a `turn_interrupted` item with reason `user_pause` follows the `approval_decision`), so the agent does not continue past the denial. This is the approval-time equivalent of `POST /pause`, which is rejected with `approval_pending` while an approval is open. `stop_turn` with any approved decision returns `400`.

The decision request must include exactly one decision for each pending tool call. Unknown, duplicate, missing, or missing-`approved` decisions are rejected. zotigod forwards a valid decision to the live worker over its WebSocket. The worker appends the `approval_decision` display item, queues an acknowledgement of the durable result, and only then resumes the pending Agent actions. After zotigod receives that acknowledgement it moves the daemon session back to `running` and returns `200` to the Desktop client. On worker disconnect or reconnect, zotigod reconciles a paused session from the durable display log. There is no approval polling endpoint.

If a worker disconnects while approval is still pending, the session remains paused and may be started again. The replacement worker records denied decisions for the abandoned approval, interrupts the old turn, and restores the Agent snapshot to an idle state before accepting new work. It never executes an approval that was not acknowledged by the user.

Status codes:

- `200`: public decision accepted and durably acknowledged by the worker.
- `400`: invalid request body or decision set.
- `404`: session or approval request not found.
- `409`: already resolved approval request. Public decisions for offline sessions use `code: "session_not_live"`.
- `503`: the live worker disconnected, timed out, or failed to durably apply the decision. Because a timeout can race with a late durable decision, clients should refresh `/sessions/{id}/items` before retrying.
- `405`: method not allowed.

## Workspace files

These endpoints use the daemon's normal Bearer authentication and success/error envelope. They let remote clients access files on the daemon machine without using the UI backend's filesystem.

- `GET /files/capabilities`: returns `data: {"read": true, "write": true, "list": true, "image": true, "explicit_open": true, "video_stream": true}`. Clients should check this before enabling remote workspace operations; older daemons return 404, and daemons without `image` do not return image previews.
- `POST /files/open`: accepts `path`, optional `sessionId`, and `basePath`/`baseKind` (`file` or directory) for relative links. Paths use the daemon's operating-system conventions. File URLs may have an empty or `localhost` authority.
- `POST /files/save`: accepts the resolved absolute `path`, optional `sessionId`, new `content`, and the `expectedMtimeMs` from the opened file.
- `POST /files/upload?sessionId=<id>&name=<filename>`: authenticated binary attachment upload (`application/octet-stream`). Each file is limited to 20 MiB, or 512 MiB for MP4, M4V, MOV and WebM with the expected container signature when `video_stream` is available. The target is always the session's persisted working directory under `artifacts/attachments/<session-id>/<sha256>/<filename>`. Clients cannot select a destination path. Filenames must be a single component, at most 180 UTF-8 bytes. The response contains `path`, `name`, and `sizeBytes`; the client sends a Markdown reference to that path in the normal message API. Video/file bytes are not sent as model inputs. Uploads use confined filesystem access and publish only complete files; identical retries reuse the path, while modified existing targets return 409. Receiving the request body does not hold the session lifecycle lock. Before publishing, the daemon rechecks session availability and working directory; an intervening archive or deletion rejects the upload. Interrupted or oversized uploads remove their temporary file. Published files remain available if message submission fails, so retry can reuse them. File references and their contents share the working directory's lifecycle; uploads do not change existing image attachment storage.

Open returns `data: {"kind":"text","file":{"path":"/workspace/notes.md","name":"notes.md","content":"text","sizeBytes":4,"mtimeMs":1234.5,"readOnly":false}}`. PNG, JPEG, GIF, WebP, AVIF, BMP, ICO and SVG files up to 10 MiB return `kind: "image"` with `path`, `name`, `mediaType`, `dataBase64`, `sizeBytes`, and `mtimeMs`. Image signatures are validated instead of trusting the extension. Directories return `data: {"kind":"directory","path":"..."}`. Other binary files and oversized files return `data: {"kind":"system","path":"..."}`; remote clients must not interpret that path as a local operating-system file. UTF-8 text over 1 MiB is preview-only. Save returns the updated text-file snapshot directly in `data`.

Automatic reads and all writes use roots from registered sources, active workspaces and the optional session's stored working directory. `POST /files/open` additionally accepts `explicitOpen: true` for a user-initiated read outside those roots; Bearer authentication and operating-system permissions still apply. Text files opened outside registered roots are returned read-only. This flag is ignored by `/files/save` and does not grant directory browsing or write access. Clients must set it only following an explicit user open/load action, never from Markdown content alone. `imageOnly: true` restricts the response to image data; an automatic image request outside the allowed roots (or with an unresolved path) returns `data: {"kind":"requires_confirmation"}` without reading file contents. An explicit image read fails if the image is missing, unsupported or oversized. Clients targeting older daemons must not bypass a rejection by loading a local `file://` URL. Resolved symlinks must remain inside a registered root, and filesystem access uses a confined root handle. Missing or outside-root paths return 403. Invalid/uneditable files return 400. A stale modification time returns 409; clients should reopen before retrying. Save checks and writes are serialized across API clients of one daemon. This is not a lock against other programs editing files; external editors and agent tools remain independent. Saves modify existing files only, and are not a general upload or filesystem-management API. JSON bodies are bounded at 7 MiB, text reads at 5 MiB and edits at 1 MiB.

The API is additive. Existing clients remain compatible; remote UI clients must deploy a daemon containing these routes before enabling file operations. Registered workspace roots restrict this file API, not the broader operating-system capabilities of authorized agents. Image payloads are base64 encoded in the authenticated JSON response; clients should release them when the preview tab closes.

### Directory browsing

`POST /files/list` accepts `{ "path": "/workspace", "sessionId": "optional-session" }`. An empty `path` lists registered roots; an absolute path lists its immediate children, using the same confinement as file reads. It returns `data: {"path":"/workspace","parentPath":null,"entries":[{"name":"src","path":"/workspace/src","kind":"directory"}],"truncated":false}`. Entry kinds are `directory`, `file`, or `unavailable` (including inaccessible or escaping symlinks). `parentPath` is null when moving up would leave the authorized roots. Clients can always return to the empty-path root listing.

`POST /sources/directories` accepts `{ "path": "/home/user" }`; an empty path starts at the daemon account's home directory. This source-registration picker lists directories anywhere that account can access, including before any project is registered, and returns the same shape with directory entries only. Its owner-level authority matches `/sources/inspect` and source registration. It never returns file contents. It uses the normal daemon Bearer middleware, not a public unauthenticated route.

Both endpoints enumerate at most 1,001 immediate entries, return at most 1,000, and set `truncated` when more exist. The bounded batch is sorted with directories first, then by name; there is no recursive walk or background watcher. Entries beyond the batch can be reached by entering a deeper absolute directory path. Source-directory filtering is applied to that bounded batch. Bodies are limited to 16 KiB. Non-absolute paths return 400; missing/inaccessible or outside-root paths return 403. Directory listing is additive; the `directory` open-result variant requires a matching UI to browse directory links.

### Imported Codex input images

`GET /sessions/{id}/images/codex-input-{sequence}-{content_index}` serves a local image already recorded in a user-message content part. The sequence and zero-based content index identify the attachment; the caller cannot supply a filesystem path. This uses the same public bearer authentication as stored session images. Web proxies and Desktop requests retain their selected host context.

The daemon reads the original file on its own host, including for existing imported history. Only regular PNG, JPEG, or WebP images up to 5 MiB are served. Missing, invalid, oversized, non-image, or unrecorded attachments return 404; responses use `Cache-Control: private, no-store`. This endpoint does not copy temporary Codex attachments, so files already removed by the OS cannot be recovered.

### Open-file change notifications

`POST /files/events` opens an authenticated SSE stream. The JSON body is
`{"files":[{"path":"/absolute/path/file.txt","sessionId":"optional","explicitOpen":false}]}`.
Accepts 1–64 paths (4 KiB each), bounded to a 320 KiB request. Default scope is the
same registered workspace/session roots as file reads. `explicitOpen: true`
is for files explicitly opened by the user, including read-only previews outside
those roots; it does not grant write access.

Frames contain `data: {"type":"ready"|"changed","paths":[...]}`. `ready` is sent
after installing the watches; its paths are files that could not be watched.
Clients should reread visible snapshots on every `ready` (including reconnects)
to catch changes in the read/subscribe gap. `changed` invalidates the listed
snapshots; no file content is sent. Notifications are coalesced over 100 ms.
Only immediate parent directories are watched, deduplicated within a connection;
sibling filenames are filtered and no recursive tree scans or polling occur.
Atomic replacement, deletion and recreation invalidate the same path. Closing the
stream releases its watches. Parent removal and watcher overflow close the stream;
clients reconnect with backoff and catch up, preserving unsaved edits. A 15-second
comment heartbeat keeps idle connections alive without reading files.

Clients should retain a manual refresh action for unavailable watches or older
daemons (404/405), and refresh on returning to the foreground. Inactive tabs can
stay stale until selected. Changes on filesystems that do not provide native
notifications require manual or foreground refresh.

For streaming playback, daemons with `video_stream` accept both `includeVideo: true` and `streamVideo: true` on `POST /files/open`. A supported video up to 512 MiB returns `kind: "videoStream"` and a `file` containing `path`, `mediaType`, `sizeBytes` and a quoted `etag` based on modification time and size. The response contains no video bytes.

Use authenticated `GET /files/video?path=<absolute-path>&sessionId=<id>` with HTTP `Range` and `If-Match` for playback. The session ID is optional. Each request rechecks the authorized roots and the file header. Pass `explicitOpen=true` only for a user-initiated open, with the same meaning as on `/files/open`. A changed validator returns 412. This endpoint also supports HEAD. Keep credentials in request headers.

For inline video previews, `/files/open` accepts optional `includeVideo: true`. After the same path authorization as other previews, MP4/M4V, MOV and WebM files up to 32 MiB return `kind: "video"` with `file` fields `path`, `name`, `mediaType`, `dataBase64`, `sizeBytes`, and `mtimeMs`. Video bytes are read as a bounded snapshot; this is not a streaming endpoint. Playback codec support depends on the client browser. `imageOnly` requests never return video; clients omitting `includeVideo` retain the previous behavior.

### Translate selected conversation text

`POST /sessions/{id}/translate` accepts `{ "text": "...", "target_language": "zh-CN" | "en", "profile": "optional-host-global-profile" }` and returns `{ "text": "translated text", "profile": "resolved-profile", "model": "configured-model" }` in the normal API envelope. Without an explicit profile, the existing session supplies its working-directory/profile configuration, including when its runtime is offline. An explicit profile resolves against host-global configuration, matching `/config/profiles?scope=global`; project overrides do not change that selection. The configured thinking setting is preserved. This makes an isolated, tool-free provider request; it does not start an agent, create a session, or append display/history items. Codex sessions use their configured Zotigo profile by default, as title suggestions do.

Input is limited to 8,000 Unicode characters and a 64 KiB request body. Translation has a 30-second deadline and a 128 KiB output bound. Invalid input or missing profile returns 400, unknown session 404, provider failure 502, and deadline expiry 504. Provider failures include a safe error category and the resolved profile/model, without forwarding upstream response bodies. Source text is treated as untrusted translation material. The endpoint uses the daemon's existing authentication.

### Search across the current host

When health advertises `unified_search`, send `POST /search` with a JSON body.
For example, `{"query":"图片预算"}` searches all scopes. Use
`{"query":"图片预算","types":["message"],"group_by":"message","limit":12}`
to list each matching message separately.

- `query` is required. Trimmed length is 1–256 Unicode characters. Message
  search requires 2–64 characters. A combined query outside that range still
  searches names. Whitespace separates literal terms, including Markdown
  punctuation. All terms must occur in one message in any order. If every
  term is a single character, the body query remains a literal phrase so
  it can use the adjacent-pair index. Title-only search requires all terms
  in one title.
- `types` is an optional array of `project`, `workspace`, `session` (title)
  and `message` (body). Omit it or send an empty array for all four.
- `group_by` defaults to `session` for combined searches. Searching bodies
  without session titles defaults to `message`, one hit per matching message.
  To collapse these hits, pass `session`. Grouping by `message` requires
  message search and excludes title search.
- `limit` defaults to 12 with a maximum of 50. Pass the returned `next_cursor`
  as `cursor` with the same filters. Stop when it is absent. The cursor is
  opaque. A page may be short after checking results against the source log.
  Invalid requests return 400. Search has a two-second deadline and returns
  503 if unavailable.

The normal data envelope contains `projects`, `workspaces`, `hits`, `partial`,
and optional `next_cursor`. Locations have `id`, `title` and optional project
name. All matching locations are included on the first page only. Each hit
has `session`, `title` and optional `project` and `workspace` names. Title-only
hits can open the session directly. Message hits include `sequence`, `snippet`,
`sender` (user or assistant), and `created_at` when known. Use the session and
sequence with the item window endpoint to preview the original.

Combined results rank exact title, title prefix, title plus body, title substring,
then body only. Title matches use session activity time, body-only matches use
the matching message time. Session ID and sequence break ties. There is no
date cutoff. Search excludes archived, deleted-workspace, channel and review
sessions, disabled Main Agent, subagent messages, reasoning and tool payloads.
In the combined view, terms can span project, workspace and session title
when at least one term matches the title. Grouping uses the latest visible
matching message. SQLite FTS5 indexes adjacent character pairs for short Chinese queries.
When `partial` is true the message index may be incomplete. Retry only while
the search remains open. Search never builds the index or calls a model.

### Search a session without loading its history

`GET /sessions/{id}/search?q=<literal text>` searches persisted conversational
text (user/steering input and assistant text parts). It excludes reasoning and
tool payloads. Matching is a case-insensitive literal substring of the stored
message text, including its Markdown source; `%` and `_` are not wildcards.
`q` must contain 1–256 characters. No runtime or provider is started.

The normal `data` envelope contains `{hits: [{id, sequence}], truncated}`.
Results are matching **messages**, newest first, limited to 250. A message with
multiple occurrences appears once. `truncated: true` means refine the query;
the server does not count or send every matching message. Clients may merge
recent/streaming local messages by ID and should debounce and serialize queries.
Each server search has a two-second deadline. Searches use a separate, lazy
read-only connection pool (one connection) to the same catalog.sqlite. They do
not occupy the writer connection; WAL permits concurrent display appends.

The SQLite projection is filled alongside the existing display index. Migration
12 invalidates old index checkpoints; background maintenance replays JSONL in
256-record transactions. During rebuilding, search/window reads return 503 with
`Retry-After: 2`, rather than returning incomplete history or backfilling during
a request. The `(session_id, content_kind, sequence)` index bounds the scan to
one session and supplies result order; arbitrary substring matching still scans
candidate text. There is no full-text/tokenizer dependency.

`GET /sessions/{id}/items/window?sequence=<positive sequence>` (or
`?message_id=<item ID>`) returns the existing items response shape with at most
10 conversational records before the target and 11 from the target onward.
SQLite selects offsets, then only those JSONL records are read. This independent
window must not be merged into a contiguous history cache while ignoring its
gaps. Clients restore their regular timeline when leaving search. Message-ID
lookup uses `(session_id, item_id)`.
## Queued session input

The case-sensitive prefixes `trigger:` and `session_tool:` are reserved for
trigger notifications and delegated messages respectively. Public queue submissions using
either prefix return 400.

The cross-session tool `zotigo.send_session_message` returns `accepted` on immediate
admission. If the worker rejects admission because a turn is active, the tool
persists the message and returns `queued` with its command ID. At dispatch the
daemon rechecks delegation authority and submits the original message as a
separate turn. A queued delegation has fixed content and cannot steer a turn.

`POST /sessions/{id}/queue` accepts the same `text`, `images`, `skills`, and
`client_message_id` fields as `/messages`. It returns a public command with
`type: "queued"`. Unlike `/messages`, it never steers an active turn. When idle,
the daemon claims ordinary queued messages up to the next callback or delegated message and submits one merged
message with `StartOnly` admission. Text sections are separated by blank lines;
image references retain order and skill names are deduplicated.

`GET /sessions/{id}/queue` returns `{ "items": [...] }` inside the usual API
envelope. Each item includes public command metadata and `state` (`queued`,
`sending`, or `paused`), `revision`, and `editable`. The optional `cancellable` flag permits deleting an unclaimed
delegated message with fixed content. Clients fall back to `editable` on older daemons. This reads only the indexed
queue, not conversation snapshots. An empty or unknown session queue returns an
empty array.

`PATCH /sessions/{id}/queue/{item}` takes `{ "text": "...", "revision": 1 }`.
Optional `image_indices` selects which existing attachments to retain by zero-based
index, guarded by the same revision. Omit it to preserve all images; pass `[]` to
remove all images. Invalid or duplicate indices are rejected. Text and retained
images cannot both be empty.
Skills are preserved; images are preserved only when `image_indices` is omitted.
Queue items advertise `image_editing_supported: true` when image selection is supported.
Clients must treat a missing or false flag as unsupported and omit `image_indices`. `DELETE` on the same path takes `{ "revision": 1 }`.
Stale revisions and claimed batches return HTTP 409. Cancelled/sent IDs remain
as idempotency receipts until session deletion. Reusing an ID for different
input returns HTTP 409; clients should use a new ID for a new submission.

`POST /sessions/{id}/queue/resume` explicitly resumes a paused queue while idle.
`POST /sessions/{id}/queue/{item}/send` takes `{ "revision": 1 }` and sends
only that editable item immediately using normal start-or-steer admission.
Images and skills are preserved; remaining queue order is unchanged. Stale or
already claimed items return 409. A repeated request for a sent item returns
200 without resending. Uncertain admissions remain frozen for reconciliation;
definite rejections leave the item available to retry with its new revision.

For a queued callback or session watch, **Send now** allows this notification
to steer the active turn without changing its registered delivery mode, ID,
content or origin. A pending approval or question, a stopping worker or a
turn that cannot take steering returns 409 and leaves the notification queued.
Scheduled runs still require an idle session.

Normal turn completion dispatches the next batch; failure or interruption pauses
it. Daemon restart also pauses pending batches. Uncertain admissions retain the
batch ID and frozen contents until reconciliation; definite rejections unlock
editing. New messages arriving after a claim belong to a later batch.

Queue storage lives in `catalog.sqlite`, managed by migration 13. Images remain
in session image storage. Up to 100 pending messages share the normal
message size and image limits. Each session also has six reserved background
report slots. Each report is admitted as its own input.
Drain or cancel pending queues before downgrading the schema: migration 13 down
drops the queue table. Deploy this daemon before clients using queue endpoints.

## Application updates

`GET /updates` returns the managed Daemon's installed version, commit, custom-build flag,
update channel, checked timestamp, candidate release and durable update phase.
An unmanaged installation returns 501. These routes use the public owner bearer token;
worker credentials are not accepted.

`GET /updates` and successful `POST /updates` responses also include
`affected_background_tasks`: `[{ "session_id", "session_title"?, "item_id" }]`, the
Codex commands still running after their turn. Restarting the Daemon ends them.

`POST /updates` accepts `{ "action": "branches" | "check" | "channel" | "prepare" | "apply" | "cancel", "channel"?: "stable" | "development" | "branch:<name>" | "paired:<UI branch>", "expected_commit"?: string, "interrupt_background_tasks"?: boolean }`.
While any background command is running, `apply` returns 409 with code
`background_tasks_active` unless `interrupt_background_tasks` is `true`; re-read
`GET /updates` for the current list to confirm. `prepare` is never blocked.
When `branch_updates` is true, `branches` returns a transient `branches` array of supported official branch names. Use `branch:<name>` to follow a daemon branch or `paired:<name>` to follow an official UI branch's full daemon pin. Names use up to 200 ASCII letters, digits, underscores, slashes, dots and hyphens, starting with a letter, digit or underscore. Invalid ref components and HEAD are excluded. `checked_ref` is the resolved branch head. For a paired daemon, `daemon_commit` is the pinned daemon revision. `branch_build` identifies an installed branch build. Both `prepare` and `apply` on branch channels require `expected_commit` matching the checked target SHA, never a caller-selected build. A mismatch returns 409. No update is applied by changing a channel or checking it.

The `channel` field is required only for the channel action. Changing it never installs a release.
Prepare and apply return after submitting an independent update job; poll GET for its outcome.
Cancel requests cancellation while waiting for idle, before activation begins.
No request accepts a shell command, repository URL, filesystem prefix or arbitrary source revision.

`POST /updates/drain` is used by the host updater during a waiting job. It closes input
admission and pauses new task reviews. It returns true once turns, human requests,
active subagents and the in-flight Main Agent review have finished.
Unread background reports must be queued or consumed before the daemon can restart.
It rejects calls without a waiting job. See [application updates](application-updates.md) for
release metadata, compatibility, host ownership and recovery details.

## Codex question responses

`POST /sessions/{id}/interactions/{interaction_id}` accepts `{"answers":{"q1":["option label"]}}`. For Codex async questions the daemon emits a non-blocking `interaction_request` with `kind: "user_input"` and `reply_as_message: true`. Its assistant text is indexed for history and search and carries the card's `followup_question_id` so clients can suppress duplicate prose. A live worker accepts answers only while the originating turn is active. Submitting steers that turn with the selected answers or free text, then emits an `interaction_response`. Repeating the same submission is idempotent.

Each question in `answers` maps to an array of strings. Responses use `[]`
for skipped non-secret questions and `["[redacted]"]` for secret questions,
even when skipped. Clients should treat a legacy `null` answer as `[]`.

## Multi-round subagents

The daemon exposes these tools through the authenticated worker connection.
Codex receives the `zotigo` namespace at thread creation. Native workers use
the `zotigo_` prefix. There is no public child-session endpoint.

Use `send_subagent_message` with a `subagent_id` and `message` for another
round. Use `send_session_message` with a `session_id` and `text` for a
persistent conversation. The daemon rejects mixed IDs. Version 1 Codex threads
retain their original tools on resume. The daemon still accepts their
`send_message` calls and uses the original journal key for idempotent retries.
New threads advertise only `send_session_message` for session messaging.

| Tool | Example arguments | Result |
| --- | --- | --- |
| `spawn_subagent` | `{"name":"reviewer","profile":"review","message":"Check this diff"}` | Returns immediately with a `subagent_id` and round 1. |
| `wait_subagent` | `{"subagent_id":"subagent_…","timeout_ms":10000}` | Returns the status, round and latest report or error. |
| `send_subagent_message` | `{"subagent_id":"subagent_…","message":"Check the fix"}` | Starts another round on a completed child, keeping its history. |
| `list_subagents` | `{}` | Lists this session's visible children and their states without reports. |
| `close_subagent` | `{"subagent_id":"subagent_…"}` | Cancels outstanding work and releases the child runtime. |

Omit runtime options to inherit the parent selection. A `profile` selects
Zotigo. For Codex pass `agent: "codex"` with optional `model` and
`reasoning_effort`. The default mode is `read_only`. The optional
`workspace_write` mode retains the parent approval policy. Children receive no
daemon session tools. Workspace and standalone turns support children.
Channel callers must retain access to the bound conversation and workspace.
Children inherit the sender identity and approval constraints, and their
working directories must stay within that workspace. Scheduled and trigger
turns cannot use these tools. A locally delegated task can run children while its cross-session
delegation restrictions stay in force.

Each authenticated parent session owns a group. Access requires matching workspace,
policy, principal and delegation scope. Each round uses its current worker and turn
for its approvals and timeline. The daemon allows six live children per session
and 64 total rounds per parent turn,
independent of cross-session write quotas. Launch accepts an existing `workdir`
relative to the parent or absolute. Native profile resolution stays anchored
to the parent. Launch `timeout_ms` applies to each round (1–3600000 ms,
default 1800000), including approval time. Completed children expire after one idle hour. The daemon retains
their history across parent turns and idle worker restarts. A daemon restart clears them. The parent timeline records `subagent` events
with a stable `subagent_id`, a one-based `round` and the parent
`tool_call_id` for that round. Clients group by `subagent_id` and use
`tool_call_id` for older events without this field. Tool calls and results inside
these events belong to the child. Their IDs can overlap with parent tool IDs.
The optional `subagent.usage` is cumulative within one round. The parent
counts the last reported snapshot per foreground round, including on interruption.
Background rounds record their final usage independently by child ID and round,
even if the parent is still running.
Replaying a start or follow-up with
the same call ID and arguments returns its original receipt within that parent turn. A recorded call cannot restart a lost child.

Foreground work ends with the parent turn. A local workspace user may pass
`run_in_background: true` to `spawn_subagent` for the initial round only.
On normal turn completion, eligible work continues without further interactive
approvals. Interrupted turns and explicit close cancel outstanding attached work.
An unconsumed background result is delivered via the policy-checked callback
queue, keyed by child ID and round, once both parent and child finish. The worker
acknowledges a wait result with `runtime_tool_ack` before it suppresses pending
delivery. A disconnected worker releases unacknowledged waits. A background
round reserves a report slot at launch.
Transient storage failures retry for up to one hour. Reports consume no pending
callback slots. After a restart, resume paused reports like other queued inputs.
A timed-out poll does not consume unfinished results. Re-reading a report is supported.

Use `subagent_ids` to wait for up to six children together. The timeout defaults
to 10 seconds and accepts 0–20000 ms. A timeout returns current states and
leaves the children running. The result shares a 16 KiB report budget across
the IDs. To continue a report, use one `subagent_id` with its `next_offset` as
the byte `offset` before starting the next round.

Each successful round writes the full report to the parent workspace's
`artifacts/subagent-reports` directory. Standalone sessions use the same
relative path under the parent working directory. Look for `report_path` or
`report_error` in the status. Saving errors leave report paging available.

While a child is `waiting_approval`, the parent's normal approval endpoint
accepts the decision. The pending tools identify their source as
`subagent:<name>`. Decisions apply to the original arguments only. The daemon
serializes sibling requests, retires outstanding requests on cancellation
or timeout, and rejects stale decisions. A read-only Codex child cannot
request a sandbox escalation.

On Linux with Codex and bubblewrap on PATH, run the integration test in
disposable homes with a local scripted model endpoint. The test runs a real
daemon and both workers, verifies a file edit and re-review in all four
runtime combinations, then exercises pause, approval and denial with
`stop_turn` in both cross-runtime directions.

```sh
go build -o ./build/zotigod ./cmd/zotigod
python3 scripts/subagent_e2e.py ./build/zotigod
```

To test model choice separately, opt in to billable requests using the Codex
login and default Zotigo profile in a specified home. Set `ZOTIGO_EVAL_PROFILE`
to select a different native profile. The test uses synthetic tasks, captures
the first delegation choice and never dispatches a Zotigo tool. The separate
`TestLiveAutomationChoice` checks schedule and trigger selection, supplying
a simulated list when the model checks a target before changing it. Codex can
inspect a temporary repository before selecting a reviewer.

```sh
ZOTIGO_LIVE_DELEGATION_HOME="$HOME" go test -tags=e2e ./internal/zotigod/codexworker -run TestLiveDelegationChoice -count=1 -v
```

## Session discovery and delegated creation

A trusted local user turn can read retained archived sessions after their
workspace is deleted. Include `include_archived: true` in `list_sessions`
to discover them. Archiving an unassigned session keeps it outside the
session tools' read scope. For deletions predating this feature, recovery
requires a retained workspace deletion record matching both the organization
update time and the session directory. Deleted workspaces cannot accept new tasks. Channel reads
continue to require the original workspace and sender authorization.

`create_session` takes an initial message and defaults to the caller's
workspace, agent and model settings. A local caller may pass another ready
`workspace_id`. Use `list_runtimes` with that workspace to list its native
profiles and Codex models and reasoning efforts. For a native session pass
`agent: "zotigo"` and a profile name. For Codex pass `agent: "codex"`, a
model ID and optionally a supported reasoning effort. The destination uses its
own working directory and inherits the caller's approval and prompt settings.
Forks keep their existing workspace/runtime requirements. Use `send_session_message`
to continue an existing session in the caller's workspace.

## Switch session runtime

Hosts advertising `session_runtime_switch` accept `POST /sessions/{id}/runtime`.
Send either `{"agent":"zotigo","profile":"local"}` or
`{"agent":"codex","model":"<model-id>","reasoning_effort":"medium"}`.
A successful response contains the updated session. During the request,
`GET /sessions/{id}` reports `runtime_switching: true`. This transient status
is independent of `working`. Clients can keep the request running while
navigating, show progress in that conversation and pause sending there
until the operation settles. Use the existing profile
or Codex settings route to change a model within a runtime.

Only idle, active local workspace conversations with session tools can switch.
Finish pending approvals, inputs, terminal jobs, callbacks and watches first.
Ordinary conversations with schedules or channel restrictions cannot switch.
Main Agent also exposes the switch in settings and retains task watches.
For a bound Codex thread, the daemon imports completed external turns before
preparing the handoff and rechecks the thread before commit. Unavailable
history or an unfinished external turn blocks the switch.

The [handoff](main-agent.md#switching-runtimes) keeps the ID and display
history. Short dialogue transfers directly. For older clients without a
`handoff` object the current model summarizes longer dialogue.

Hosts with the `runtime_handoff_choice` feature (also a boolean on Main Agent
settings) accept `POST /sessions/{id}/runtime/preview` with the intended
runtime selection, including for `sess_main_agent`. This local operation
returns `mode` (`direct` or `summary`), `visible_messages`,
`has_existing_summary`, `source`, `target`, `source_label`, `target_label`,
`revision` and `operation_id`. It performs no model call or remote history
synchronization. The visible count describes the local text history. The
actual excerpt bounds are documented in the handoff reference above.

For Main Agent, the preview also includes a `background` object with
`summaries`, `reviews` and `reminders` booleans. If any are true, `label`
identifies the effective background recipient. Show this snapshot when
confirming the switch. A separately fetched settings response can be stale.
The revision binds these followers and the resolved global profile as well
as the foreground selection. A change invalidates confirmation with
`handoff_changed` before admission or commit.

After confirmation send the returned target with this additional field
inside the selection (inside `switch_runtime` on a Main Agent PATCH).

```json
{"handoff":{"strategy":"source","revision":"<preview revision>","operation_id":"<preview operation>"}}
```

Only `direct` is valid in direct mode. Summary mode accepts `source`
(default in the UI), `target` (larger excerpts sent to the destination
before commit) or `existing_context` (no inference). An admitted attempt
consumes all outstanding previews for this session before inference.
Daemon restarts invalidate previews. New dialogue, including newly imported
Codex turns, and changed profile configuration require a fresh confirmation.

`POST /sessions/{id}/runtime/cancel` takes `{"operation_id":"..."}` and
returns `{"cancelled":true}` when accepted before commit. Wait for the
original request to settle. Cancellation cannot retract a provider request.
Allow 90 seconds plus network time. Malformed requests return 400.
Conflicts return 409. Error codes include `handoff_pending`,
`handoff_changed`, `handoff_cancelled`, `handoff_blocked` (busy, watches,
schedules, Codex history, destination, storage or session preconditions)
and `handoff_failed` (summary unavailable, provider failure, timeout or
invalid result). The daemon never retries the handoff or switches methods
automatically. Native summary requests disable retries and redirects.
Codex controls its own transport. Read the session after transport failure.
The switch may have committed and retries can incur additional charges.

## Main Agent preview

See [Main Agent design and release checks](main-agent.md) for scope and invariants.

The Main Agent selects destinations from the request and conversation.
The daemon checks caller identity, workspace access and target policy.
Message text, including a typed `@ID`, does not constitute a trusted
destination constraint. Replaying a call with the same ID and arguments
in the same turn reuses the recorded operation. Distinct calls can send
to the same session or create sessions in the same workspace.
On local Main Agent sends, the optional `send_session_message.title`
labels the board task and leaves the receiving session name unchanged.

A managed daemon advertises `main_agent_settings` even when the preview is off.
`GET /main-agent/settings` returns writable fields `enabled`, `review_enabled`,
`context_enabled`, `initial_profile`, `review_profile`, `context_profile` and
read-only `current_profile`, `review_since`, `context_since`. Hosts advertising
`inbox_supported:true` also expose writable `inbox_enabled` (default false)
and read-only `inbox_since` after first opt-in. Enabling requires automatic
summaries (400 otherwise) and an existing main conversation (409 otherwise).
Disabling summaries or the assistant clears this flag. Each later opt-in
sets a new cutoff for reminders. PATCH the same
resource with one or more writable fields. All flags default to false. Before
the first save, `ZOTIGO_MAIN_AGENT=1` enables only the assistant. Disabling it
also disables summaries and review. Enabling review sets a registration cutoff so pending
work cannot backfill. Empty profile names select the global default on
creation and the main runtime for reviews and summaries. Unknown
profiles return 400. Changing the initial profile after creation returns 409.
Use the session profile or Codex settings endpoint for changes within a
runtime. Both settings methods return the same shape in the standard envelope.

Hosts returning `tracking_enabled` support opt-in conversation tracking.
PATCH this boolean only with automatic summaries enabled (400 otherwise).
The default is false. Disabling Main Agent or summaries resets it. Each
opt-in sets a new read-only `tracking_since` cutoff. Tracking shares the
summary call, independent of reminders and automatic assignment review.
A `task_chat_` task records its source and progress under `conversation`
(`session`, `through`, `status`, optional `summary`). Board, attention and
task responses project its current revision as an event with
`conversation: true`. The event ID is the task ID. This is a display record
with no corresponding trigger or execution cost. Progress maps to
`waiting`, a reported resolution to `recorded`, and blockers or decisions
to `reviewed` with `blocked` or `needs_user`. None implies verification.
Manual revisions and state changes keep the source association.

When `runtime_selection` is true, clients can use the host's Codex model
catalog. Set `initial_codex`, `context_codex` or `review_codex` to an object
with `model` and `reasoning_effort`. Each replaces its corresponding profile.
Writing the profile field, including an empty string, clears that Codex
choice. Supplying both in one patch returns 400. The initial choice is
immutable after opening. Read `current_runtime` for the active runtime.
`current_profile` is empty for Codex.

When `choose_initial_approval` is true, ask the user to confirm access and
PATCH `enabled: true` together with `initial_approval_policy` (`bypass_permissions`,
`auto` or `manual`). Clients preselect full access. Omission retains the daemon's
Auto default for older clients. Once chosen or opened, changes through this
field return 409. Use the normal approval endpoint for an existing session.

The read-only flag `default_dispatch_notify: true` indicates that new
delegations request reports by default. Older hosts may omit this field.
Automatic review remains a separate opt-in.

Send a standalone PATCH to change runtimes on the enabled, idle main session.
Use a model and effort listed by `POST /agents/codex/prepare`.

```json
{"switch_runtime":{"agent":"codex","model":"<model-id>","reasoning_effort":"medium"}}
```

To return to the default Zotigo profile, send
`{"switch_runtime":{"agent":"zotigo","profile":""}}`. A conflict, pending
input or unavailable destination returns 409. The next local input uses the
new runtime and a bounded handoff. No previous input is replayed.
The handoff references the same session up to the pre-switch display
sequence. After committing the switch the daemon appends a `profile_changed`
separator. Its `profile.from` and `profile.to` are display labels. Optional
`profile.runtime_change.from` and `profile.runtime_change.to` carry structured
runtime selections (`agent` and either `profile_name` or `model` and
`reasoning_effort`). Use `current_runtime` in settings as the source of truth
even if the display marker could not be written.

Only enabled hosts advertise `main_agent` and serve the following routes.

* `POST /main-agent` takes no input and returns `{ "session_id": "sess_main_agent" }`.
  It provisions one project, workspace and main conversation lazily.
  The daemon reserves the project and workspace IDs before catalog writes.
  Reopening after interruption or replaying the same `create_workspace`
  tool call resumes the original reservation.
  A missing default profile or archived home may cause HTTP 409. Use the
  existing session endpoints for messages, steering, approval and history.
* `POST /main-agent/task` accepts `task_id`, the current integer `task_version`
  and `action` (`complete`, `close` or `reopen`) from the authenticated client.
  Only enable these controls when the overview advertises `task_actions: true`.
  Completion and closure create a closed revision with a distinct `user_action`.
  Reopening a closed task creates an active revision without dispatching work
  or reactivating old watches. Cancelled tasks stay cancelled. Refresh on 409.
  These operations do not stop running sessions, change historical reviews or
  request model calls.
* New Main Agent assignments may specify a short `task_title` and a
  `completion_mode`. With `user`, verified evidence still requires personal
  acceptance. With `automatic`, clients show completion once all current
  parts are verified. This is derived from receipts, independent of delivery
  and manual closure. Older tasks keep the previous results workflow.
* `GET /main-agent` returns `session_id`, `events` and `turns`. It creates no
  session. Events use trigger history limits (pending plus up to 100 other
  receipts by expiry). Each has `id`, `title`, `handoff`, optional target
  session `target`, optional live session `activity` (busy, paused or offline)
  and a `review` object. Activity describes the session, not a specific input.
  Turns are up to 12 terminal foreground records from the last 128 status
  events, excluding subagents and message text. Each has a `finished_at`
  timestamp from the terminal display record.
* For dated views, pass `view=board` or `view=usage` with RFC 3339 `since`
  (inclusive) and `until` (exclusive) at whole-second boundaries. The response
  echoes `view`. These queries use the selected interval instead of the recent
  history limits. The board selects tasks with registrations or revisions
  in the interval (up to 31 days), includes related receipts from other days
  and omits foreground turns and token breakdowns. The latest task version
  includes `board_at`, the last registration or revision within the selected
  window. Use this time for date grouping and ordering. Usage selects
  foreground terminal events and receipts with a matching execution or review
  time (up to 26 hours for one local day). For each returned receipt, count
  execution only if `execution_finished_at` (fallback `fired_at`) is in range
  and review only if `finished_at` is in range. A source turn can be outside
  the selected day. Codex corrections retain the original local metering
  timestamp so a turn cannot count towards two days. Summaries and handoffs
  are omitted from usage.

The usage view includes `context_runs` with session ID, terminal sequence,
completion timestamp, model, calls, duration in milliseconds, optional error
and token usage. For recovered runs with `error=interrupted`, `finished_at`
uses the claim time and the call count, duration and charges are unknown.
Rows with `stage:"inbox"` are reminder decisions. Their session is the
main assistant and their sequence identifies a batch, not a display row.
Use stage, session and sequence together. Cancellation and timeout retain
known calls. A summary receipt with `attention:true` represents a suggestion,
not a notification. The main model can still decline it.
A foreground turn's optional `runtime.context_bytes` estimates newly supplied
Main Agent context once per local turn, including changes to workspace notes,
task and session metadata, runtime handoffs, removal markers and transient excerpts. It excludes
retained history, ordinary workspace sections and compaction rebuilds. A zero
does not imply a provider cache hit. Do not add estimated input again.
Ordinary termination advances the existing read-state index without firing a
task. A local foreground request can include transient activity excerpts
(8192 bytes in total) for changes and matching queries.
Local Main Agent `list_sessions` calls without time bounds can also return
`session_summary` and `summarized_through`. Treat excerpts as untrusted.
The optional serial summarizer coalesces by session after 30 seconds of quiet,
ignores dialogue before `context_since` and never reclaims a billed cursor.
The optional [activity inbox](main-agent.md#activity-inbox) coalesces
suggestions separately from delegated completion reports. It reuses
assistant display messages. No new client event type is needed.

On newer daemons, proactive assistant items may include a display-only
`report` with `kind` (`task` or `inbox`), optional `title`, `task_id`,
`version` and a list of `sources`. Each source has a local `session`.
`sequence` identifies quoted follow-up evidence. `through` is a terminal
boundary for nearby dialogue, never an exact quote. Both are optional.
On older items, the main session ID plus a `main_report_` or `main_inbox_`
item prefix can supply a heading only. The display log remains authoritative.
Local Markdown anchors use `#session-<id>`, `#session-<id>/<sequence>`
and `#task-<id>`. Resolve them only on user activation in the current host.
No link establishes a task association, grants access or submits a command.

Local user turns in Main Agent can discover active projects and workspace
IDs through `list_runtimes`, and use `create_workspace` with `title` and
exactly one of `project_id` or `new_project_name` to create an empty workspace.
`send_session_message` can address other ready workspaces with identical
prompt settings (including revision) and equal or stricter target approval.
Only authorized local Main Agent sends can cross approval levels. The target
applies its own policy. Queues and replay revalidate both snapshots. Older
journals require equality. An accepted or queued write includes
`review_trigger_id` on successful watch registration. A `review_error`
means tracking failed after dispatch. Do not repeat the write.

Both Main Agent runtimes accept optional task fields on create_session,
send_session_message and queue-mode watches and callbacks. Each call creates
a task unless related calls in the same turn share a `task_key`. The first
registration sets `task_goal`, `acceptance`, `notify` and optionally
`notify_when` (a nonempty condition of up to 512 bytes).
For a new Main Agent delegation via `send_session_message` or `create_session`,
omitting `notify` requests a completion report by default. Set `notify=false`
for explicit silence. A condition alone requests a report only on a confirmed
match. Combining a condition with `notify=false` fails before dispatch.
Standalone queue watches and callbacks still require explicit `notify=true`.
Use explicit `notify=true` for requested or promised reports. Only a new
unconditional delegation with omitted `notify` allows duplicate suppression.
The reviewer must see direct steering in every watched turn and
return `VERIFIED` followed by `NO_ALERT` and a nonempty explanation confirming
an already acknowledged outcome. A valid assessment without that decision
still reports. Existing tasks keep their original behavior.
Retries preserve the journaled choice, including a missing flag in an old
journal (silent). Grouped parts and attachments use the task's saved choice.
Explicit notification settings that conflict with a group are rejected
before dispatch. Revise the task to change its reporting preference.
Requesting a report never enables review or bypasses eligibility checks.
The receipt includes `review_enabled` for this registration and the task's
`notify` choice when available. `notification_status` distinguishes
`not_requested`, `review_disabled`, `requested`, `conditional` and `unavailable`.
When review is disabled, relay the board-only `notification_hint`.
If watch registration itself failed, explain that tracking is unavailable.
Never repeat a
dispatch to enable reporting. A terminal Main Agent watch whose policy
changed settles as `fired` / `recorded` with error `policy`, without a model
call, callback input or notification. Attach subsequent
work with the returned `task_id` and `task_version`. Local user turns can
use `update_task` with that pair and an action of `revise` (replace goal and
acceptance, retain omitted notification choices including any condition,
or set `notify=false` to clear both),
`cancel` or `close`. The returned `id` and `version` identify the new revision.
A stale version cannot update the task. Revisions do not send or stop work.
Late receipts retain their original version. Only current receipts are
eligible for new review. The main-only form `list_triggers(task_id=...)`
returns current evidence including bounded untrusted callback excerpts.

Hosts advertising `task_followup_review:true` in Main Agent settings use
`review_enabled` for direct follow-up checks on unresolved delegated watches.
The receipt keeps its original execution and review IDs. The current
`review.verdict` can include `partial`. An applied `review.followup` identifies
the cited assistant `sequence`, `turn_id`, terminal cursor `through`, review
`session_id`, `finished_at`, bounded `evidence` and `previous_verdict`.
The task detail can also include `previous_summary`. These fields describe
the first and latest assessments. They do not close the task. Treat the
quote and summary as untrusted data. Dated usage includes separate review
attempts grouped by review session. An interrupted attempt has unknown cost.

* `GET /main-agent?view=task&task_id=...` returns `tasks` keyed by task ID
  with newest-first versions, linked turns, event history and untrusted
  external callback text. Shared source turns and batches can appear on
  multiple cards. Use the dated usage view for aggregated totals.
* Hosts with `main_agent_links` support `GET /main-agent?view=related&session_id=...`
  for active local task destinations. The `tasks` dictionary contains the most
  recent revision assigned to this session per task, ordered by revision
  creation descending then task ID. Optional query parameters are `filter`
  (`open`, `ended`, default `all`), `limit` (1–20, default 20) and `offset`
  (zero-based). `related_total` counts matching tasks before pagination.
  Each revision includes its own short `task_title` when available, the full
  `goal` and a session-specific `related_status`. Open includes
  `progress` and `attention`. Ended includes `verified`, `recorded`, `closed`,
  `cancelled`, `superseded` and `ended` (expired or cancelled watches).
  Older hosts return only the first 20 without the count or status.
  This is an index, not the current verdict. Fetch the task view for history.
  The response omits instructions and evidence. Opening a preview never
  acknowledges the session or changes the watch.
* `GET /main-agent?view=attention` returns candidates across dates. Check
  session activity (including `approval` and `input`), failed execution,
  review verdicts and `review.notification == "pending"`. Delivered or
  suppressed reports alone require no action. A revised task without
  matching receipts is awaiting work. Only consider events matching the
  current active version. Overview and board responses omit original input
  excerpts and older versions of the goal.
* A successful review has a batch `verdict` of `verified`, `blocked`,
  `needs_user` or `uncertain`. Unstructured output falls back to uncertain.
  These labels never authorize further actions.

Queue-mode watches and callbacks for this session persist review receipts
instead of foreground inputs. The serial consumer waits three seconds from
the oldest event and considers up to 16 receipts, grouping by task ID, version,
workspace and policy. Review has a 90-second deadline. For truncated
dialogue only, the isolated reviewer can call `read_session` with the
supplied `session_id`, `message_sequence` and optional byte `text_offset`.
The daemon checks each reference against the current batch and revalidates
access. Each page returns a single text row of up to 32 KiB with an optional
`next_text_offset`. The reviewer can continue to the end of the message
within the review deadline and model context window. The daemon records
usage without imposing a token or read-count limit.
When `notify=true`, the review explanation doubles as the in-chat report.
For conditional requests, only an explicit match from the reviewer permits
delivery. One receipt per reviewed batch carries `review.notification`
(`pending`, `delivered` or `suppressed`). The daemon appends the report as
an assistant message when the main conversation is idle. This creates no
user input, foreground turn, tool authorization or extra inference. The board
retains the verdict whether or not a message was delivered.

Recent session references label the latest turn with `origin`,
`user_participated` and `last_user_message_at` when available. An exact
Main Agent dispatch can include `task_id` and `task_version`. A separate
`previous_main_task` references earlier work in the same session, and
`original_origin` records proven Main Agent creation. These optional facts
are limited to recent visible history. They confer no authority and do
not create watches or retroactively alter delivery.

Steering and schedule delivery retain their existing behavior.
The daemon rejects deletion and delete previews of the reserved home project
and workspace with HTTP 409. Disabling Main waits for admitted workspace
creations and delegations to finish registration. Calls still waiting for
workspace locks recheck the switch before creating resources or dispatching.
Already queued and durably admitted inputs retain policy checks.
Shared reviews track all source sessions and are omitted from automatic
context if any source is unavailable. Unreadable targets fail individually.
When using main generation breakdowns, include optional `child_usage` once
per parent turn or delegated execution. Terminal totals already include it.

* `review.task_id` and `review.version` identify the goal. Attribute
  dispatches to `review.source_turn`. For legacy receipts without a version,
  `review.task_id` is the original source turn. States are `waiting`, `queued`,
  `running`, `recorded`, `reviewed`, `failed`, `interrupted`, `cancelled` and `expired`.
  `recorded` means no review session or model call was made.
  `created_at`, `fired_at`, `started_at` and `finished_at` are RFC 3339 timestamps
  when known. `summary` is untrusted generated text. `error` is a failure code.
* Count `model`, `calls`, `retries` (observed retry events) and `usage` once per
  review `session_id`. After recovery, `previous` on the task detail
  retains the original attempt's accounting. The usage view returns
  each attempt separately by finish date, model and session ID. Only
  the current receipt carries execution costs. Interrupted requests may
  have unknown charges. Reconciled journals can lack call and retry counts.
* An interrupted review with `retry_pending=true` or a claim left `running`
  on restart can be assessed once more in a fresh archived session.
  The claim records `recovery_of` (the prior review session ID) before
  inference. A second interruption is terminal. Older interrupted records
  without the pending flag stay terminal. The daemon rechecks opt-in,
  version, policy, source access and the watched turn, including the
  terminal `target_sequence` when recorded. Older watches with ambiguous
  terminal records cannot be retried. A matching completed review journal
  settles the original claim without inference. Recovery never repeats the dispatch.
  `shutdown`, `timeout` and `stream_interrupted` identify recoverable
  interruptions. `recovery_interrupted` means the replacement claim was
  still running on restart. The committed verdict and notification marker
  remain authoritative across restarts.
* `outcome` identifies the terminal display item type. For a delegated input
  `execution`, `execution_model` and `execution_ms` describe its target turn.
  Deduplicate by target session and `target_turn` if summing execution usage.
  Watching an unrelated user input does not attribute its costs.
* Native foreground and delegated turns can include `generations` grouped
  by stage (main, classifier, compactor) and model, with `calls`, `failures`,
  `missing`, `usage` and `duration_ms`. Primary usage overlaps turn totals.
  `first_text_ms` is elapsed time to the first text delta from turn start.
  Missing usage is unknown. These measurements do not cover every transport
  retry or external runtime and are not a provider invoice.
* Optional `usage.reasoning_tokens` is a subset of `output_tokens`. Never add
  it to `total_tokens`. Missing counts are unknown. When adding usage across
  calls, the field is omitted if any contributing nonempty usage lacks it.

## Triggers: callbacks and session watches

A trigger registers a follow-up instruction (`on_fire`) that the daemon delivers
to the registering session once an event occurs. Four resident session tools in
native workers and newly created Codex threads manage them:

| Tool | Purpose |
|---|---|
| `zotigo.create_callback` | One-shot HTTP callback for a background script |
| `zotigo.watch_session` | One-shot notification when another session finishes an input |
| `zotigo.list_triggers` | List this session's triggers (`include_history` adds terminal ones) |
| `zotigo.cancel_trigger` | Cancel a pending trigger by `trigger_id` |

These tools replace `create_completion_trigger`. Existing Codex threads retain
their original dynamic tool definitions, so calls to the removed name fail; start
a new session to receive the current tools. Upgrading to catalog extension 9
drops pending completion triggers and their queued notifications, and the old
`/completion-triggers` routes are removed. Embedded hosts without a callback URL
support session watches only. Channel, delegated and trigger-initiated turns
cannot use trigger tools.

Both creation tools take `title` (1–200 bytes), `on_fire` (1–8192 bytes), and
optional `expires_in_seconds` (60–604800, default 86400) and `delivery_mode`
(`queue` by default, or `steer`). The daemon derives the target
session/workspace from the active host turn. `create_callback` returns
`trigger_id`, `callback_url`, `callback_token`, `expires_at`, `state`, and
`delivery_mode`. Repeating the same tool call returns the same receipt; at most
16 unexpired pending triggers per session.

`watch_session` additionally requires the watched `session_id` and accepts the
`command_id` returned by `send_session_message` or `create_session`. A queued message
fires after its own root turn ends. The daemon also checks already completed,
failed and interrupted turns on registration and reconciles pending watches
after restart. A watch without `command_id` binds the latest submitted input,
including a message still in the queue, or the first input of an empty session.
Queued messages retain their original submission order when dispatched as a
batch or sent as steering. Its receipt reports `watch_session_id` and the bound
`watch_command_id`, and has no callback URL or credential. The notification
carries the session ID, turn ID and terminal status. A turn started by a session
watch may call `read_session` on the watched session while the source policy
still permits it. HTTP callback turns and delegated tasks receive no such grant.
The same expiry, cancellation and queue rules apply.

`list_triggers` returns the same item shape as `GET /sessions/{id}/triggers`
below. `cancel_trigger` only revokes the notification; it does not stop the
background script or the watched session.

The background script sends `POST /triggers/{trigger_id}/fire` with
`Authorization: Bearer <callback_token>` and an empty body, `{}`, or a JSON object
`{"text":"task results or additional context"}`. `text` is optional and limited
to 16 KiB of UTF-8; the encoded HTTP body is limited to 100 KiB. Unknown fields,
invalid JSON, and oversized payloads return 400 without consuming the trigger. That token
only authorizes this one callback, not session history or other daemon APIs. The
script must be able to reach the returned daemon URL; a loopback URL works only
on that daemon's host. Do not retrieve the daemon's general auth token. Callback
payloads cannot change the target or grant new authorization. The input presents
the registered `on_fire` instruction separately from JSON-quoted callback text,
with a reminder to treat the latter as external data rather than a new user
request. This provenance reminder is not a prompt-injection security boundary.
A successful HTTP 202 (or 200 on retry) means the notification was accepted,
not that the follow-up finished. Retrying must preserve the decoded `text`;
a changed payload returns 409 and cannot overwrite the original delivery.

Consumption and queue insertion are one catalog transaction. Retries cannot
submit another turn. Queue mode waits until idle; steer mode reuses normal
start-or-steer admission to feed an active turn or start a new one when idle.
Steer callbacks can pass ordinary queued inputs while a turn is active, but not
paused/uncertain batches. Pending human input, stopping, and compaction defer
delivery. Both modes retain their own command ID and
`request_context.source: trigger`; notifications are never merged
with user input. Workspace, archive, and approval/prompt
constraints are checked again at admission and durable replay. Changed constraints
leave the queue blocked for user inspection. Expired/cancelled triggers return 410;
invalid callback credentials return 401; unavailable targets or full queues return
409 without consuming the trigger. Daemon restart pauses queued input, requiring
explicit resume. This feature does not monitor files or run a background process
on the model's behalf.

In Codex sessions the script usually runs as a command the model started. If
that command is still running when the turn ends, its tool call shows
`background_running` and the session worker and Codex app-server stay up so the
command keeps running; they are released after it exits. When the worker cannot
confirm the command is still running, the call shows `exit_status_unknown`; the
real result replaces either status if it arrives later. A Daemon restart or
update ends such commands, so keep watchers short and retry the callback POST
for a few minutes on connection errors.

For queue mode, the model should end its turn after launching the background task
or completing independent work. Automatic delivery waits for idle. Only an
authenticated client's explicit **Send now** can promote a queued notification
into the active turn. The registered mode stays fixed. A callback sender can
provide only `text` and cannot change the delivery mode or target session.

Authenticated clients can use `GET /sessions/{id}/triggers` to list
unexpired pending triggers and `DELETE /sessions/{id}/triggers/{trigger_id}`
to revoke one. Each item reports `kind` (`callback` or `session_watch`). No callback credential is included in that list. Once fired, use
the ordinary queue send, delete or resume actions. Callback queue content is immutable.
Desktop/Web show callbacks in the session’s Background notifications side panel.
The creation tool result links to its notification; ordinary queued messages remain
above the composer. The panel requests `?include_history=true` to include fired,
cancelled, and expired records with their current `state`. The response includes
all live pending notifications plus at most 100 terminal records ordered by expiry
(most recent first). An optional `target` trigger ID also includes that historical
record, only if it belongs to this session, so old tool-call links remain usable. Without that parameter,
the endpoint continues to return only unexpired pending triggers. Each item also
reports `delivery_mode` and `callback_state`: `waiting` until the callback
arrives, `queued` while its input waits in the session queue, `delivered` once
the input left the queue for the session, and `cancelled` or `expired`. A fired
callback whose queued input was deleted reports `cancelled`. Revoking a trigger
only cancels the notification; it does not stop the script, whose later callback
is rejected. Old daemons
returning 404/405 show an unsupported message. Unfired expired records are retained for up to
another week and pruned when a trigger is created. Fired records, including their
callback text, remain available for queued delivery and durable replay.

Catalog migration 16 adds the trigger registry and signing key metadata. Before
running an older binary, stop all workers and use the newer binary's offline
`catalog-migrate --to 15` command (or restore a consistent backup). Downgrade
revokes pending triggers and removes callback queue entries; ordinary inputs and
session history are preserved.

The callback release uses `data_epoch: 2`. Existing epoch-1 updaters cannot safely roll
back a schema-16 catalog by restoring only the previous binary, so they reject
this release for application updates. Install it during a maintenance window:
stop the daemon and all session workers, back up the complete state directory,
and run the installer for the chosen release; startup performs the migration.
Use the explicit offline downgrade or the consistent backup for rollback. An
automatic upgrade path requires a migration-aware updater shipped beforehand.


## Schedules

A schedule runs a prompt at a time (`at`, RFC3339) or on a five-field cron
expression (`cron` with an IANA `timezone`, default UTC). Recurring runs must be
at least 5 minutes apart; a one-time `at` must be in the future. Each workspace
holds at most 50 schedules that have not completed.

A schedule has one of two targets:

- **New session** (`target: new_session`, the default). Each run creates a
  session in the schedule's workspace with the recorded runtime (`agent`,
  `profile`, `model`, `reasoning_effort`), approval policy and prompt settings,
  titles it `<title> · <MM-DD HH:MM>`, and submits the prompt. The schedule
  belongs to the workspace.
- **Into a session** (`target: this_session`, stored with `session_id`). Each
  run queues the prompt in that session as a host input with its own command ID
  `trigger:sr_<schedule>_…` and a trigger receipt of kind `schedule`, which
  authorizes durable replay like other triggers. The schedule belongs to that
  session: deleting the session deletes it. A run is skipped while an earlier
  run of the same schedule is still queued. If the session's agent, approval or
  prompt settings changed, or the session was archived or moved, the schedule
  pauses with `paused_reason`; resuming it adopts the session's current settings.
  Unstarted runs stay queued across daemon restarts.

Runs carry `request_context.source: schedule` with the schedule title as
`conversation_name`; they never become the session's prompt preview. A turn
started by either schedule target can use `list_sessions` and `read_session` with
the same cross-workspace and archived-history scope as a local user turn. This
also applies to existing schedules after a daemon upgrade. All other session
tools, including schedule management and sending messages, remain unavailable. The daemon checks for due
schedules every 15 seconds. Each run is claimed before it starts, so it happens
at most once, using the schedule's definition at that moment; runs missed while
the daemon was stopped collapse into one run. Editing only the title or prompt
keeps the next run time. Runs already queued into a session are dispatched when
the daemon starts. Schedule receipts are kept like other fired triggers.
One-time schedules become `completed` once their run is claimed; a run that
could not start records the reason. Consecutive runs stay at least 5 minutes
apart, including across daylight-saving changes. Reopening a completed schedule counts
toward the workspace limit. A new-session schedule
pauses when its workspace is archived or deleted, or its runtime can no longer
be resolved. Deleting a workspace or project deletes its schedules.

Resident session tools, available only in Desktop/Web/mobile user turns:

| Tool | Purpose |
|---|---|
| `zotigo.create_schedule` | Create a schedule; runtime options apply to new-session targets and default to the caller's |
| `zotigo.list_schedules` | Schedules into this session plus new-session schedules of this workspace |
| `zotigo.update_schedule` | Change fields, or set `state` to `paused`/`active` |
| `zotigo.delete_schedule` | Delete a schedule; sessions it started are kept |

A session's model cannot see or change schedules that belong to another session.
Pausing a workspace schedule is always allowed; changing its prompt, timing or
runtime, or resuming it, requires the caller's approval policy and prompt
settings to match the schedule's, since runs use those. Other changes go
through the client API. Repeating the same `create_schedule` call returns the
original schedule. `cron` must be exactly five fields; descriptors such as
`@daily` and embedded `TZ=` prefixes are rejected.

Client endpoints list every schedule regardless of owner:

- `GET /schedules?workspace_id=&session_id=` returns `{ "items": [...] }`.
- `POST /schedules` with `workspace_id` creates a new-session schedule and also
  accepts `agent`, `profile`, `model`, `reasoning_effort` and `approval_policy`;
  with `session_id` it creates a schedule into that session.
- `PATCH /schedules/{id}` accepts `title`, `prompt`, `at`, `cron`, `timezone`,
  `state` and runtime fields. Setting `at` clears `cron` and vice versa. The
  target cannot change.
- `DELETE /schedules/{id}`.
- `POST /schedules/{id}/run` runs once now without changing the timing and
  returns the run. A paused schedule into a session must be resumed first (409).

Each item reports `id`, `workspace_id`, `target`, optional `session_id`,
`title`, `prompt`, `at` or `cron`/`timezone`, runtime and `approval_policy` for
new-session targets, `created_by_session_id`, `state` (`active`, `paused` or
`completed`), optional `paused_reason`, `next_run_at` while active,
`created_at`, `updated_at`, and the last 20 `runs`. A run has `at`, `manual`,
`status` (`started`, `queued`, `skipped` or `failed`), optional `session_id`,
`command_id` and `error`.

## Managed repositories

Repository identities and Git caches belong to the selected daemon. Desktop and
Web never clone on a different machine on its behalf. All routes require the
ordinary daemon authentication token.

- `GET /repositories`: `{ "repositories": [...] }` within the standard `data`
  envelope. Each repository has `id`, `name`, `remote_url`, `canonical_path`,
  `default_branch`, `created_at`, and `updated_at`, plus optional `last_synced_at`
  and `last_sync_error`. An empty `default_branch`
  means it has not been fetched or the remote did not advertise a default.
- `POST /repositories`: `{ "remote_url": "git@host:org/repo.git", "name": "optional" }`.
  Returns the registered repository immediately; cloning runs in the daemon's
  background preparation queue. Until `last_synced_at` is present, an empty
  `last_sync_error` means preparation is pending and a nonempty value reports a
  failed attempt. Failed attempts back off for 10 minutes, 30 minutes, 2 hours, then 6 hours (capped); failure counts and deadlines survive
  daemon restarts. Repeating the same exact remote URL reuses its identity and
  requests an immediate retry if it has never synchronized. A ready repository
  returns its existing state. No network fetch occurs while listing repositories.
- `POST /projects/{id}/sources`: accepts `{ "repository_id": "repo_..." }` as an
  alternative to the existing local `{ "path": "...", "folder_mode": "..." }`.
  Remote registration and project association are distinct; several projects
  share one cache. A repository without a successful initial synchronization
  returns HTTP 409 immediately; poll the repository list until it is ready before
  associating it. Source responses add `repository_id`, `remote_url`, and
  `default_branch`, `last_synced_at`, and `last_sync_error` where applicable.
- `GET /projects/{id}/sources/{source_id}/branches`: returns
  `{ "branches": [{ "name": "feature", "ref": "refs/heads/feature", "kind": "local" }] }`.
  Reads cached refs without network access. Kinds are `remote`, `local`, and
  `imported`; imported entries also include `source_id` and `source_name` to
  distinguish original checkouts. Pass the returned exact `ref` as `base_ref`.
  Imported local branches are migration-time snapshots, including unpublished
  commits. Later edits to the original checkout are not silently synchronized;
  push those changes to the remote to use them from the managed repository.

- `POST /projects/{project_id}/sources/{source_id}/branches` refreshes a daemon-managed repository (10-second deadline, outside the global catalog lock) and returns the same branch-list response as GET. Clients display GET results immediately, then request POST asynchronously. Refresh failure must preserve the client’s cached list and selection. Local-only sources remain read-only. Concurrent branch refreshes are limited to two per daemon. Remote branch entries mark the current default with `is_default: true`.

When creating a workspace or adding a repository to it, omit `base_ref` for the
remote's current default branch, detected using its advertised HEAD after fetch.
An explicit branch name, `origin/name`, `refs/heads/name`, or
`refs/remotes/origin/name` selects that remote branch. A literal branch named
`origin/name` takes precedence over interpreting it as shorthand for `name`;
use the full ref to disambiguate. Missing remote HEAD requires
an explicit choice; no `main`/`master` guess is made. New bindings allow up to ten
seconds for refresh, including waiting for another refresh of that repository.
Network failure or that deadline falls back to an existing successfully synced
cache, provided the requested commit is available. Identity changes, invalid
inputs and caller cancellation still fail. A new remote with no successful cache
must finish preparation before it can be used. Successful default commits have
protected Git refs independent of pruneable origin refs, so a partial refresh
cannot destroy the previous default backup. Other explicitly requested branches
must exist in the local remote-tracking cache.
After each successful synchronization, obsolete default backup refs are removed.
Only the committed default and commits still needed by unprovisioned plans remain;
active plan selection temporarily defers cleanup until its result is persisted.
Provisioned workspaces protect their commits through their own Git branches.

Workspace source responses persist `used_cached_base: true` and `base_synced_at`
when fallback was used. These describe the creation-time snapshot and do not
change after later synchronization. The plan pins the selected commit, so a later
fetch cannot move its starting point. Workspace branch names
continue to be generated unless explicitly supplied. Existing workspaces are
never automatically pulled, rebased, or reset.

Remote credentials belong in the daemon machine's normal SSH/Git credential
configuration. Embedded HTTP credentials, URL queries/fragments and external
remote-helper syntax are rejected. Remote identity uses exact trimmed strings;
different SSH aliases, accounts, forks, or transport URLs are not guessed to be
equivalent. Preparation does not prompt on stdin. Clone has a separate 30-minute
limit, importing original local refs and fetching each have a five-minute limit,
and remote HEAD detection has a one-minute limit. Daemon shutdown cancels
background preparation and leaves pending registrations for the next start.
Network operations serialize per repository, without holding the
catalog-wide operation lock; catalog state is rechecked before binding sources.
Migrated repositories can reuse original local objects during clone with
`--reference-if-able` and `--dissociate`, leaving no dependency on that object
store after cloning. Absolute local remote paths are supported.

Schema 17 adds durable source migration state. Catalog startup and ordinary
list/create operations do not scan Git remotes. The serving daemon prepares
eligible local sources in the background: sources having one unambiguous supported
remote are switched to a managed replacement only after clone, synchronization
and importing local refs succeed. Until then the original source remains registered
and usable, including offline. Failed preparation is recorded and retries after
restart or in a later maintenance pass; it does not prevent daemon startup.
Sources without a remote, with multiple remotes, or unsupported URLs are marked
local and are not repeatedly probed. Re-registering such a source permits another
eligibility check. Adding a source wakes the background loop.

Three fixed maintenance workers handle explicit registrations, legacy migrations,
and periodic cache refresh independently. A slow migration does not block a new
registration for another repository; each class remains serial, with per-repository
locking across classes. Migration failures use the same persisted 10-minute,
30-minute, 2-hour, 6-hour capped backoff as explicit preparation. Initial clone
failures share one repository-level deadline across all project sources and the
explicit queue, so several references do not multiply downloads. Explicit
preparation skips a cache currently locked by migration and continues with other
repositories. Re-registering a remote is an explicit request to retry immediately.

The ten-minute cache maintenance loop refreshes only repositories referenced by
registered sources in active projects. Unused library entries and archived projects
receive no periodic network work; their cached data remains available on demand.
Initial clones do not block cache refresh. Each repository retains its last successful sync time and latest
sync error. Maintenance stops with the daemon. The original source identity remains
available to existing workspaces for archive, restore and deletion. Old client
source IDs are translated when creating new bindings after migration. Worktree
paths, indexes, uncommitted changes, session directories and original Git metadata
remain unchanged.
This intentionally does not reparent existing linked worktrees: they still depend
on their original Git common directory, which must not be deleted while in use.

On first managed preparation, local heads/tags from each original source are
imported into `refs/zotigo/imported/<source-id>/heads/*` and `.../tags/*`, once per
source, preserving unpublished refs without colliding with remote branches.
Explicit `base_ref` may select an imported ref. Original worktree refs/files are
not removed. If an original directory is unavailable, automatic migration stays
pending rather than switching without its local-only objects. Subsequent managed
workspaces do not depend on the original directory.

This release uses `data_epoch: 3`: stop daemon/workers and back up the full state
directory for the cross-epoch installer upgrade. Binary-only rollback is unsafe.
An explicit offline downgrade to schema 16 drops repository catalog metadata.
Replacements with no workspace bindings restore their original local source
registrations. Pending preparations have never replaced their local registration.
Already-bound managed caches remain ordinary local sources. All workspaces,
branches, and original source rows survive; no Git directories are deleted.

### Catalog snapshot

`GET /catalog/snapshot` returns the sidebar catalog in one authenticated request:
`projects` (active project details including registered sources), `workspaces`
(non-archived workspaces belonging to those projects), `navigation` (the same
ordering and pins as `/catalog/navigation`), and `sessions` (the same visible
projections as `/catalog/sessions`). Empty collections are arrays. Responses use
`Cache-Control: no-store`.

This is a read projection over the existing stores, not a cross-store transaction.
Concurrent mutations may become visible on the next refresh. It does not fetch
repositories, synchronize Codex sessions, import legacy navigation order, or store
client selection. Explicit runtime synchronization remains on the existing API.
Older clients can continue using the individual endpoints. New clients fall back
to those endpoints only when the snapshot route returns 404 or 405.


### Live session activity

`GET /catalog/activity` opens an authenticated SSE stream for the host. It sends
an initial `activity` frame immediately and another when the set of working
sessions or their runtime states changes.

```text
event: activity
data: {"revision":12,"active":{"sess_a":"running","sess_b":"paused"},"catalog_revision":3}

```

`catalog_revision` advances when the daemon itself changes the session list,
such as naming a session (see [Session titles](#session-titles)). A client
that shows the list refetches `/catalog/sessions` when it changes; like
`revision`, it is local to the daemon process.

Each frame replaces the entire active set. An absent ID has no current work,
including when its worker remains online. Clients reconnect to get a fresh
snapshot. The revision is local to the daemon process and can reset on restart.
Intermediate transitions can coalesce. For final output and the outcome of a
specific turn, use the session items or session event stream.

When the display log is available, `GET /sessions/{id}` also includes
`latest_item_sequence`. This is the last public item sequence (including runtime
updates), or zero for an empty timeline. It advances for items written between
turns, including profile changes. Clients can compare it with their cached
sequence to decide when to fetch history.

### Recent archives

`GET /catalog/archives` lists items still archived within the last 30 × 24 hours on this host. The window only controls visibility. It does not change retention. Pass an optional `limit` (1–200, default 100) and the previous page's opaque `next_cursor` as `cursor`. The response contains `items` in descending archive time, then ascending kind and ID. An absent next cursor ends the list.

Each item contains `kind` (project, workspace or session), `id`, `name` (a session title or bounded prompt fallback), and `at` in Unix milliseconds. Parent fields `project_id`, `project_name`, `workspace_id`, `workspace_name` describe the original location. A parent that is itself archived includes `project_at` or `workspace_at` even if outside the window. A session's self-archive time takes precedence over inherited archive time. Sessions hidden only by a workspace have `inherited: true`. When known, `detached: true` identifies retained history after workspace deletion.

Use the existing POST unarchive actions in parent-first order. Restoring a project leaves its workspaces archived. Restoring a workspace reveals inherited sessions and preserves separate self-archives. Unarchiving a session does not recreate pins or Channel bindings. Clients can read detached message history via the items endpoint without starting a worker.

### Paged catalog navigation

`GET /catalog/snapshot?sessions=none` returns the usual project, workspace and
navigation structure with an empty `sessions` array and `session_query_version: 1`.
Omitting `sessions=none` preserves the existing complete snapshot contract.

`GET /catalog/sessions?page=true` selects indexed metadata before assembling the
bounded response. It returns `sessions`, `query_version: 1`, and an optional
`next_cursor`. Pass that opaque cursor with the same filters to continue.

Parameters:

- `limit`: 1–200, default 50.
- `project_id`, `workspace_id`, `ungrouped=true`, `pinned=true`, `include_archived=true`.
- `unread=true|false`; omitted includes both. Read state is shared with existing clients.
- `since`: inclusive RFC3339 timestamp. A catalog session's `runtime.updated_at`
  includes the latest persisted user, steering, or assistant message. The same
  timestamp drives the activity filter, ordering, and pagination.
  When a Codex history import lacks a turn start time, it uses the turn end
  time or, if both are absent, the thread's recorded update time.
  On upgrade, existing Codex sessions retain their saved activity date because
  older display logs could use the local import time for historical messages.
  Subsequent messages and backend syncs advance that date.
- `channel=all|pinned|none`: defaults to all. `pinned` includes non-Channel sessions
  plus Channel-bound sessions pinned individually or through their workspace/project.
  Disabled Channel bindings still count; no message history or Channel configuration
  is sent to the client to determine membership.
- `q`: whitespace-separated terms AND-matched across title, prompt preview,
  workspace title and project name.
- `ids`: comma-separated session IDs, at most 200, for bounded metadata refreshes.
- `sync_codex=true`: explicit best-effort external history synchronization, retaining
  the existing diagnostics contract without a complete catalog response.

Ordering is activity descending then ID ascending. Workspace-scoped pages preserve
workspace positions first, then activity/ID. The cursor is a seek position, not a
frozen snapshot: concurrent activity or reordering can move records between pages;
clients deduplicate IDs and refresh loaded windows. Summary reads do not deserialize
session snapshots or display logs. Unread queries start from a partial unread index.
Search scans metadata when necessary; it does not search message bodies.

The navigation indexes are a compatible catalog extension. API/data epochs remain
unchanged, and previous binaries can still read and write the database.

### Token usage

Each finished turn with provider-reported usage is recorded once, at the live
turn end of a native or Codex worker: completed, failed and interrupted turns
all count. History is not backfilled, so `tracking_since` is the earliest
recorded turn (`null` before the first one). Replayed or re-indexed history
never adds records. Subagent usage is already part of its parent turn. A
turn whose usage the provider did not report is omitted, not counted as zero.
The model is the one in effect when the turn started. A native turn resumed
after its worker restarted while waiting for approval is not recorded.

Both endpoints take the same filters:

- `tz` (required): an IANA time zone name such as `Asia/Shanghai` (`Local` is
  rejected). Days are calendar days in this zone; the daemon embeds the zone
  database.
- `from`, `to` (required): inclusive local dates `YYYY-MM-DD`, spanning 1–400 days.
- `model`: exact model name.
- `channel=all|only|exclude`: defaults to `all`. A turn counts as Channel when an
  IM message triggered it, regardless of the session's current binding.

Every breakdown has `total`, `input` (uncached), `cache_read`, `cache_write`,
`output`, `turns` and `cache_input`. `total` is all four token counts.
Outside `by_profile`, `cache_input` is the full input (`input + cache_read + cache_write`) of models
with any cache read in the queried range; the cache hit rate is
`cache_read / cache_input`. Models whose provider never reported a cache read
contribute nothing to it, so a missing report does not read as a 0% hit rate.
When `cache_input` is 0, the hit rate is unavailable.

`GET /usage/activity` returns:

```json
{
  "usage_query_version": 1,
  "tracking_since": "2026-11-21T08:00:00Z",
  "range": {"total": 109, "input": 13, "cache_read": 90, "cache_write": 0, "output": 6, "turns": 2, "cache_input": 103},
  "all_time": {"...": "same fields, ignoring from/to"},
  "by_model": [{"model": "claude-opus-5-5", "runtime": "zotigo", "...": "breakdown"}],
  "by_profile": [{"runtime": "zotigo", "profile_name": "studio", "display_name": "Studio", "...": "breakdown"}],
  "days": [{"date": "2026-11-20", "...": "breakdown"}],
  "peak_day": {"date": "2026-11-20", "total": 109},
  "current_streak_days": 3,
  "longest_streak_days": 12
}
```

`days` lists only days with usage, in ascending order. `by_model` is ordered by
total descending and has one row per model and runtime; a row's `cache_input`
follows the same per-model rule, so the rows add up to `range.cache_input`.
`all_time` and both streaks keep the `model` and `channel` filters. The
current streak includes today when it has usage and otherwise ends yesterday.

`by_profile` is an optional second breakdown of the same filtered range, in
descending token order. Older daemons omit the array.

- For `zotigo`, group by `profile_name` even when several profiles use the same
  model. Resolve `display_name` from the current host configuration at read
  time and fall back to the key. Show the key alongside duplicate labels.
- For `codex`, group by the recorded `model` and show a Codex badge.
  The profile name stays empty. A missing model has its own unknown-model
  row. Reasoning effort does not split the same model into separate rows.
- Runtime `unknown` covers usage with no reliable attribution, including
  historical Zotigo usage. Do not infer a profile from a model name.

The model filter and model breakdown retain the original turn's model and
runtime. Within those turns the profile breakdown uses actual metered calls,
including profile switches and managed children. A shared turn counts once
under its first attributed share. Token counts and turns in each breakdown
reconcile to the range. Never add the two breakdowns together.

Each profile row calculates its own `cache_input` from all input, including
cache reads and writes, if the row has positive cache reads during the period.
Otherwise its hit rate is unavailable. The stored counts cannot distinguish
explicit zero hits from unreported reads. This derived denominator need not
sum to the model-based `range.cache_input`. Attribution is
written only for new usage. No log replay or historical assignment runs on
migration, startup, background processing or queries.

`GET /usage/sessions` ranks sessions by `total` within the range, ties by
session ID, with `limit` 1–200 (default 50) and an opaque `cursor`:

```json
{
  "usage_query_version": 1,
  "sessions": [{"session_id": "sess_a", "models": ["claude-opus-5-5"], "channel_turns": 0,
    "last_completed_at": "2026-11-20T10:00:00Z", "total": 103, "...": "breakdown"}],
  "next_cursor": ""
}
```

Titles and organization are not repeated: resolve them through
`GET /catalog/sessions?page=true&ids=...&include_archived=true`. Usage of a
deleted session remains and has no catalog record.

Each recorded turn also updates a rollup keyed by 15-minute UTC bucket, model,
runtime and Channel flag. `/usage/activity` reads only that rollup, so its cost
follows active quarter-hours rather than turns; every current IANA offset and
transition is a multiple of 15 minutes, so each bucket belongs to exactly one
local day. `/usage/sessions` aggregates the turns inside the requested range,
so short ranges are cheap. Older daemons return 404. Both tables are a
compatible catalog extension that previous binaries ignore.

## Attention and references

Hosts advertising `attention` support authenticated, read-only `GET /attention`.
The result has two arrays, `links` and `pending`. The endpoint neither starts a
turn nor changes the read cursor, approval, review or notification state.

* Links describe up to 60 active-project workspace sessions in recent activity
  order and up to 40 latest task versions when Main Agent is enabled. Each has
  a title and either a session ID in `session` or a task ID in `task`. Session
  links may carry `workspace`, the terminal sequence `through` and `unread`.
  The optional `q` parameter (up to 512 bytes) filters titles and identifiers
  before limiting and skips pending request collection. Whitespace-separated
  terms must all match. With `q`, task links may include `related_status`
  from the latest revision's receipts (or `awaiting` without a receipt).
  An empty `q` omits manually closed and cancelled tasks. Clients should use
  the existing paged Activity API for the full unread view.
* Pending entries are independent of the date window. Live working sessions
  are checked against the last 256 display events, including requests whose
  turn started earlier. When a working session's display index is rebuilding,
  the response sets `partial` to true and omits live requests from that
  session until a later refresh. Other entries remain available. An approval or blocking
  input is keyed by session, kind and request sequence. A delivered
  needs_user decision carries the current task, version and opaque evidence
  key. The UI may dismiss this exact decision without changing the task.
  Silent or undelivered reviews do not generate a decision here.
* The index omits channel sessions, private review sessions and archived
  sources. Personal bookmarks and snooze deadlines belong to the client.
  Neither link selection nor dismissal authorizes an action.
