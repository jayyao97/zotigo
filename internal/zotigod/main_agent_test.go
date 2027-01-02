package zotigod

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func mainFixture(t *testing.T, url string) (*handler, sessionToolCaller, sessionToolCaller) {
	t.Helper()
	h, ordinary := newSessionToolFixture(t)
	h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview {
		return workspace.TriggerReview{Summary: `{"summary":"fixture summary"}`}
	}
	ctx := t.Context()
	dir := filepath.Join(os.Getenv("HOME"), ".zotigo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf("default_profile: local\nprofiles:\n  local:\n    provider: openai\n    model: fixture\n    api_key: fixture\n    base_url: %s/v1\n", url)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	h.mainWake = make(chan struct{}, 1)
	h.main.settings = mainSettings{Enabled: true, ReviewEnabled: true}
	for range 2 {
		if err := h.openMainAgent(ctx); err != nil {
			t.Fatal(err)
		}
	}
	projects, err := h.catalog.ListProjects(ctx)
	if err != nil || len(projects) != 2 {
		t.Fatalf("projects=%d err=%v", len(projects), err)
	}
	const id = workerbase.MainSessionID
	main, err := h.store.Get(ctx, id)
	if err != nil || main == nil {
		t.Fatal(err)
	}
	org, err := h.catalog.GetSessionOrganization(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	caller := sessionToolCaller{SessionID: id, TurnID: "main-turn", Stored: main, WorkspaceID: *org.WorkspaceID, Generation: "main-worker"}
	return h, caller, ordinary
}

func TestMainSettingsSlowBodyDoesNotBlockHealthOrRouting(t *testing.T) {
	h, _ := newSessionToolFixture(t)
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	req := httptest.NewRequest(http.MethodPatch, "/main-agent/settings", reader)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = reader.Close() }()
		h.handleMainSettings(w, req)
	}()
	// The first byte was consumed but the request is still incomplete.
	if _, err := io.WriteString(writer, "{"); err != nil {
		t.Fatal(err)
	}
	if h.main.mu.TryLock() {
		h.main.mu.Unlock()
	} else {
		t.Error("incomplete PATCH blocks the settings lookup in /health")
	}
	if h.main.routingMu.TryRLock() {
		h.main.routingMu.RUnlock()
	} else {
		t.Error("incomplete PATCH blocks routing")
	}
	_ = writer.Close()
	<-done
	if w.Code != http.StatusBadRequest {
		t.Fatalf("incomplete PATCH returned %d", w.Code)
	}
}

