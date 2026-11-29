package channels

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRuntimeDefaultsPersistAndFollowTheirBinding(t *testing.T) {
	service, store, _, _, ctx := startBindingService(t, nil)
	codex := SessionRuntimeConfig{Agent: "codex", Model: "test-model", ReasoningEffort: "medium"}
	fast := SessionRuntimeConfig{Agent: "zotigo", ProfileName: "fast"}
	aliases := []BindAlias{{Name: "Oncall", Target: "workspace_oncall", Runtime: &fast}}
	settings := ConnectionInput{Name: "bot", AppID: "app", Enabled: true, DefaultRuntime: &codex, BindAliases: &aliases}
	conn, err := service.PutConnection(ctx, "connection-1", settings)
	if err != nil {
		t.Fatal(err)
	}
	c, err := store.EnsureConversation(ctx, conn.ID, "chat-1", "group", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	alias, policy := "oncall", SenderPolicyOwners
	put := ConversationInput{SessionStrategy: SessionStrategyTopic, WorkspaceID: "workspace_oncall", Enabled: true, SenderPolicy: &policy, BindAlias: &alias}
	assert := func(c Conversation, err error, source string, runtime SessionRuntimeConfig) {
		t.Helper()
		if err != nil || c.RuntimeSource != source || conversationRuntime(c) != runtime {
			t.Fatalf("source=%s, runtime=%+v err=%v; want %s %+v", c.RuntimeSource, conversationRuntime(c), err, source, runtime)
		}
	}
	c, err = service.PutConversation(ctx, c.ID, put)
	assert(c, err, "alias", fast)
	aliases[0].Runtime = nil // Legacy UI echo.
	if _, err = service.PutConnection(ctx, conn.ID, settings); err != nil {
		t.Fatal(err)
	}
	c, err = service.GetConversation(ctx, c.ID)
	assert(c, err, "alias", fast)
	aliases[0].Runtime = &SessionRuntimeConfig{} // Explicit reset.
	if _, err = service.PutConnection(ctx, conn.ID, settings); err != nil {
		t.Fatal(err)
	}
	c, err = service.GetConversation(ctx, c.ID)
	assert(c, err, "connection", codex)
	aliases[0].Runtime = &fast
	// A new alias target must not silently reconfigure a previously bound workspace.
	aliases[0].Target = "workspace_other"
	if _, err = service.PutConnection(ctx, conn.ID, settings); err != nil {
		t.Fatal(err)
	}
	c, err = service.GetConversation(ctx, c.ID)
	assert(c, err, "connection", codex)
	groupRuntime := SessionRuntimeConfig{Agent: "zotigo", ProfileName: "deep"}
	put.RuntimeMode = OverrideReplace
	put.Agent, put.ProfileName, put.Model, put.ReasoningEffort = &groupRuntime.Agent, &groupRuntime.ProfileName, &groupRuntime.Model, &groupRuntime.ReasoningEffort
	c, err = service.PutConversation(ctx, c.ID, put)
	assert(c, err, "group", groupRuntime)
	settings.DefaultRuntime = &SessionRuntimeConfig{}
	conn, err = service.PutConnection(ctx, conn.ID, settings)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(conn)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err = json.Unmarshal(raw, &wire); err != nil || string(wire["default_runtime"]) != "null" {
		t.Fatalf("unset default on wire = %s %v", wire["default_runtime"], err)
	}
	c, err = service.GetConversation(ctx, c.ID)
	assert(c, err, "group", groupRuntime)
	put.RuntimeMode = OverrideInherit
	c, err = service.PutConversation(ctx, c.ID, put)
	assert(c, err, "workspace", SessionRuntimeConfig{Agent: "zotigo"})

	// Switching back to shared can restore a parked session and change the
	// default for future sessions in the same settings request.
	c.parkedSessionID = "sess_parked"
	if _, err := store.PutConversation(ctx, c); err != nil {
		t.Fatal(err)
	}
	put.SessionStrategy, put.RuntimeMode = SessionStrategyShared, OverrideReplace
	c, err = service.PutConversation(ctx, c.ID, put)
	if err != nil || c.SessionID != "sess_parked" || c.RuntimeOverride == nil || *c.RuntimeOverride != groupRuntime {
		t.Fatalf("restored binding with new default: %+v, err=%v", c, err)
	}
	put.SessionStrategy, put.RuntimeMode = SessionStrategyTopic, ""
	put.Agent, put.ProfileName, put.Model, put.ReasoningEffort = nil, nil, nil, nil
	c, err = service.PutConversation(ctx, c.ID, put)
	assert(c, err, "group", groupRuntime)

	put.SessionID, put.SessionStrategy, put.RuntimeMode = "sess_selected", SessionStrategyShared, OverrideReplace
	put.RuntimeOverride = &codex
	put.Agent, put.ProfileName = &fast.Agent, &fast.ProfileName
	c, err = service.PutConversation(ctx, c.ID, put)
	assert(c, err, "session", fast)
	if c.RuntimeOverride == nil || *c.RuntimeOverride != codex {
		t.Fatalf("group default lost when choosing existing session: %+v", c)
	}
	put.SessionID, put.SessionStrategy, put.RuntimeMode, put.RuntimeOverride = "", SessionStrategyTopic, "", nil
	put.Agent, put.ProfileName = nil, nil
	c, err = service.PutConversation(ctx, c.ID, put)
	assert(c, err, "group", codex)
}

func TestLegacyChannelRuntimeOverride(t *testing.T) {
	service, store, _, _, ctx := startBindingService(t, nil)
	row, err := store.EnsureConversation(ctx, "connection-1", "chat-1", "group", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// These columns are the complete runtime configuration written by older daemons.
	if _, err = store.db.ExecContext(ctx, "UPDATE channel_conversations SET session_agent='codex',model='old-model',reasoning_effort='high' WHERE id=?", row.ID); err != nil {
		t.Fatal(err)
	}
	row, err = service.GetConversation(ctx, row.ID)
	if err != nil || row.RuntimeSource != "group" || row.Model != "old-model" || row.ReasoningEffort != "high" {
		t.Fatalf("legacy runtime lost: %+v %v", row, err)
	}
}

func TestWorkspaceAliasRuntimeUsedByFirstProvision(t *testing.T) {
	codex := SessionRuntimeConfig{Agent: "codex", Model: "custom-model", ReasoningEffort: "high"}
	service, _, adapter, dispatcher, ctx := startBindingService(t, []BindAlias{{Name: "Oncall", Target: "workspace_oncall", Runtime: &codex}})
	if err := adapter.callbacks.Inbound(ctx, groupMessage("bind", "owner-1", "/bind ONCALL shared", true)); err != nil {
		t.Fatal(err)
	}
	reply := adapter.waitReply(t, 1)
	var validated Conversation
	select {
	case validated = <-dispatcher.validated:
	case <-time.After(2 * time.Second):
		t.Fatalf("no runtime validated for /bind: %s", reply)
	}
	if conversationRuntime(validated) != codex || validated.RuntimeSource != "alias" {
		t.Fatalf("validated = %+v", validated)
	}
	provision := provisioningDispatcher{called: make(chan Task, 1), workspaceIDs: make(chan string, 1), runtimes: make(chan SessionRuntimeConfig, 1)}
	service.SetDispatcher(provision)
	if err := adapter.callbacks.Inbound(ctx, groupMessage("ask", "owner-1", "check alert", true)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-provision.runtimes:
		if got != codex {
			t.Fatalf("provision received %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shared session was not provisioned")
	}
	row, err := service.GetConversation(ctx, validated.ID)
	if err != nil || row.RuntimeSource != "session" || conversationRuntime(row) != codex {
		t.Fatalf("provisioned runtime %+v: %v", row, err)
	}
}
