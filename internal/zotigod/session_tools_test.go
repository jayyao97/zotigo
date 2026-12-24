package zotigod

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	session "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/channels"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func newSessionToolFixture(t *testing.T) (*handler, sessionToolCaller) {
	t.Helper()
	h, store, catalog, workspace := newChannelProvisionFixture(t)
	h.queueOps = newSessionOperationLocks()
	h.items = sessionlog.StoredItemSource{Store: store}
	h.workers = newWorkerRegistry()
	source := newSession(workspace.RootPath, "channel-default")
	if err := h.persistSession(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.AssignSession(context.Background(), source.ID, workspace.ID); err != nil {
		t.Fatal(err)
	}
	h.registry.Add(source)
	h.workers.workers[source.ID] = newWorkerConnection(source.ID, "generation", nil, h.workers)
	stored, err := store.Get(context.Background(), source.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []session.DisplayItem{
		{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "test"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "turn"}},
	} {
		if _, err := store.AppendDisplayItem(context.Background(), source.ID, item); err != nil {
			t.Fatal(err)
		}
	}
	return h, sessionToolCaller{SessionID: source.ID, TurnID: "turn", Generation: "generation", WorkspaceID: workspace.ID, Stored: stored}
}

func TestSessionToolsResolveTrustedInput(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "list_sessions", TurnID: "turn", CallID: "call", Arguments: json.RawMessage(`{}`), RequestContext: &protocol.RequestContext{Source: "forged"}}
	text, err := h.executeRuntimeTool(ctx, caller.SessionID, "generation", req)
	if err != nil || !strings.Contains(text, caller.SessionID) {
		t.Fatalf("list = %s, %v", text, err)
	}
	if _, err = h.executeRuntimeTool(ctx, caller.SessionID, "stale", req); err == nil {
		t.Fatal("stale worker authorized")
	}
	req.TurnID = "old"
	if _, err = h.executeRuntimeTool(ctx, caller.SessionID, "generation", req); err == nil {
		t.Fatal("old turn authorized")
	}
	req.TurnID = "turn"
	req.Arguments = json.RawMessage(`{"actor":"owner"}`)
	if _, err = h.executeRuntimeTool(ctx, caller.SessionID, "generation", req); err == nil {
		t.Fatal("identity argument authorized")
	}
	if _, err = h.store.AppendDisplayItem(ctx, caller.SessionID, session.DisplayItem{Type: session.DisplayItemSessionCommand, Command: &session.DisplayCommand{Type: wire.CommandSteering, TurnID: "turn"}}); err != nil {
		t.Fatal(err)
	}
	req.Arguments = json.RawMessage(`{}`)
	if _, err = h.executeRuntimeTool(ctx, caller.SessionID, "generation", req); err != nil {
		t.Fatalf("local steering disabled session tools: %v", err)
	}
	req.Name = "read_session"
	req.Arguments, _ = json.Marshal(map[string]string{"session_id": caller.SessionID})
	if _, err = h.executeRuntimeTool(ctx, caller.SessionID, "generation", req); err != nil {
		t.Fatalf("read after local steering: %v", err)
	}
}