func TestMainAgentSettings(t *testing.T) {
	t.Setenv("ZOTIGO_MAIN_AGENT", "")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	h, main, ordinary := mainFixture(t, server.URL)
	h.loadMainSettings()
	ctx := t.Context()
	patch := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.handleMainSettings(w, httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s -> %d %s", body, w.Code, w.Body.String())
		}
	}
	if h.mainEnabled() {
		t.Fatal("enabled by default")
	}
	t.Setenv("ZOTIGO_MAIN_AGENT", "1")
	h.loadMainSettings()
	if !h.mainEnabled() || h.mainSettings().ReviewEnabled {
		t.Fatal("legacy opt-in started reviews")
	}
	t.Setenv("ZOTIGO_MAIN_AGENT", "")
	h.loadMainSettings()
	patch(`{"enabled":true,"review_profile":"missing"}`, 400)
	if h.mainEnabled() {
		t.Fatal("partial settings write")
	}
	patch(`{"enabled":true,"review_profile":"local"}`, 200)
	patch(`{"initial_profile":"local"}`, 409)
	if !h.mainEnabled() || h.mainSettings().ReviewEnabled {
		t.Fatal("unexpected review opt-in")
	}
	queue := func(id string, caller sessionToolCaller) {
		t.Helper()
		var group taskInput
		if caller.SessionID == main.SessionID {
			group.TaskKey = "joint"
		}
		tr, _, err := h.registerTrigger(ctx, caller, wire.RuntimeToolRequest{CallID: id}, followUpInput{taskInput: group, Title: "event", OnFire: "follow", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
		if err != nil {
			t.Fatal(err)
		}
		if (tr.Review == nil) != (caller.SessionID == ordinary.SessionID) {
			t.Fatal("wrong trigger type")
		}
		receipt := h.taskReceipt(ctx, tr, map[string]any{})
		if enabled, ok := receipt["review_enabled"]; ok != (tr.Review != nil) || (ok && enabled != h.mainSettings().ReviewEnabled) {
			t.Fatalf("wrong review availability in receipt: %v", receipt)
		}
		if inserted, err := h.enqueueTrigger(ctx, tr, "done"); err != nil || inserted != (tr.Review == nil) {
			t.Fatalf("unexpected foreground dispatch %v %v", inserted, err)
		}
	}
	queue("plain", ordinary)
	queue("disabled", main)
	patch(`{"review_enabled":true}`, 200)
	queue("queued", main)
	patch(`{"enabled":false}`, 200)
	t.Setenv("ZOTIGO_MAIN_AGENT", "1")
	h.loadMainSettings()
	if h.mainEnabled() || h.mainSettings().ReviewEnabled || h.mainSettings().ReviewProfile != "local" {
		t.Fatal("settings lost on restart")
	}
	w := httptest.NewRecorder()
	h.handleMainAgent(w, httptest.NewRequest("POST", "/main-agent", nil))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
	patch(`{"enabled":true,"review_enabled":true}`, 200)
	batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(batch) != 2 {
		t.Fatalf("unexpected batch: %d %v", len(batch), err)
	}
	if err = h.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	for _, item := range batch {
		tr, err := h.catalog.Trigger(ctx, item.ID)
		if err != nil || tr.Review.State != "recorded" || tr.Review.SessionID != "" || tr.Review.Calls != 0 {
			t.Fatalf("unexpected review %+v %v", tr.Review, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected model call")
	}
}

func TestMainReviewReportEvidence(t *testing.T) {
	const scope = "统计范围：仅本周已完成任务"
	table := "|排名|项目|\n|---|---|\n" + strings.Repeat("|1|模拟项目|\n", 160) + "|2|末行项目|\n"
	for _, tc := range []struct {
		name, report, terminal, verdict string
	}{
		{"complete", table + scope, "", "verified"},
		{"many pages", strings.Repeat(table, 50) + scope, "", "verified"},
		{"recovered", table + scope, "", "verified"},
		{"terminal only", "", table + scope, "verified"},
		{"duplicate", table + scope, table + scope, "verified"},
		{"missing scope", table, "", "uncertain"},
		{"no report", "", "", "uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []json.RawMessage
					Tools    []struct{ Function struct{ Name string } }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
					t.Errorf("unexpected review request: %v", err)
					return
				}
				call := calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				wantRead := tc.report != "" || tc.terminal != ""
				if strings.Contains(string(req.Messages[1]), "unrelated") || strings.Contains(string(req.Messages[1]), "末行项目") {
					t.Error("initial evidence exposed unrelated text or the full report")
				}
				reply := "UNCERTAIN\nMissing evidence."
				if wantRead {
					var input struct{ Content []struct{ Text string } }
					var events []reviewEvidence
					if len(req.Tools) != 1 || req.Tools[0].Function.Name != "zotigo_read_session" ||
						json.Unmarshal(req.Messages[1], &input) != nil || len(input.Content) != 1 ||
						json.Unmarshal([]byte(input.Content[0].Text), &events) != nil || len(events) != 1 || len(events[0].Messages) != 2 {
						t.Errorf("missing scoped read or duplicate evidence: %s", req.Messages[1])
						return
					}
					row := events[0].Messages[1]
					if !row.Truncated || row.Sequence == 0 || events[0].SessionID == "" {
						t.Error("missing continuation reference")
					}
					var full strings.Builder
					var page toolHistoryItem
					for i := 3; i < len(req.Messages); i += 2 {
						var tool struct{ Role, Content string }
						page = toolHistoryItem{}
						if json.Unmarshal(req.Messages[i], &tool) != nil || tool.Role != "tool" ||
							json.Unmarshal([]byte(tool.Content), &page) != nil || page.TextOffset != full.Len() || page.Text == "" {
							t.Errorf("invalid review page at byte %d", full.Len())
							return
						}
						full.WriteString(page.Text)
					}
					if call == 1 || page.NextTextOffset != nil {
						if call > 1 && *page.NextTextOffset != full.Len() {
							t.Error("wrong continuation offset")
							return
						}
						args := fmt.Sprintf("{\"session_id\":%q,\"message_sequence\":%d,\"text_offset\":%d}", events[0].SessionID, row.Sequence, full.Len())
						fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call%d\",\"type\":\"function\",\"function\":{\"name\":\"zotigo_read_session\",\"arguments\":%q}}]}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"total_tokens\":40000}}\n\ndata: [DONE]\n\n", call, args)
						return
					}
					want := tc.report
					if want == "" {
						want = tc.terminal
					}
					if full.String() != want {
						t.Errorf("expected %d bytes, received %d", len(want), full.Len())
					}
					if strings.HasSuffix(full.String(), table+scope) {
						reply = "VERIFIED\nRanking and scope present."
					}
				} else if len(req.Tools) != 0 {
					t.Error("no readable evidence, yet tools available")
				}
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":21}}\n\ndata: [DONE]\n\n", reply)
			}))
			defer server.Close()
			ctx := t.Context()
			h, main, child := mainFixture(t, server.URL)
			add := func(item session.DisplayItem) {
				t.Helper()
				if _, err := h.store.AppendDisplayItem(ctx, child.SessionID, item); err != nil {
					t.Fatal(err)
				}
			}
			other := session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "unrelated " + scope}}}
			add(other)
			add(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: child.TurnID}})
			// The watch tracks the original queue ID, while the log records the batch ID.
			if err := h.catalog.QueueInput(ctx, child.SessionID, "queued", []byte("{}")); err != nil {
				t.Fatal(err)
			}
			if _, err := h.catalog.ClaimQueuedInputs(ctx, child.SessionID, "report", false); err != nil {
				t.Fatal(err)
			}
			add(session.DisplayItem{ID: "report", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, TurnID: "watched", Text: "report"}})
			handoff := followUpInput{Title: "Report", OnFire: "Verify ranking and scope", TTL: 3600, DeliveryMode: "queue"}
			if _, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: "report"}, handoff, workspace.Trigger{WatchSessionID: child.SessionID, BoundCommandID: "queued"}); err != nil {
				t.Fatal(err)
			}
			add(session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{
				{Type: "image", Text: "unrelated"}, {Type: "text", Text: tc.report},
				{Type: "reasoning", Text: "unrelated"}, {Type: "tool_result", Text: "unrelated"},
			}})
			other.Turn = &session.DisplayTurn{ID: "different"}
			add(other)
			end := session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "watched", LastAgentMessage: tc.terminal}}
			add(end)
			add(session.DisplayItem{ID: "later", Type: session.DisplayItemUserMessage, Content: other.Content})
			other.Turn = nil
			for range 25 {
				add(other)
			}
			add(end) // A corrected terminal must not pull in the next assignment.
			add(other)
			h.reconcileSessionWatches(ctx, child.SessionID)
			batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
			if err != nil || len(batch) != 1 {
				t.Fatal(batch, err)
			}
			if tc.name == "recovered" {
				crashReview(t, h, batch)
				batch = reopenReview(t, h, main.SessionID, 1)
			}
			if err = h.processMainBatch(ctx, batch); err != nil || batch[0].Review.Verdict != tc.verdict {
				t.Fatalf("want %s, got %+v, %v", tc.verdict, batch[0].Review, err)
			}
			if len(tc.report) > 4*toolHistoryPageBytes && calls.Load() < 6 {
				t.Fatal("expected at least five reads before the verdict")
			}
			if r := batch[0].Review; r.Calls != int(calls.Load()) || r.Usage == nil || r.Usage.TotalTokens != 21+40000*(r.Calls-1) {
				t.Fatalf("wrong review metering: %+v", r)
			}
		})
	}
}

func TestMainReviewReadScope(t *testing.T) {
	h, main, child := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: "scope"},
		followUpInput{Title: "report", OnFire: "verify", TTL: 3600, DeliveryMode: "queue"},
		workspace.Trigger{WatchSessionID: child.SessionID, BoundCommandID: "input"})
	if err != nil {
		t.Fatal(err)
	}
	report := strings.Repeat("数据<&>", 2000) + "范围"
	row, err := h.store.AppendDisplayItem(ctx, child.SessionID, session.DisplayItem{
		Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{
			{Type: "text", Text: report}, {Type: "reasoning", Text: "secret"},
			{Type: "tool_call", Text: "secret"}, {Type: "image", Text: "private caption"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	end, err := h.store.AppendDisplayItem(ctx, child.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: child.TurnID}})
	if err != nil {
		t.Fatal(err)
	}
	recordTerminal(tr, &end)
	event, err := h.reviewEvidence(ctx, tr, &end)
	if err != nil {
		t.Fatal(err)
	}
	reader := h.reviewReader([]workspace.Trigger{tr}, []reviewEvidence{event})
	if reader == nil {
		t.Fatal("missing read_session")
	}
	args := func(id string, seq uint64, offset int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf("{\"session_id\":%q,\"message_sequence\":%d,\"text_offset\":%d}", id, seq, offset))
	}
	first := args(child.SessionID, row.Sequence, 0)
	for _, invalid := range []json.RawMessage{
		args(main.SessionID, row.Sequence, 0), args(child.SessionID, end.Sequence, 0),
		args(child.SessionID, row.Sequence, 1), args(child.SessionID, row.Sequence, -1),
		json.RawMessage(strings.TrimSuffix(string(first), "}") + ",\"include_tools\":true}"),
	} {
		if text, err := reader(ctx, invalid); err == nil || text != "" {
			t.Fatalf("invalid arguments accepted: %s", invalid)
		}
	}
	var full strings.Builder
	for offset := 0; ; {
		data, err := reader(ctx, args(child.SessionID, row.Sequence, offset))
		var page toolHistoryItem
		if err != nil || len(data) > toolHistoryPageBytes || json.Unmarshal([]byte(data), &page) != nil || !utf8.ValidString(page.Text) || page.TextOffset != offset {
			t.Fatalf("page at %d: %v", offset, err)
		}
		full.WriteString(page.Text)
		if page.NextTextOffset == nil {
			break
		}
		offset = *page.NextTextOffset
	}
	if full.String() != report {
		t.Fatal("lost text or leaked hidden content")
	}
	if _, err := h.catalog.SetSessionArchived(ctx, child.SessionID, true); err != nil {
		t.Fatal(err)
	}
	if text, err := reader(ctx, first); err == nil || text != "" {
		t.Fatal("archived session remained readable")
	}
}