func TestSessionToolsReadAcrossProjects(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	project, err := h.catalog.CreateProject(ctx, "Other project")
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := h.catalog.CreateWorkspace(ctx, project.ID, "Other workspace")
	if err != nil {
		t.Fatal(err)
	}
	workspace, err = h.catalog.ProvisionWorkspace(ctx, workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := newSession(workspace.RootPath, "channel-default")
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "Other project result"}}}); err != nil {
		t.Fatal(err)
	}
	invoke := func(name string, args json.RawMessage) (string, error) {
		return h.executeRuntimeTool(ctx, caller.SessionID, caller.Generation, wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, TurnID: caller.TurnID, CallID: name, Arguments: args})
	}
	listed, err := invoke("list_sessions", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Sessions []toolSessionSummary `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(listed), &page); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range page.Sessions {
		if row.ID == target.ID {
			found = true
			if row.WorkspaceID != workspace.ID || row.ProjectID != project.ID {
				t.Fatalf("incorrect source workspace/project: %+v", row)
			}
		}
	}
	if !found {
		t.Fatalf("cross-project session missing: %s", listed)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"workspace", map[string]any{"workspace_id": workspace.ID}, target.ID},
		{"project", map[string]any{"project_id": project.ID}, target.ID},
		{"intersection", map[string]any{"workspace_id": workspace.ID, "project_id": project.ID, "limit": 1}, target.ID},
		{"current workspace", map[string]any{"workspace_id": caller.WorkspaceID}, caller.SessionID},
		{"mismatch", map[string]any{"workspace_id": caller.WorkspaceID, "project_id": project.ID}, ""},
		{"unknown project", map[string]any{"project_id": "missing"}, ""},
		{"unknown workspace", map[string]any{"workspace_id": "missing"}, ""},
		{"cursor", map[string]any{"workspace_id": workspace.ID, "after_id": target.ID}, ""},
		{"time", map[string]any{"project_id": project.ID, "activity_until": "2000-01-01T00:00:00Z"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.args)
			result, err := invoke("list_sessions", raw)
			if err != nil {
				t.Fatal(err)
			}
			var filtered struct {
				Sessions []toolSessionSummary `json:"sessions"`
				Next     string               `json:"next_after_id"`
			}
			if err := json.Unmarshal([]byte(result), &filtered); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(filtered.Sessions) != 0 {
					t.Fatalf("expected empty result: %s", result)
				}
			} else if len(filtered.Sessions) != 1 || filtered.Sessions[0].ID != tc.want {
				t.Fatalf("wrong filtered result: %s", result)
			}
			if filtered.Next != "" {
				t.Fatalf("unexpected next page: %s", result)
			}
		})
	}
	args, _ := json.Marshal(map[string]any{"session_id": target.ID})
	read, err := invoke("read_session", args)
	if err != nil || !strings.Contains(read, "Other project result") {
		t.Fatalf("read=%s err=%v", read, err)
	}
	if err := h.authorizeToolTarget(ctx, caller, target.ID, false); err == nil {
		t.Fatal("cross-workspace write authorized")
	}
	fork, _ := json.Marshal(map[string]any{"workspace_id": caller.WorkspaceID, "initial_message": "review", "fork_from": map[string]any{"session_id": target.ID, "through_turn_id": "turn"}})
	if _, err := invoke("create_session", fork); err == nil || !strings.Contains(err.Error(), "outside the authorized workspace") {
		t.Fatalf("cross-workspace fork: %v", err)
	}
	for _, owner := range []bool{false, true} {
		channelCaller := caller
		channelCaller.Origin = &protocol.RequestContext{Source: "feishu"}
		channelCaller.CanReadWorkspaceSessions = owner
		list, err := h.listToolSessions(ctx, channelCaller, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(list)
		if strings.Contains(string(encoded), target.ID) {
			t.Fatalf("channel owner=%v escaped workspace", owner)
		}
		filter, _ := json.Marshal(map[string]any{"project_id": project.ID, "workspace_id": workspace.ID})
		list, err = h.listToolSessions(ctx, channelCaller, filter)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ = json.Marshal(list)
		if strings.Contains(string(encoded), target.ID) {
			t.Fatalf("filters widened Channel authority: %s", encoded)
		}
		if _, err := h.readToolSession(ctx, channelCaller, args); err == nil {
			t.Fatalf("channel owner=%v read cross-workspace", owner)
		}
	}
	if _, err := h.catalog.ArchiveWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	listed, err = invoke("list_sessions", json.RawMessage(`{}`))
	if err != nil || strings.Contains(listed, target.ID) {
		t.Fatalf("archived target listed: %s %v", listed, err)
	}
	if _, err := invoke("read_session", args); err != nil {
		t.Fatalf("archived history not readable: %v", err)
	}
	listed, err = invoke("list_sessions", json.RawMessage(`{"include_archived":true}`))
	if err != nil || !strings.Contains(listed, target.ID) || !strings.Contains(listed, `"archived":true`) {
		t.Fatalf("archived target missing: %s %v", listed, err)
	}
	if err := h.authorizeToolTarget(ctx, caller, target.ID, false); err == nil {
		t.Fatal("archived target writable")
	}
	for _, owner := range []bool{false, true} {
		channelCaller := caller
		channelCaller.Origin = &protocol.RequestContext{Source: "feishu"}
		channelCaller.CanReadWorkspaceSessions = owner
		result, err := h.listToolSessions(ctx, channelCaller, json.RawMessage(`{"include_archived":true}`))
		encoded, _ := json.Marshal(result)
		if err != nil || strings.Contains(string(encoded), target.ID) {
			t.Fatalf("archive option widened channel scope: %s %v", encoded, err)
		}
		if _, err := h.readToolSession(ctx, channelCaller, args); err == nil {
			t.Fatal("archived cross-workspace read allowed")
		}
	}

	if err := h.catalog.DeleteWorkspace(ctx, workspace.ID, workspace.Title); err != nil {
		t.Fatal(err)
	}
	// An ordinary ungrouped archive can even share the deleted workspace's
	// directory. Only the session actually detached by deletion is readable.
	ungrouped := newSession(workspace.RootPath, "channel-default")
	if err := h.persistSession(ctx, ungrouped); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.EnsureSessionOrganization(ctx, ungrouped.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.SetSessionArchived(ctx, ungrouped.ID, true); err != nil {
		t.Fatal(err)
	}
	ungroupedArgs, _ := json.Marshal(map[string]string{"session_id": ungrouped.ID})
	if _, err := invoke("read_session", ungroupedArgs); err == nil {
		t.Fatal("never-assigned archive readable")
	}
	read, err = invoke("read_session", args)
	if err != nil || !strings.Contains(read, "Other project result") {
		t.Fatalf("deleted workspace history: %s, %v", read, err)
	}
	listed, err = invoke("list_sessions", json.RawMessage(`{"include_archived":true}`))
	if err != nil || !strings.Contains(listed, target.ID) || strings.Contains(listed, ungrouped.ID) {
		t.Fatalf("detached archive missing: %s, %v", listed, err)
	}
	if err := h.authorizeToolTarget(ctx, caller, target.ID, false); err == nil {
		t.Fatal("detached archive writable")
	}
	caller.Origin = &protocol.RequestContext{Source: "feishu"}
	caller.CanReadWorkspaceSessions = true
	if _, err := h.readToolSession(ctx, caller, args); err == nil {
		t.Fatal("channel owner read detached history")
	}
}

func TestSessionToolsRejectDelegatedAndMissingOrigin(t *testing.T) {
	for _, id := range []string{"session_tool:parent:call", "channel:connection:message"} {
		t.Run(id, func(t *testing.T) {
			h, caller := newSessionToolFixture(t)
			ctx := context.Background()
			for _, item := range []session.DisplayItem{
				{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn"}},
				{ID: id, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage}},
				{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "next"}},
			} {
				if _, err := h.store.AppendDisplayItem(ctx, caller.SessionID, item); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.resolveSessionToolCaller(ctx, caller.SessionID, "generation", "next"); err == nil {
				t.Fatal("untrusted/delegated origin allowed")
			}
		})
	}
}

func TestSessionToolsReadProjectionAndScope(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	secret := "RAW_TOOL_SECRET"
	if _, err := h.store.AppendDisplayItem(ctx, caller.SessionID, session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{
		{Type: "text", Text: strings.Repeat("\x01", 10000)},
		{Type: "tool_call", ToolCall: &session.DisplayToolCall{Name: "shell", Arguments: secret}},
		{Type: "tool_result", ToolResult: &session.DisplayToolResult{Text: secret}},
	}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"session_id": caller.SessionID, "limit": 100})
	result, err := h.readToolSession(ctx, caller, raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(result)
	if len(encoded) > 64*1024 || strings.Contains(string(encoded), secret) || !strings.Contains(string(encoded), `"truncated":true`) {
		t.Fatalf("unsafe projection size=%d", len(encoded))
	}
	caller.Origin = &protocol.RequestContext{Source: "feishu"}
	if err := h.authorizeToolTarget(ctx, caller, "other", true); err == nil {
		t.Fatal("Channel read escaped bound session")
	}
	if _, err := h.readToolSession(ctx, caller, json.RawMessage(`{"session_id":"other","after":1,"before":2}`)); err == nil {
		t.Fatal("ambiguous pagination accepted")
	}
}

func TestSessionToolsCreateRecoversSameSessionAndConflictingCall(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	operation := sessionToolOperation{TargetID: "sess_tool_test", Input: sessionToolWriteInput{Title: "child"}}
	caller.Stored.PromptConfig = session.PromptConfig{AgentInstructions: "constrained", Revision: 1}
	for i := 0; i < 2; i++ {
		if err := h.createToolSession(ctx, caller, operation); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.catalog.SetSessionTitle(ctx, operation.TargetID, "user renamed"); err != nil {
		t.Fatal(err)
	}
	if err := h.createToolSession(ctx, caller, operation); err != nil {
		t.Fatal(err)
	}
	renamed, err := h.catalog.GetSessionOrganization(ctx, operation.TargetID)
	if err != nil || renamed.Title == nil || *renamed.Title != "user renamed" {
		t.Fatalf("retry overwrote title: %+v %v", renamed, err)
	}
	child, err := h.store.Get(ctx, operation.TargetID)
	if err != nil || child.PromptConfig != caller.Stored.PromptConfig || child.ConversationID != "" || child.Capabilities.SessionToolsVersion != caller.Stored.Capabilities.SessionToolsVersion {
		t.Fatalf("child=%+v err=%v", child, err)
	}
	org, err := h.catalog.GetSessionOrganization(ctx, operation.TargetID)
	if err != nil || org.WorkspaceID == nil || *org.WorkspaceID != caller.WorkspaceID {
		t.Fatalf("organization=%+v err=%v", org, err)
	}
	dir := filepath.Join(h.sessionStoreRoot(), "runtime-tool-operations", toolDigest(caller.SessionID, caller.TurnID))
	path := filepath.Join(dir, toolDigest("call")+".json")
	op := sessionToolOperation{SourceSessionID: caller.SessionID, SourceTurnID: caller.TurnID, CallID: "call", Name: "send_message", Input: sessionToolWriteInput{SessionID: "target", Text: "original"}, TargetID: "target"}
	if err := saveSessionToolOperation(dir, path, op); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	_, err = h.writeToolSession(ctx, caller, wire.RuntimeToolRequest{Name: "send_message", CallID: "call", Arguments: json.RawMessage(`{"session_id":"target","text":"changed"}`)})
	if !errors.Is(err, sessionlog.ErrCommandIDConflict) {
		t.Fatalf("conflicting retry err=%v", err)
	}
}

type admissionProbe struct {
	sessionlog.StoredItemSource
	beforeRead func(string)
}

func (p admissionProbe) LoadItems(ctx context.Context, id string) ([]session.DisplayItem, bool, error) {
	p.beforeRead(id)
	return p.StoredItemSource.LoadItems(ctx, id)
}

func TestSessionToolsTimedOutDispatchReconcilesLateReceipt(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	target := newSession(caller.Stored.WorkingDirectory, caller.Stored.ProfileName)
	target.State = SessionStateRunning
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	h.registry.Add(target)
	worker := newWorkerConnection(target.ID, "target-generation", nil, h.workers)
	h.workers.workers[target.ID] = worker

	raw, _ := json.Marshal(map[string]string{"session_id": target.ID, "text": "late receipt"})
	req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "send_session_message", TurnID: caller.TurnID, CallID: "timeout", Arguments: raw}
	submit := func(ctx context.Context, want string) {
		t.Helper()
		out, err := h.executeRuntimeTool(ctx, caller.SessionID, "generation", req)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("want %s, got %s, %v", want, out, err)
		}
	}
	submit(ctx, "outcome_unknown")
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("expected timeout")
	}
	var input *wire.InputRequest
	select {
	case msg := <-worker.sendCh:
		input = msg.InputRequest
	default:
		t.Fatal("request never sent")
	}
	submit(t.Context(), "outcome_unknown")
	accepted, err := sessionlog.AppendAcceptedInput(t.Context(), h.items, target.ID, input.Command)
	if err != nil {
		t.Fatal(err)
	}
	worker.resolveInput(wire.InputResult{RequestID: input.RequestID, Command: &accepted})
	submit(t.Context(), `"status":"accepted"`)
	select {
	case <-worker.sendCh:
		t.Fatal("duplicate request")
	default:
	}
}

func TestSessionToolsSendDurableAdmissionAndRetry(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target := newSession(caller.Stored.WorkingDirectory, caller.Stored.ProfileName)
	target.State = SessionStateRunning
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	h.registry.Add(target)
	worker := newWorkerConnection(target.ID, "target-generation", nil, h.workers)
	h.workers.workers[target.ID] = worker
	// Reproduce a worker reporting idle during the final policy check.
	path := filepath.Join(h.sessionStoreRoot(), "runtime-tool-operations", toolDigest(caller.SessionID, caller.TurnID), toolDigest("call-send")+".json")
	probed := false
	h.items = admissionProbe{h.items.(sessionlog.StoredItemSource), func(id string) {
		if id != target.ID || probed {
			return
		}
		data, _ := os.ReadFile(path)
		if bytes.Contains(data, []byte(`"dispatch_started":true`)) {
			probed = true
			h.workers.CloseWhenIdle(id, worker.generation, wire.Idle{}, 0)
		}
	}}
	workerDone := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			workerDone <- ctx.Err()
		case message := <-worker.sendCh:
			request := message.InputRequest
			if request == nil || !request.StartOnly || request.SteeringOnly {
				workerDone <- errors.New("delegated input was not start-only")
				return
			}
			accepted, err := sessionlog.AppendAcceptedInput(ctx, h.items, target.ID, request.Command)
			if err != nil {
				workerDone <- err
				return
			}
			worker.resolveInput(wire.InputResult{RequestID: request.RequestID, Command: &accepted})
			workerDone <- nil
		}
	}()
	raw, _ := json.Marshal(map[string]any{"session_id": target.ID, "text": "delegated work"})
	request := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "send_message", TurnID: caller.TurnID, CallID: "call-send", Arguments: raw}
	first, err := h.executeRuntimeTool(ctx, caller.SessionID, "generation", request)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-workerDone; err != nil {
		t.Fatal(err)
	}
	if !probed || !strings.Contains(first, `"status":"accepted"`) {
		t.Fatalf("idle admission: %s", first)
	}
	// A retry with the new spelling must find the old durable receipt.
	request.Name = "send_session_message"
	second, err := h.executeRuntimeTool(ctx, caller.SessionID, "generation", request)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("retry differs %s %s", first, second)
	}
	items, _, err := h.items.LoadItems(ctx, target.ID)
	if err != nil || len(items) != 1 || !strings.HasPrefix(items[0].ID, "session_tool:") {
		t.Fatalf("durable input=%+v err=%v", items, err)
	}
	select {
	case message := <-worker.sendCh:
		t.Fatalf("retry resubmitted %+v", message)
	default:
	}
	go func() {
		select {
		case <-ctx.Done():
		case message := <-worker.sendCh:
			worker.resolveInput(wire.InputResult{RequestID: message.InputRequest.RequestID, ErrorCode: "input_failed", Error: "connection lost after dispatch"})
		}
	}()
	request.CallID = "first-uncertain"
	uncertain, err := h.executeRuntimeTool(ctx, caller.SessionID, "generation", request)
	if err != nil || !strings.Contains(uncertain, `"status":"outcome_unknown"`) {
		t.Fatalf("first uncertain response=%s err=%v", uncertain, err)
	}
}

func TestSessionToolsBusySendQueuesAndDeliversOnce(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	checkBusyDelegation(t, h, caller, caller)
}

func TestMainPolicyBusySend(t *testing.T) {
	h, caller, ordinary := mainFixture(t, "http://127.0.0.1:1")
	caller.Stored.ApprovalPolicy = agent.ApprovalPolicyBypass
	if err := h.store.Put(t.Context(), caller.Stored); err != nil {
		t.Fatal(err)
	}
	h.workers.workers[caller.SessionID] = newWorkerConnection(caller.SessionID, caller.Generation, nil, h.workers)
	for _, item := range []session.DisplayItem{
		{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "delegate"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: caller.TurnID}},
	} {
		if _, err := h.store.AppendDisplayItem(t.Context(), caller.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	checkBusyDelegation(t, h, caller, ordinary)
}

func checkBusyDelegation(t *testing.T, h *handler, caller, destination sessionToolCaller) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target := newSession(destination.Stored.WorkingDirectory, destination.Stored.ProfileName)
	target.State = SessionStateRunning
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, destination.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	h.registry.Add(target)
	worker := newWorkerConnection(target.ID, "target-generation", nil, h.workers)
	h.workers.workers[target.ID] = worker
	appendTurn := func(kind session.DisplayItemType) {
		t.Helper()
		if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: kind, Turn: &session.DisplayTurn{ID: "busy"}}); err != nil {
			t.Fatal(err)
		}
	}
	appendTurn(session.DisplayItemTurnStarted)
	go func() {
		select {
		case <-ctx.Done():
		case msg := <-worker.sendCh:
			worker.resolveInput(wire.InputResult{RequestID: msg.InputRequest.RequestID, ErrorCode: "active_turn", Error: "a turn is already active"})
		}
	}()
	raw, _ := json.Marshal(map[string]string{"session_id": target.ID, "text": "review"})
	req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "send_session_message", TurnID: caller.TurnID, CallID: "busy", Arguments: raw}
	for i := 0; i < 2; i++ {
		result, err := h.executeRuntimeTool(ctx, caller.SessionID, caller.Generation, req)
		if err != nil || !strings.Contains(result, `"status":"queued"`) {
			t.Fatalf("send = %s, %v", result, err)
		}
	}
	rows, err := h.catalog.QueuedInputs(ctx, target.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("queue=%v err=%v", rows, err)
	}
	// Changing target policy while waiting must block admission. Restoring it
	// and explicitly resuming the paused queue must deliver the original input.
	stored, err := h.store.Get(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if caller.Stored.ApprovalPolicy == agent.ApprovalPolicyBypass {
		stored.ApprovalPolicy = agent.ApprovalPolicyManual
	} else {
		stored.PromptConfig.Revision++
	}
	if err := h.store.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	appendTurn(session.DisplayItemTurnCompleted)
	_ = h.dispatchQueuedInputs(target.ID, false, true)
	row, err := h.catalog.QueuedInputByID(ctx, target.ID, rows[0].ID)
	if err != nil || row == nil || row.State != "paused" {
		t.Fatalf("changed policy did not pause delivery: %+v %v", row, err)
	}
	stored.ApprovalPolicy = target.ApprovalPolicy
	stored.PromptConfig.Revision = 0
	if err := h.store.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	received := make(chan wire.InputRequest, 1)
	// A queued dispatch must also survive idle reclamation during reauthorization.
	// The asynchronous wakeup from the initial send also reads h.items.
	unlockQueue := h.queueOps.lock(target.ID)
	probed := false
	h.items = admissionProbe{h.items.(sessionlog.StoredItemSource), func(id string) {
		if probed || id != target.ID {
			return
		}
		current, err := h.catalog.QueuedInputByID(ctx, id, rows[0].ID)
		if err == nil && current != nil && current.BatchID != "" {
			probed = h.workers.CloseWhenIdle(id, worker.generation, wire.Idle{}, 0)
		}
	}}
	unlockQueue()
	go func() {
		select {
		case <-ctx.Done():
		case msg := <-worker.sendCh:
			input := msg.InputRequest
			received <- *input
			accepted, err := sessionlog.AppendAcceptedInput(ctx, h.items, target.ID, input.Command)
			if err == nil {
				worker.resolveInput(wire.InputResult{RequestID: input.RequestID, Command: &accepted})
			}
		}
	}()
	if err := h.dispatchQueuedInputs(target.ID, true, false); err != nil {
		t.Fatal(err)
	}
	if !probed {
		t.Fatal("missed queued admission")
	}
	select {
	case input := <-received:
		if input.Command.ID != rows[0].ID || !input.StartOnly || !input.RequirePromptRevision || input.RequiredApprovalPolicy != agent.ApprovalPolicyAuto || input.Command.Message.Text != "review" {
			t.Fatalf("unexpected delivery %+v", input)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result, err := h.executeRuntimeTool(ctx, caller.SessionID, caller.Generation, req)
	if err != nil || !strings.Contains(result, `"status":"accepted"`) {
		t.Fatalf("delivered retry=%s err=%v", result, err)
	}
}

func TestSessionToolsUncertainDispatchDoesNotResubmit(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	target := newSession(caller.Stored.WorkingDirectory, caller.Stored.ProfileName)
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(h.sessionStoreRoot(), "runtime-tool-operations", toolDigest(caller.SessionID, caller.TurnID))
	operation := sessionToolOperation{ApprovalPolicy: caller.Stored.ApprovalPolicy, PromptConfig: caller.Stored.PromptConfig, WorkspaceID: caller.WorkspaceID, SourceSessionID: caller.SessionID, SourceTurnID: caller.TurnID, CallID: "uncertain", Name: "send_message", TargetID: target.ID, Input: sessionToolWriteInput{SessionID: target.ID, Text: "work"}, DispatchStarted: true}
	if err := saveSessionToolOperation(dir, filepath.Join(dir, toolDigest(operation.CallID)+".json"), operation); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(operation.Input)
	result, err := h.writeToolSession(ctx, caller, wire.RuntimeToolRequest{Name: operation.Name, CallID: operation.CallID, Arguments: raw})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["status"] != "outcome_unknown" {
		t.Fatalf("result=%v", result)
	}
	if _, live := h.registry.Get(target.ID); live {
		t.Fatal("uncertain retry started a worker")
	}
}

func TestSessionToolsDelegatedReplayRevalidatesDurableOrigin(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	target := newSession(caller.Stored.WorkingDirectory, caller.Stored.ProfileName)
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	turnKey, callKey := toolDigest(caller.SessionID, caller.TurnID), toolDigest("replay")
	commandID := "session_tool:" + turnKey + ":" + callKey
	operation := sessionToolOperation{ApprovalPolicy: caller.Stored.ApprovalPolicy, PromptConfig: caller.Stored.PromptConfig, WorkspaceID: caller.WorkspaceID, SourceSessionID: caller.SessionID, SourceTurnID: caller.TurnID, CallID: "replay", Name: "send_message", TargetID: target.ID, Input: sessionToolWriteInput{SessionID: target.ID, Text: "work"}, DispatchStarted: true}
	dir := filepath.Join(h.sessionStoreRoot(), "runtime-tool-operations", turnKey)
	if err := saveSessionToolOperation(dir, filepath.Join(dir, callKey+".json"), operation); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionlog.AppendAcceptedInput(ctx, h.items, target.ID, wire.Command{ID: commandID, Type: wire.CommandMessage, Message: &wire.MessageCommandPayload{Text: "work"}}); err != nil {
		t.Fatal(err)
	}
	// Original source turn has ended; replay authority must not depend on it.
	if _, err := h.store.AppendDisplayItem(ctx, caller.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: caller.TurnID}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"command_id": commandID})
	if _, err := h.authorizeDelegatedReplay(ctx, target.ID, raw); err != nil {
		t.Fatal(err)
	}
	stored, err := h.store.Get(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.PromptConfig.Revision++
	if err := h.store.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := h.authorizeDelegatedReplay(ctx, target.ID, raw); err == nil {
		t.Fatal("replay ignored changed target policy")
	}
	caller.Stored.PromptConfig = stored.PromptConfig
	if err := h.store.Put(ctx, caller.Stored); err != nil {
		t.Fatal(err)
	}
	if _, err := h.authorizeDelegatedReplay(ctx, target.ID, raw); err == nil {
		t.Fatal("replay allowed both sides to expand beyond the original grant")
	}
	if _, err := h.authorizeDelegatedReplay(ctx, target.ID, json.RawMessage(`{"command_id":"session_tool:../../escape:bad"}`)); err == nil {
		t.Fatal("invalid operation path allowed")
	}
}

func TestSessionToolOriginEqualitySurvivesPersistence(t *testing.T) {
	original := &protocol.RequestContext{Source: "feishu", ConnectionID: "bot", Channel: &protocol.RequestIdentity{ID: "robot", DisplayName: "test"}, Actor: protocol.RequestActor{ID: "owner"}}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var restored protocol.RequestContext
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if !sessionlog.SameRequestContext(original, &restored) {
		t.Fatal("equal durable origin rejected after decode")
	}
	restored.Actor.ID = "other"
	if sessionlog.SameRequestContext(original, &restored) {
		t.Fatal("different actor accepted")
	}
}

func TestSessionToolReplayRejectsRevokedChannelOwner(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	channelStore, err := channels.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer channelStore.Close()
	connection, err := channelStore.PutConnection(ctx, channels.Connection{ID: "test-bot", Provider: channels.ProviderFeishu, AppID: "isolated-test", Enabled: true, OwnerSenderIDs: []string{"owner"}})
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := channelStore.EnsureConversation(ctx, connection.ID, "test-chat", "group", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conversation.Enabled = true
	conversation.SessionID = caller.SessionID
	conversation.WorkspaceID = caller.WorkspaceID
	conversation.SenderPolicy = channels.SenderPolicyAll
	conversation, err = channelStore.PutConversation(ctx, conversation)
	if err != nil {
		t.Fatal(err)
	}
	h.channels = channels.NewService(channelStore, nil, nil, nil)
	origin := &protocol.RequestContext{Source: channels.ProviderFeishu, ConnectionID: connection.ID, ConversationID: conversation.ID, ExternalConversation: "test-chat", Actor: protocol.RequestActor{ID: "owner", Role: "owner"}}
	target := newSession(caller.Stored.WorkingDirectory, caller.Stored.ProfileName)
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	turnKey, callKey := toolDigest(caller.SessionID, caller.TurnID), toolDigest("owner-replay")
	commandID := "session_tool:" + turnKey + ":" + callKey
	operation := sessionToolOperation{WorkspaceID: caller.WorkspaceID, SourceSessionID: caller.SessionID, SourceTurnID: caller.TurnID, CallID: "owner-replay", Name: "send_message", TargetID: target.ID, Input: sessionToolWriteInput{SessionID: target.ID, Text: "work"}, DispatchStarted: true, Origin: origin, ApprovalPolicy: caller.Stored.ApprovalPolicy, PromptConfig: caller.Stored.PromptConfig}
	dir := filepath.Join(h.sessionStoreRoot(), "runtime-tool-operations", turnKey)
	if err := saveSessionToolOperation(dir, filepath.Join(dir, callKey+".json"), operation); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionlog.AppendAcceptedInput(ctx, h.items, target.ID, wire.Command{ID: commandID, Type: wire.CommandMessage, Message: &wire.MessageCommandPayload{Text: "work", RequestContext: origin}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"command_id": commandID})
	if _, err := h.authorizeDelegatedReplay(ctx, target.ID, raw); err != nil {
		t.Fatal(err)
	}
	connection.OwnerSenderIDs = nil
	if _, err := channelStore.PutConnection(ctx, connection); err != nil {
		t.Fatal(err)
	}
	if _, err := h.authorizeDelegatedReplay(ctx, target.ID, raw); err == nil {
		t.Fatal("replay accepted a revoked owner")
	}
}

func TestChannelOwnerReadsAndForksWorkspaceSessions(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := context.Background()
	target := newSession(caller.Stored.WorkingDirectory, "channel-default")
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "review result"}}}); err != nil {
		t.Fatal(err)
	}

	source, err := h.store.Get(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	source.AgentSnapshot = agent.Snapshot{State: agent.StateIdle, History: []protocol.Message{protocol.NewUserMessage("review"), protocol.NewAssistantMessage("review result")}}
	source.ForkPoints = map[string]session.ForkPoint{"turn": {HistoryLength: 2, HistoryDigest: session.SnapshotDigest(source.AgentSnapshot)}}
	if err := h.store.Put(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed"}}); err != nil {
		t.Fatal(err)
	}
	channelStore, err := channels.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer channelStore.Close()
	connection, err := channelStore.PutConnection(ctx, channels.Connection{ID: "bot", Provider: channels.ProviderFeishu, AppID: "app", Enabled: true, OwnerSenderIDs: []string{"owner"}})
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := channelStore.EnsureConversation(ctx, "bot", "chat", "group", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conversation.Enabled, conversation.SessionID, conversation.WorkspaceID, conversation.SenderPolicy = true, caller.SessionID, caller.WorkspaceID, channels.SenderPolicyAll
	conversation, err = channelStore.PutConversation(ctx, conversation)
	if err != nil {
		t.Fatal(err)
	}
	h.channels = channels.NewService(channelStore, nil, nil, nil)
	caller.Origin = &protocol.RequestContext{Source: channels.ProviderFeishu, ConnectionID: "bot", ConversationID: conversation.ID, ExternalConversation: "chat", Actor: protocol.RequestActor{ID: "owner", Role: "owner"}}
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn"}},
		{ID: "channel:bot:message", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "read history", RequestContext: caller.Origin}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "owner-turn"}},
		{ID: "channel:bot:steering", Type: session.DisplayItemSessionCommand, Command: &session.DisplayCommand{Type: wire.CommandSteering, TurnID: "owner-turn", RequestContext: caller.Origin.Clone()}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, caller.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	invoke := func(name string, args json.RawMessage) (string, error) {
		return h.executeRuntimeTool(ctx, caller.SessionID, "generation", wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, TurnID: "owner-turn", CallID: name, Arguments: args})
	}
	raw, _ := json.Marshal(map[string]any{"session_id": target.ID})
	for _, owner := range []bool{false, true, false} {
		connection.OwnerSenderIDs = nil
		if owner {
			connection.OwnerSenderIDs = []string{"owner"}
		}
		if _, err := channelStore.PutConnection(ctx, connection); err != nil {
			t.Fatal(err)
		}
		listed, err := invoke("list_sessions", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(listed)
		if strings.Contains(string(encoded), target.ID) != owner {
			t.Fatalf("owner=%v list=%s", owner, encoded)
		}
		result, err := invoke("read_session", raw)
		if owner {
			if err != nil {
				t.Fatal(err)
			}
			content, _ := json.Marshal(result)
			if !strings.Contains(string(content), "review result") {
				t.Fatalf("missing history: %s", content)
			}
			forkArgs, _ := json.Marshal(map[string]any{"workspace_id": caller.WorkspaceID, "initial_message": "review", "fork_from": map[string]any{"session_id": target.ID, "through_turn_id": "turn"}})
			// No worker is launched in this fixture; the fork must be persisted before dispatch fails.
			if _, err := invoke("create_session", forkArgs); !errors.Is(err, errWorkerOffline) {
				t.Fatalf("owner fork dispatch: %v", err)
			}
			childID := "sess_tool_" + toolDigest(toolDigest(caller.SessionID, "owner-turn"), toolDigest("create_session"))
			child, err := h.store.Get(ctx, childID)
			if err != nil || child == nil || child.ForkedFrom == nil || child.ForkedFrom.SessionID != target.ID {
				t.Fatalf("fork child=%+v err=%v", child, err)
			}
			if child.ConversationID != "" || child.Capabilities.ChannelToolsVersion != 0 {
				t.Fatal("fork inherited Channel binding")
			}

		} else if err == nil {
			t.Fatal("non-owner read another session")
		}
		if !owner {
			forkArgs, _ := json.Marshal(map[string]any{"workspace_id": caller.WorkspaceID, "initial_message": "review", "fork_from": map[string]any{"session_id": target.ID, "through_turn_id": "turn"}})
			if _, err := invoke("create_session", forkArgs); err == nil || !strings.Contains(err.Error(), "only the robot connection owner") {
				t.Fatalf("non-owner fork: %v", err)
			}
		}

	}
	caller.CanReadWorkspaceSessions = true
	caller.WorkspaceID = "different-workspace"
	if err := h.authorizeToolTarget(ctx, caller, target.ID, true); err == nil {
		t.Fatal("owner escaped workspace")
	}
}

func TestSessionToolsSelfArchivedHistoryScope(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := t.Context()
	target := newSession(t.TempDir(), "channel-default")
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "archived work"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.SetSessionArchived(ctx, target.ID, true); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"session_id": target.ID})
	for _, include := range []bool{false, true} {
		query, _ := json.Marshal(map[string]any{"include_archived": include})
		result, err := h.listToolSessions(ctx, caller, query)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(result)
		if strings.Contains(string(encoded), target.ID) != include {
			t.Fatalf("archive filter=%v: %s", include, encoded)
		}
	}
	caller.Origin = &protocol.RequestContext{Source: "feishu"}
	caller.CanReadWorkspaceSessions = true
	if _, err := h.readToolSession(ctx, caller, raw); err != nil {
		t.Fatal(err)
	}
	if err := h.authorizeToolTarget(ctx, caller, target.ID, false); err == nil {
		t.Fatal("archived session writable")
	}
	caller.CanReadWorkspaceSessions = false
	if _, err := h.readToolSession(ctx, caller, raw); err == nil {
		t.Fatal("non-owner escaped bound session")
	}
}

func TestToolRuntimeAndWorkspaceSelection(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := t.Context()
	p, err := h.catalog.CreateProject(ctx, "Other")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := h.catalog.CreateWorkspace(ctx, p.ID, "Target")
	if err != nil {
		t.Fatal(err)
	}
	ws, err = h.catalog.ProvisionWorkspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(ws.RootPath, "zotigo.yaml"), []byte("default_profile: remote\nprofiles:\n  remote:\n    provider: openai\n    model: remote-model\n    api_key: private-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.runtimes = newRuntimeRegistry(&fakeCodexRuntime{})
	args, _ := json.Marshal(map[string]string{"workspace_id": ws.ID})
	catalog, err := h.executeRuntimeTool(ctx, caller.SessionID, caller.Generation, wire.RuntimeToolRequest{Namespace: "zotigo", Name: "list_runtimes", TurnID: caller.TurnID, CallID: "discover", Arguments: args})
	if err != nil || !strings.Contains(catalog, "remote-model") || strings.Contains(catalog, "private-value") {
		t.Fatalf("catalog=%s err=%v", catalog, err)
	}
	request := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "create_session", TurnID: caller.TurnID, CallID: "create-remote"}
	input := sessionToolWriteInput{WorkspaceID: ws.ID, Agent: "zotigo", Profile: "remote", InitialMessage: "investigate"}
	request.Arguments, _ = json.Marshal(input)
	target := newSession(ws.RootPath, "remote")
	target.ID = "sess_tool_" + toolDigest(toolDigest(caller.SessionID, caller.TurnID), toolDigest(request.CallID))
	target.State = SessionStateRunning
	h.registry.Add(target)
	worker := newWorkerConnection(target.ID, "remote-worker", nil, h.workers)
	h.workers.workers[target.ID] = worker
	go func() {
		select {
		case <-ctx.Done():
			return
		case message := <-worker.sendCh:
			req := message.InputRequest
			accepted, appendErr := sessionlog.AppendAcceptedInput(ctx, h.items, target.ID, req.Command)
			if appendErr != nil {
				worker.resolveInput(wire.InputResult{RequestID: req.RequestID, Error: appendErr.Error()})
				return
			}
			worker.resolveInput(wire.InputResult{RequestID: req.RequestID, Command: &accepted})
		}
	}()
	result, err := h.executeRuntimeTool(ctx, caller.SessionID, caller.Generation, request)
	var receipt struct {
		SessionID string `json:"session_id"`
		CommandID string `json:"command_id"`
		Status    string `json:"status"`
	}
	if err != nil || json.Unmarshal([]byte(result), &receipt) != nil || receipt.Status != "accepted" || receipt.SessionID != target.ID {
		t.Fatalf("create receipt %s err=%v", result, err)
	}
	replayArgs, _ := json.Marshal(map[string]string{"command_id": receipt.CommandID})
	if _, err = h.authorizeDelegatedReplay(ctx, target.ID, replayArgs); err != nil {
		t.Fatal(err)
	}
	child, err := h.store.Get(ctx, target.ID)
	if err != nil || child.WorkingDirectory != ws.RootPath || child.ProfileName != "remote" || child.Agent != "zotigo" {
		t.Fatalf("child %+v err=%v", child, err)
	}
	org, err := h.catalog.GetSessionOrganization(ctx, child.ID)
	if err != nil || org.WorkspaceID == nil || *org.WorkspaceID != ws.ID {
		t.Fatalf("org %+v err=%v", org, err)
	}
	op := sessionToolOperation{TargetID: "sess_codex_child", Input: sessionToolWriteInput{Agent: "codex", Model: "gpt-5.6-luna"}}
	if err = h.createToolSession(ctx, caller, op); err != nil {
		t.Fatal(err)
	}
	codex, err := h.store.Get(ctx, op.TargetID)
	if err != nil || codex.Agent != "codex" || codex.Model != op.Input.Model || codex.ReasoningEffort != "medium" || !strings.Contains(catalog, codex.Model) {
		t.Fatalf("codex %+v err=%v", codex, err)
	}
	for _, input := range []sessionToolWriteInput{{Agent: "unknown"}, {Profile: "absent"}, {Agent: "codex", Profile: "remote"}, {Model: "x"}} {
		created := newSession(ws.RootPath, "remote")
		if err := h.selectToolRuntime(ctx, &created, input, ws.RootPath); err == nil {
			t.Fatalf("invalid input accepted %+v", input)
		}
	}
}

func TestDispatchHoldsSurviveColdStartAndResumeReclaim(t *testing.T) {
	registry := newWorkerRegistry()
	id := "cold"
	first := registry.holdDispatch(id)
	worker := newWorkerConnection(id, "gen", nil, registry)
	registry.workers[id] = worker
	second := registry.holdDispatch(id)
	if !registry.CloseWhenIdle(id, "gen", wire.Idle{}, time.Millisecond) {
		t.Fatal("not registered")
	}
	first()
	select {
	case <-worker.doneCh:
		t.Fatal("reclaimed during second admission")
	case <-time.After(20 * time.Millisecond):
	}
	second()
	select {
	case <-worker.doneCh:
	case <-time.After(time.Second):
		t.Fatal("idle worker leaked after aborted admission")
	}
}