func TestMainAgentBatchIsolationAndUsage(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Messages []json.RawMessage
			Tools    []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if len(req.Tools) > 0 || len(req.Messages) != 2 || !strings.Contains(string(req.Messages[1]), "test result") || strings.Contains(string(req.Messages[1]), "private reasoning") {
			t.Errorf("unexpected evidence: %s", req.Messages)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Review ready\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":2,\"total_tokens\":42}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	h, main, ordinary := mainFixture(t, server.URL)
	ctx := t.Context()
	for _, item := range []session.DisplayItem{
		{ID: "session_tool:channel:delegate", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "private reasoning", RequestContext: &protocol.RequestContext{ConnectionID: "other"}}},
		{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "private reasoning"}}},
		{ID: "session_tool:local:delegate", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, TurnID: "turn", Text: "test request"}},
		{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "reasoning", Text: "private reasoning"}, {Type: "text", Text: "test result"}}},
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed", Usage: &protocol.Usage{TotalTokens: 888}}},
		{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "private reasoning"}}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, ordinary.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	handoff := followUpInput{taskInput: taskInput{TaskKey: "joint"}, Title: "Review", OnFire: "Verify result", TTL: 3600, DeliveryMode: "queue"}
	for i := range 3 {
		caller := main
		if i == 2 {
			caller.TurnID = "other"
		}
		tr, _, err := h.registerTrigger(ctx, caller, wire.RuntimeToolRequest{CallID: fmt.Sprint(i)}, handoff, workspace.Trigger{WatchSessionID: ordinary.SessionID, BoundCommandID: "session_tool:local:delegate"})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if inserted, err := h.enqueueTrigger(ctx, tr, "done"); err != nil || inserted {
				t.Fatalf("unexpected foreground dispatch %v %v", inserted, err)
			}
		}
	}
	batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(batch) != 2 {
		t.Fatalf("batch %v err %v", batch, err)
	}
	if err = h.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	for _, tr := range batch {
		receipt, err := h.catalog.Trigger(ctx, tr.ID)
		if err != nil {
			t.Fatal(err)
		}
		review := receipt.Review
		if review.State != "reviewed" || review.Summary != "Review ready" || review.Usage == nil || review.Usage.TotalTokens != 42 || review.Execution != nil || review.SessionID != batch[0].Review.SessionID {
			t.Fatalf("review=%+v", review)
		}
		org, err := h.catalog.GetSessionOrganization(ctx, review.SessionID)
		if err != nil || !org.EffectiveArchived() {
			t.Fatalf("archive %v %v", org, err)
		}
	}
	if err = h.catalog.SaveReviewBatch(ctx, batch, "queued"); err == nil {
		t.Fatal("stale claim accepted")
	}
	rest, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(rest) != 1 || rest[0].Review.SourceTurn != "other" {
		t.Fatal("unrelated event was lost")
	}
	rest[0].Review.SessionID = "crashed"
	rest[0].Review.State = "running"
	if err = h.catalog.SaveReviewBatch(ctx, rest, "queued"); err != nil {
		t.Fatal(err)
	}
	if err = h.processMainBatch(ctx, rest); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || rest[0].Review.State != "interrupted" {
		t.Fatalf("calls=%d state=%s", calls.Load(), rest[0].Review.State)
	}
	rows, err := h.catalog.QueuedInputs(ctx, main.SessionID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("foreground queue %v %v", rows, err)
	}
	rec := httptest.NewRecorder()
	h.handleMainAgent(rec, httptest.NewRequest("GET", "/main-agent", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Review ready") || strings.Contains(rec.Body.String(), "private reasoning") {
		t.Fatal(rec.Body.String())
	}
	req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "weather"}}}
	h.attachMainContext(ctx, main.SessionID, &req)
	if !strings.Contains(referenceText(req), "Review ready") {
		t.Fatal(req.MainContext)
	}
	if _, err = h.catalog.SetSessionArchived(ctx, ordinary.SessionID, true); err != nil {
		t.Fatal(err)
	}
	h.attachMainContext(ctx, main.SessionID, &req)
	if len(req.MainContext) != 0 {
		t.Fatal("archived review leaked", req.MainContext)
	}
}

func TestMainAgentDelegationAndRollback(t *testing.T) {
	h, main, ordinary := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	const id = workerbase.MainSessionID
	h.workers.workers[id] = newWorkerConnection(id, main.Generation, nil, h.workers)
	for _, item := range []session.DisplayItem{
		{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "让昨天做报告的那个会话接着核对吧"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: main.TurnID}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, id, item); err != nil {
			t.Fatal(err)
		}
	}
	create := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "create_workspace", CallID: "new-workspace", TurnID: main.TurnID, Arguments: json.RawMessage(`{"title":"test","new_project_name":"Sample"}`)}
	if _, err := h.executeRuntimeTool(ctx, ordinary.SessionID, ordinary.Generation, create); err == nil || !strings.Contains(err.Error(), "unknown session tool") {
		t.Fatalf("ordinary tool: %v", err)
	}
	created, err := h.executeRuntimeTool(ctx, id, main.Generation, create)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := h.executeRuntimeTool(ctx, id, main.Generation, create)
	if err != nil || repeated != created {
		t.Fatalf("replay %v %v", repeated, err)
	}
	var ws mainHome
	if json.Unmarshal([]byte(created), &ws) != nil || ws.WorkspaceID == "" || ws.ProjectID == "" {
		t.Fatal(created)
	}
	projects, err := h.mainProjects(ctx)
	if err != nil || len(projects) != 3 || !strings.Contains(fmt.Sprint(projects), ws.WorkspaceID) {
		t.Fatalf("catalog %v %v", projects, err)
	}
	create.Arguments = json.RawMessage(`{"title":"other","project_id":"` + ws.ProjectID + `"}`)
	if _, err := h.executeRuntimeTool(ctx, id, main.Generation, create); err == nil {
		t.Fatal("accepted conflicting retry")
	}
	create.CallID = "another"
	if _, err := h.executeRuntimeTool(ctx, id, main.Generation, create); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, ordinary.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed"}}); err != nil {
		t.Fatal(err)
	}
	runtime, _ := h.registry.Get(ordinary.SessionID)
	runtime.State = SessionStateRunning
	h.registry.Add(runtime)
	target := h.workers.workers[ordinary.SessionID]
	go func() {
		select {
		case <-ctx.Done():
			return
		case message := <-target.sendCh:
			req := message.InputRequest
			command, err := sessionlog.AppendAcceptedInput(ctx, h.items, ordinary.SessionID, req.Command)
			if err != nil {
				target.resolveInput(wire.InputResult{RequestID: req.RequestID, Error: err.Error()})
				return
			}
			target.resolveInput(wire.InputResult{RequestID: req.RequestID, Command: &command})
		}
	}()
	args, _ := json.Marshal(map[string]string{"session_id": ordinary.SessionID, "text": "review results", "title": "Review title"})
	request := wire.RuntimeToolRequest{Name: "send_session_message", Namespace: "zotigo", CallID: "send", TurnID: main.TurnID, Arguments: args}
	for range 2 {
		result, err := h.executeRuntimeTool(ctx, id, main.Generation, request)
		if err != nil || !strings.Contains(result, "review_trigger_id") {
			t.Fatalf("cross-workspace dispatch: %s %v", result, err)
		}
	}
	pending, err := h.catalog.ListTriggers(ctx, id)
	if err != nil || len(pending) != 1 || pending[0].Review == nil {
		t.Fatalf("watches %+v %v", pending, err)
	}
	if pending[0].Title != "Review title" {
		t.Fatalf("missing task title: %s", pending[0].Title)
	}
	org, err := h.catalog.GetSessionOrganization(ctx, ordinary.SessionID)
	if err != nil || (org.Title != nil && *org.Title == "Review title") {
		t.Fatalf("dispatch changed recipient title: %v", err)
	}
	runtime.State = SessionStatePaused
	h.registry.Add(runtime)
	rec := httptest.NewRecorder()
	h.handleMainAgent(rec, httptest.NewRequest("GET", "/main-agent", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"activity":"paused"`) || !strings.Contains(rec.Body.String(), `"handoff":"review results"`) {
		t.Fatal(rec.Body.String())
	}
	replayArgs, _ := json.Marshal(map[string]string{"command_id": pending[0].BoundCommandID})
	if _, err = h.authorizeDelegatedReplay(ctx, ordinary.SessionID, replayArgs); err != nil {
		t.Fatal(err)
	}
	h.mainWake = nil
	if _, err = h.authorizeDelegatedReplay(ctx, ordinary.SessionID, replayArgs); err != nil {
		t.Fatalf("durably admitted work blocked after opt out: %v", err)
	}
	if dest, err := h.mainDestination(ctx, main, ordinary.SessionID); err != nil || dest != main.WorkspaceID {
		t.Fatal("disabled cross-workspace send")
	}
	plain, _, err := h.registerTrigger(ctx, ordinary, wire.RuntimeToolRequest{CallID: "normal"}, followUpInput{Title: "normal", OnFire: "continue", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
	if err != nil || plain.Review != nil {
		t.Fatal("ordinary trigger changed")
	}
	if inserted, err := h.enqueueTrigger(ctx, plain, "done"); err != nil || !inserted {
		t.Fatalf("ordinary queue: %v %v", inserted, err)
	}
}

func TestMainAgentDateViews(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	midnight := time.Now().UTC().Truncate(24 * time.Hour)
	for i := range 130 {
		_, err := h.store.AppendDisplayItem(ctx, main.SessionID, session.DisplayItem{CreatedAt: midnight.Add(time.Minute), Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: fmt.Sprint(i), Status: "completed"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: "dated"}, followUpInput{Title: "work", OnFire: "report", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.enqueueTrigger(ctx, tr, "done"); err != nil {
		t.Fatal(err)
	}
	batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(batch) != 1 {
		t.Fatal(err)
	}
	review := batch[0].Review
	review.CreatedAt = midnight.Add(-time.Nanosecond)
	review.FinishedAt = midnight
	review.State = "reviewed"
	if err = h.catalog.SaveReviewBatch(ctx, batch, "queued"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		view               string
		day, events, turns int
	}{{"usage", 0, 1, 130}, {"board", 0, 0, 0}, {"board", -1, 1, 0}, {"usage", 1, 0, 0}} {
		start := midnight.AddDate(0, 0, tc.day)
		path := "/main-agent?view=" + tc.view + "&since=" + start.Format(time.RFC3339) + "&until=" + start.AddDate(0, 0, 1).Format(time.RFC3339)
		rec := httptest.NewRecorder()
		h.handleMainAgent(rec, httptest.NewRequest("GET", path, nil))
		var body struct {
			Data struct{ Events, Turns []json.RawMessage }
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || len(body.Data.Events) != tc.events || len(body.Data.Turns) != tc.turns {
			t.Fatalf("%s: %d events %d turns, HTTP %d", path, len(body.Data.Events), len(body.Data.Turns), rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.handleMainAgent(rec, httptest.NewRequest("GET", "/main-agent?view=usage&since=invalid", nil))
	if rec.Code != 400 {
		t.Fatal(rec.Code)
	}
}

func TestMainAgentReviewFailureKeepsPartialUsage(t *testing.T) {
	input := make(chan protocol.Event, 3)
	input <- protocol.Event{Type: protocol.EventTypeRequestRetry}
	input <- protocol.Event{Type: protocol.EventTypeError, Usage: &protocol.Usage{InputTokens: 17}}
	close(input)
	var result workspace.TriggerReview
	consumeReviewLimit(t.Context(), input, &result, 4096)
	if result.Error != "provider" || result.Retries != 1 || result.Usage.TotalTokens != 17 {
		t.Fatalf("%+v", result)
	}
}

func TestMainAgentMissingEvidenceIsIsolated(t *testing.T) {
	h, m, o := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	id := "session_tool:" + toolDigest(m.SessionID, m.TurnID) + ":second"
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn"}},
		{ID: id, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "automated followup"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "next"}},
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "next", Status: "completed", Usage: &protocol.Usage{TotalTokens: 888}}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, o.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"missing", id} {
		tr, _, err := h.registerTrigger(ctx, m, wire.RuntimeToolRequest{CallID: cmd}, followUpInput{taskInput: taskInput{TaskKey: "joint"}, Title: "verify", OnFire: "check", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{WatchSessionID: o.SessionID, BoundCommandID: cmd})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.enqueueTrigger(ctx, tr, "done"); err != nil {
			t.Fatal(err)
		}
	}
	b, err := h.catalog.NextReviewBatch(ctx, m.SessionID)
	if err != nil || len(b) != 2 {
		t.Fatal(err, len(b))
	}
	if b[0].BoundCommandID != "missing" {
		b[0], b[1] = b[1], b[0]
	}
	if err = h.processMainBatch(ctx, b); err != nil {
		t.Fatal(err)
	}
	v, err := h.catalog.Trigger(ctx, b[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Review.Execution == nil || v.Review.Execution.TotalTokens != 888 || v.Review.Error == "evidence" || b[0].Review.Error != "evidence" {
		t.Fatalf("bad receipts %+v %+v", b[0].Review, v.Review)
	}
}

func TestMainAgentDistinctMessagesToBusySession(t *testing.T) {
	h, main, target := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	h.workers.workers[main.SessionID] = newWorkerConnection(main.SessionID, main.Generation, nil, h.workers)
	for _, item := range []session.DisplayItem{
		{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "Send the two assignments separately to the same reviewer as yesterday."}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: main.TurnID}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, main.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	runtime, _ := h.registry.Get(target.SessionID)
	runtime.State = SessionStateRunning
	h.registry.Add(runtime)
	worker := h.workers.workers[target.SessionID]
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-worker.sendCh:
				code, msg := sessionlog.InputErrorDetails(sessionlog.ErrActiveTurn)
				worker.resolveInput(wire.InputResult{RequestID: message.InputRequest.RequestID, ErrorCode: code, Error: msg})
			}
		}
	}()
	for _, name := range []string{"review report", "check figures"} {
		if name == "check figures" {
			// A rejected item in the middle must not cancel an accepted sibling
			// or prevent a later independent assignment in the same turn.
			rejected := wire.RuntimeToolRequest{Name: "send_session_message", Namespace: "zotigo", CallID: "invalid", TurnID: main.TurnID, Arguments: json.RawMessage(`{"session_id":"sess_missing","text":"invalid"}`)}
			if _, err := h.executeRuntimeTool(ctx, main.SessionID, main.Generation, rejected); err == nil {
				t.Fatal("missing destination accepted")
			}
		}
		args, _ := json.Marshal(map[string]string{"session_id": target.SessionID, "text": name, "task_key": name, "task_goal": name})
		req := wire.RuntimeToolRequest{Name: "send_session_message", Namespace: "zotigo", CallID: name, TurnID: main.TurnID, Arguments: args}
		for range 2 {
			if _, err := h.executeRuntimeTool(ctx, main.SessionID, main.Generation, req); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := h.catalog.QueuedInputs(ctx, target.SessionID)
	if err != nil || len(rows) != 2 || rows[0].ID == rows[1].ID {
		t.Fatalf("expected one queued input per operation, got %v, %v", rows, err)
	}
	watches, err := h.catalog.ListTriggers(ctx, main.SessionID)
	if err != nil || len(watches) != 2 {
		t.Fatalf("expected two watches, got %v, %v", watches, err)
	}
	if watches[0].Review.TaskID == watches[1].Review.TaskID {
		t.Fatal("independent submissions shared a task")
	}
	links, total, err := h.catalog.RelatedTasks(ctx, main.SessionID, target.SessionID, "open", 5, 0)
	if err != nil || total != 2 || len(links) != 2 {
		t.Fatal(links, err)
	}
}

func TestMainAgentDisableWithQueuedWork(t *testing.T) {
	h, main, ordinary := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	const id = workerbase.MainSessionID
	h.workers.workers[id] = newWorkerConnection(id, main.Generation, nil, h.workers)
	for _, item := range []session.DisplayItem{
		{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "help"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: main.TurnID}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, id, item); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.AppendDisplayItem(ctx, ordinary.SessionID, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "turn"}}); err != nil {
		t.Fatal(err)
	}
	runtime, _ := h.registry.Get(ordinary.SessionID)
	runtime.State = SessionStateRunning
	h.registry.Add(runtime)
	target := h.workers.workers[ordinary.SessionID]
	go func() {
		select {
		case <-ctx.Done():
			return
		case message := <-target.sendCh:
			req := message.InputRequest
			code, msg := sessionlog.InputErrorDetails(sessionlog.ErrActiveTurn)
			target.resolveInput(wire.InputResult{RequestID: req.RequestID, ErrorCode: code, Error: msg})
		}
	}()
	args, _ := json.Marshal(map[string]string{"session_id": ordinary.SessionID, "text": "review results"})
	request := wire.RuntimeToolRequest{Name: "send_session_message", Namespace: "zotigo", CallID: "send", TurnID: main.TurnID, Arguments: args}
	for range 2 {
		result, err := h.executeRuntimeTool(ctx, id, main.Generation, request)
		if err != nil || !strings.Contains(result, "review_trigger_id") || !strings.Contains(result, `"notification_status":"requested"`) {
			t.Fatalf("cross-workspace dispatch: %s %v", result, err)
		}
	}
	pending, err := h.catalog.ListTriggers(ctx, id)
	if err != nil || len(pending) != 1 || pending[0].Review == nil {
		t.Fatalf("watches %+v %v", pending, err)
	}

	dest := ordinary.SessionID
	if err = h.catalog.QueueInput(ctx, dest, "userQueued", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	_ = h.dispatchQueuedInputs(dest, false, false)
	h.main.mu.Lock()
	h.main.settings.Enabled = false
	h.main.mu.Unlock()
	if _, err = h.store.AppendDisplayItem(ctx, dest, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed"}}); err != nil {
		t.Fatal(err)
	}

	go func() {
		select {
		case <-ctx.Done():
			return
		case message := <-target.sendCh:
			req := message.InputRequest
			command, err := sessionlog.AppendAcceptedInput(ctx, h.items, dest, req.Command)
			if err != nil {
				target.resolveInput(wire.InputResult{RequestID: req.RequestID, Error: err.Error()})
				return
			}
			target.resolveInput(wire.InputResult{RequestID: req.RequestID, Command: &command})
		}
	}()
	if err = h.dispatchQueuedInputs(dest, false, true); err != nil {
		t.Fatal(err)
	}
	rows, err := h.catalog.QueuedInputs(ctx, dest)
	if err != nil || len(rows) != 1 || rows[0].ID != "userQueued" || rows[0].State != "queued" {
		t.Fatal(rows, err)
	}
}

func TestMainAgentHomeDeleteGuard(t *testing.T) {
	h, m, _ := mainFixture(t, "http://127.0.0.1:1")
	org, err := h.catalog.GetSessionOrganization(t.Context(), m.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	h.main.settings.Enabled = false
	for _, tc := range []struct {
		fn         func(http.ResponseWriter, *http.Request, string)
		id, method string
	}{
		{h.handleProjectDeletePreview, *org.ProjectID, "GET"},
		{h.handleWorkspaceDeletePreview, m.WorkspaceID, "GET"},
		{h.handleProjectDelete, *org.ProjectID, "POST"},
		{h.handleWorkspaceDelete, m.WorkspaceID, "POST"},
	} {
		w := httptest.NewRecorder()
		tc.fn(w, httptest.NewRequest(tc.method, "/", strings.NewReader("{}")), tc.id)
		if w.Code != 409 || !strings.Contains(w.Body.String(), "Main Agent") {
			t.Fatalf("home delete %s %d %s", tc.id, w.Code, w.Body.String())
		}
	}
}
