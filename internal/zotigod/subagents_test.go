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

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/channels"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

type childFixture struct {
	h      *handler
	parent sessionToolCaller
	t      *testing.T
}

func newChildFixture(t *testing.T, respond http.HandlerFunc) *childFixture {
	t.Helper()
	h, parent := newSessionToolFixture(t)
	h.approvalOps = newSessionOperationLocks()
	server := httptest.NewServer(respond)
	t.Cleanup(server.Close)
	t.Cleanup(func() { h.subagents.stop(parent.SessionID, "", "") })
	profile := fmt.Sprintf("default_profile: review\nprofiles:\n  review:\n    provider: openai\n    model: reviewer\n    base_url: %s/v1\n    api_key: fixture\n", server.URL)
	if err := os.WriteFile(filepath.Join(parent.Stored.WorkingDirectory, "zotigo.yaml"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	return &childFixture{h, parent, t}
}

func (f *childFixture) call(name, callID string, args any) (string, error) {
	f.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, CallID: callID, TurnID: f.parent.TurnID, Arguments: raw}
	return f.h.executeRuntimeTool(f.t.Context(), f.parent.SessionID, f.parent.Generation, req)
}

func (f *childFixture) status(name, callID string, args any) childStatus {
	f.t.Helper()
	text, err := f.call(name, callID, args)
	if err != nil {
		f.t.Fatal(err)
	}
	var status childStatus
	if err = json.Unmarshal([]byte(text), &status); err != nil {
		f.t.Fatal(err)
	}
	return status
}

func writeChildReport(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"id\":\"response\",\"model\":\"reviewer\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\n", text)
	fmt.Fprint(w, "data: {\"id\":\"response\",\"model\":\"reviewer\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}

func TestManagedChildReviewLoop(t *testing.T) {
	var calls atomic.Int32
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []json.RawMessage
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Model != "reviewer" || len(req.Tools) != 4 {
			t.Errorf("wrong model or tool count: %s %d", req.Model, len(req.Tools))
		}
		for _, tool := range req.Tools {
			switch tool.Function.Name {
			case "read_file", "grep", "glob", "web_fetch":
			default:
				t.Errorf("unexpected child capability %s", tool.Function.Name)
			}
		}
		round := calls.Add(1)
		if round > 1 && !strings.Contains(fmt.Sprint(string(req.Messages[len(req.Messages)-2])), fmt.Sprintf("report-%d", round-1)) {
			t.Error("previous review missing from context")
		}
		writeChildReport(w, fmt.Sprintf("report-%d", round))
	})
	args := spawnInput{Name: "reviewer", Profile: "review", Message: "review initial changes"}
	first := f.status("spawn_subagent", "start", args)
	if first.ID == "" || first.Status != "running" || first.Mode != "read_only" || first.Profile != "review" {
		t.Fatal(first)
	}
	if again := f.status("spawn_subagent", "start", args); again != first {
		t.Fatalf("replayed spawn changed result: %+v", again)
	}
	args.Message = "changed"
	if _, err := f.call("spawn_subagent", "start", args); err == nil {
		t.Fatal("accepted conflicting replay")
	}
	id := map[string]string{"subagent_id": first.ID}
	for round := 1; round <= maxChildRuns; round++ {
		if round > 1 {
			next := map[string]string{"subagent_id": first.ID, "message": fmt.Sprintf("review fix %d", round)}
			call := fmt.Sprintf("send-%d", round)
			f.status("send_subagent_message", call, next)
			f.status("send_subagent_message", call, next)
		}
		result := f.status("wait_subagent", "wait", id)
		if result.Round != round || result.Status != "completed" || result.Report != fmt.Sprintf("report-%d", round) {
			t.Fatalf("round %d: %+v", round, result)
		}
	}
	if _, err := f.call("send_subagent_message", "overflow", map[string]string{"subagent_id": first.ID, "message": "again"}); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("round cap not enforced: %v", err)
	}
	if calls.Load() != maxChildRuns {
		t.Fatal(calls.Load())
	}
	agents, err := f.call("list_subagents", "list", struct{}{})
	if err != nil || !strings.Contains(agents, first.ID) || strings.Contains(agents, "report-") {
		t.Fatalf("%s %v", agents, err)
	}
	rows, err := f.h.store.List(t.Context(), session.ListFilter{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("child leaked into sessions: %d %v", len(rows), err)
	}
	items, _, err := f.h.items.LoadItems(t.Context(), f.parent.SessionID)
	if err != nil || items[len(items)-1].Subagent.Status != "completed" {
		t.Fatal("missing timeline result", err)
	}
	round := 0
	for _, item := range items {
		if item.Subagent == nil {
			continue
		}
		event := publicDisplaySubagent(item.Subagent)
		if strings.HasPrefix(item.ID, "child_start_") {
			round++
		}
		if event.SubagentID != first.ID || event.Round != round {
			t.Fatalf("unexpected child identity at round %d: %+v", round, event)
		}
	}
	if round != maxChildRuns {
		t.Fatal(round)
	}
	if closed := f.status("close_subagent", "end", id); closed.Status != "closed" {
		t.Fatal(closed)
	}
	if _, err := f.call("send_subagent_message", "late", map[string]string{"subagent_id": first.ID, "message": "retry"}); err == nil {
		t.Fatal("resumed closed child")
	}
}

func TestManagedChildCancellation(t *testing.T) {
	started := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		select {
		case <-r.Context().Done():
			stopped <- struct{}{}
		case <-time.After(10 * time.Second):
			t.Error("provider request outlived parent")
		}
	})
	var ids []string
	for _, name := range []string{"one", "two"} {
		status := f.status("spawn_subagent", name, spawnInput{Name: name, Profile: "review", Message: "work"})
		ids = append(ids, status.ID)
	}
	for range ids {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("children did not run concurrently")
		}
	}
	text, err := f.call("wait_subagent", "poll", map[string]any{"subagent_ids": ids, "timeout_ms": 1})
	if err != nil || strings.Count(text, "running") != 2 {
		t.Fatalf("poll: %s %v", text, err)
	}
	if _, err = f.call("send_subagent_message", "busy", map[string]string{"subagent_id": ids[0], "message": "overlap"}); err == nil {
		t.Fatal("accepted overlapping round")
	}
	f.status("close_subagent", "close", map[string]string{"subagent_id": ids[0]})
	if s := f.status("wait_subagent", "probe", map[string]any{"subagent_id": ids[1], "timeout_ms": 0}); s.Status != "running" {
		t.Fatal(s)
	}
	f.h.subagents.stop(f.parent.SessionID, f.parent.Generation, f.parent.TurnID)
	for range ids {
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("request not cancelled")
		}
	}
	if _, err := f.call("wait_subagent", "lost", map[string]string{"subagent_id": ids[1]}); err == nil {
		t.Fatal("stale child remained addressable")
	}
}

func TestManagedChildAuthorizationAndInput(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "ok") })
	for _, input := range []map[string]string{
		{"name": "review", "message": "review", "profile": "unknown"},
		{"name": "review", "message": "review", "agent": "bad"},
		{"name": "review", "message": "review", "workspace_id": "elsewhere"},
		{"name": "review", "message": "review", "mode": "admin"},
		{"name": "review", "message": "  "},
	} {
		if _, err := f.call("spawn_subagent", "invalid", input); err == nil {
			t.Fatal(input)
		}
	}
	f.parent.Generation = "stale"
	if _, err := f.call("list_subagents", "list", struct{}{}); err == nil {
		t.Fatal("stale worker accepted")
	}
	f.parent.Generation = "generation"
	for idx, origin := range []string{"session_tool:parent:command", "trigger:unknown", "channel:untrusted"} {
		next := fmt.Sprintf("turn-%d", idx)
		for _, item := range []session.DisplayItem{
			{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: f.parent.TurnID}},
			{ID: origin, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage}},
			{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: next}},
		} {
			if _, err := f.h.store.AppendDisplayItem(t.Context(), f.parent.SessionID, item); err != nil {
				t.Fatal(err)
			}
		}
		f.parent.TurnID = next
		_, err := f.call("list_subagents", "list", struct{}{})
		if (err == nil) != (idx == 0) {
			t.Fatalf("origin %s, error %v", origin, err)
		}
		if _, err := f.call("create_session", "create", struct{}{}); err == nil {
			t.Fatal("delegation scope was widened")
		}
	}
}

func TestManagedChildReportPages(t *testing.T) {
	done := make(chan struct{})
	close(done)
	text := strings.Repeat("简", childReportPage)
	group := childGroup{ctx: context.Background(), children: map[string]*childAgent{"id": {done: done, status: childStatus{Report: text}}}}
	var joined string
	for {
		page, err := group.wait(t.Context(), waitInput{ID: "id", Offset: len(joined)}, "", childWaitKey{})
		if err != nil {
			t.Fatal(err)
		}
		result := page.(childStatus)
		joined += result.Report
		if result.NextOffset == 0 {
			break
		}
		if result.NextOffset != len(joined) {
			t.Fatal("unexpected byte cursor")
		}
	}
	if text != joined {
		t.Fatal("lost report content")
	}
	if _, err := group.wait(t.Context(), waitInput{ID: "id", Offset: 1}, "", childWaitKey{}); err == nil {
		t.Fatal("accepted mid-rune offset")
	}
}

func TestManagedChildUnavailableCodexFailsCleanly(t *testing.T) {
	manager := childManager{}
	child, err := manager.open(t.Context(), Session{Agent: "codex"}, session.PromptConfig{}, "read_only", "")
	if err == nil || child != nil {
		t.Fatalf("unexpected child %v, err %v", child, err)
	}
}

func TestManagedChildQuotaAndReplay(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "ok") })
	args := spawnInput{Name: "review", Profile: "review", Message: "review"}
	first := f.status("spawn_subagent", "first", args)
	f.status("wait_subagent", "wait", map[string]string{"subagent_id": first.ID})
	for i := 1; i < maxChildren; i++ {
		f.status("spawn_subagent", fmt.Sprint(i), args)
	}
	if _, err := f.call("spawn_subagent", "overflow", args); err == nil {
		t.Fatal("concurrency limit ignored")
	}
	f.status("close_subagent", "close", map[string]string{"subagent_id": first.ID})
	f.status("spawn_subagent", "replacement", args)
	f.h.subagents.stop(f.parent.SessionID, "", "")
	if _, err := f.call("spawn_subagent", "first", args); err == nil {
		t.Fatal("replayed a previous call with no live runtime")
	}
}

func TestDelegationRejectsMixedIDs(t *testing.T) {
	f := newChildFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected child call") })
	for _, tc := range []struct {
		name string
		args map[string]any
		hint string
	}{
		{"send_session_message", map[string]any{"session_id": "subagent_fake", "text": "hi"}, "send_subagent_message"},
		{"send_message", map[string]any{"subagent_id": "subagent_fake", "message": "hi"}, "send_subagent_message"},
		{"send_subagent_message", map[string]any{"subagent_id": "sess_fake", "message": "hi"}, "send_session_message"},
		{"send_subagent_message", map[string]any{"session_id": "sess_fake", "text": "hi"}, "send_session_message"},
		{"wait_subagent", map[string]any{"subagent_ids": []string{"subagent_fake", "sess_fake"}}, "watch_session"},
		{"watch_session", map[string]any{"session_id": "subagent_fake"}, "wait_subagent"},
	} {
		if _, err := f.call(tc.name, "mixed", tc.args); err == nil || !strings.Contains(err.Error(), tc.hint) {
			t.Errorf("%s: expected hint %s, got %v", tc.name, tc.hint, err)
		}
	}
}

func (f *childFixture) pendingApproval() *session.DisplayApproval {
	f.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		items, _, err := f.h.items.LoadItems(f.t.Context(), f.parent.SessionID)
		if err != nil {
			f.t.Fatal(err)
		}
		for _, item := range items {
			if item.Type == session.DisplayItemApprovalRequest && item.Approval != nil {
				req, _ := sessionlog.ApprovalFromItems(f.parent.SessionID, item.Approval.ID, items)
				if req.Status == sessionlog.ApprovalStatusPending {
					return item.Approval
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("missing child approval")
	return nil
}

func (f *childFixture) decide(req *session.DisplayApproval, allow bool) int {
	f.t.Helper()
	body := fmt.Sprintf(`{"decisions":[{"tool_call_id":%q,"approved":%t}]}`, req.Pending[0].ToolCallID, allow)
	w := httptest.NewRecorder()
	f.h.handleApprovalDecision(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), f.parent.SessionID, req.ID)
	return w.Code
}

func TestManagedChildWorkdirApproval(t *testing.T) {
	var requests atomic.Int32
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		writeChildReport(w, "verified")
	})
	root := f.parent.Stored.WorkingDirectory
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	args := spawnInput{Name: "reviewer", Message: "review", Profile: "review", WorkDir: "link"}
	for _, name := range []string{"deny", "close", "timeout", "allow"} {
		timeout := 30000
		if name == "timeout" {
			timeout = 1000
		}
		args.TimeoutMS = &timeout
		start := f.status("spawn_subagent", name, args)
		id := map[string]string{"subagent_id": start.ID}
		req := f.pendingApproval()
		if req.Pending[0].Source != "subagent:reviewer" || !strings.Contains(req.Pending[0].Arguments, outside) || requests.Load() != 0 {
			t.Fatal(req, requests.Load())
		}
		if s := f.status("wait_subagent", "poll", map[string]any{"subagent_id": start.ID, "timeout_ms": 0}); s.Status != "waiting_approval" {
			t.Fatal(s)
		}
		switch name {
		case "close":
			f.status("close_subagent", "close-agent", id)
		case "timeout":
		default:
			if code := f.decide(req, name == "allow"); code != 200 {
				t.Fatal(code)
			}
		}
		result := f.status("wait_subagent", "wait", id)
		if code := f.decide(req, true); code != 409 {
			t.Fatalf("late approval accepted: %d", code)
		}
		switch name {
		case "allow":
			if result.Status != "completed" || requests.Load() != 1 || result.Report != "verified" || !strings.HasPrefix(result.ReportPath, filepath.Join(root, "artifacts", "subagent-reports")) {
				t.Fatal(result, requests.Load())
			}
		case "deny":
			if result.Status != "failed" || !strings.Contains(result.Error, "denied") {
				t.Fatal(result)
			}
		case "timeout":
			if result.Status != "failed" || !strings.Contains(result.Error, "deadline") {
				t.Fatal(result)
			}
		case "close":
			if result.Status != "closed" {
				t.Fatal(result)
			}
		}
	}
}

func TestManagedChildReportAndTimeout(t *testing.T) {
	report := strings.Repeat("复查", 5000)
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, report) })
	args := spawnInput{Name: "reviewer", Profile: "review", Message: "review"}
	for _, ms := range []int{-1, 0, 3600001} {
		args.TimeoutMS = &ms
		if _, err := f.call("spawn_subagent", "bad", args); err == nil {
			t.Fatal(ms)
		}
	}
	args.TimeoutMS = nil
	for _, dir := range []string{"missing", "zotigo.yaml"} {
		args.WorkDir = dir
		if _, err := f.call("spawn_subagent", "bad-dir", args); err == nil {
			t.Fatal(dir)
		}
	}
	root := f.parent.Stored.WorkingDirectory
	args.WorkDir = "artifacts"
	start := f.status("spawn_subagent", "start", args)
	if start.TimeoutMS != 1800000 {
		t.Fatal(start)
	}
	id := map[string]string{"subagent_id": start.ID}
	result := f.status("wait_subagent", "read", id)
	data, err := os.ReadFile(result.ReportPath)
	if err != nil || string(data) != report || result.NextOffset == 0 || result.ReportError != "" {
		t.Fatal(result.Status, result.ReportPath, result.ReportError, err)
	}
	f.status("close_subagent", "close", id)
	if _, err := os.Stat(result.ReportPath); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "artifacts", "subagent-reports")
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Symlink(other, dir); err != nil {
		t.Fatal(err)
	}
	start = f.status("spawn_subagent", "blocked", args)
	result = f.status("wait_subagent", "read2", map[string]string{"subagent_id": start.ID})
	if result.Status != "completed" || result.ReportError == "" || result.ReportPath != "" || result.Report == "" {
		t.Fatal("report save failure lost result", result.Status, result.Error)
	}
	entries, err := os.ReadDir(other)
	if err != nil || len(entries) > 0 {
		t.Fatal(entries, err)
	}
}

func TestManagedChildStopWithParentApproval(t *testing.T) {
	f := newChildFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected runtime") })
	f.status("spawn_subagent", "start", spawnInput{Name: "review", Profile: "review", Message: "review", WorkDir: t.TempDir()})
	child := f.pendingApproval()
	parent := &session.DisplayApproval{ID: "apr_parent", TurnID: f.parent.TurnID, Pending: []session.DisplayPendingApproval{{ToolCallID: "write", ToolName: "write_file", Arguments: "{}"}}}
	if _, err := f.h.store.AppendDisplayItem(t.Context(), f.parent.SessionID, session.DisplayItem{Type: session.DisplayItemApprovalRequest, Approval: parent}); err != nil {
		t.Fatal(err)
	}
	worker := f.h.workers.workers[f.parent.SessionID]
	f.h.workers.approvalWait = time.Second
	go func() {
		for _, reject := range []bool{true, false} {
			select {
			case <-t.Context().Done():
				return
			case msg := <-worker.sendCh:
				d := msg.ApprovalDecision
				if d == nil || d.ApprovalID != parent.ID || !d.StopTurn || len(d.Decisions) != 1 || d.Decisions[0].Approved || d.Decisions[0].ToolCallID != "write" {
					t.Error("missing parent denial")
					return
				}
				result := wire.ApprovalResult{RequestID: d.RequestID, Approval: &wire.ApprovalRequest{ID: parent.ID}}
				if reject {
					result.Error = "try again"
				}
				worker.resolveApproval(result)
			}
		}
	}()
	for _, want := range []int{409, 200} {
		body := fmt.Sprintf(`{"stop_turn":true,"decisions":[{"tool_call_id":%q,"approved":false}]}`, child.Pending[0].ToolCallID)
		w := httptest.NewRecorder()
		f.h.handleApprovalDecision(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), f.parent.SessionID, child.ID)
		if w.Code != want {
			t.Fatalf("stop returned %d, want %d: %s", w.Code, want, w.Body.String())
		}
	}
}

func TestManagedChildStopFromPausedApproval(t *testing.T) {
	f := newChildFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected runtime") })
	id := f.parent.SessionID
	f.h.inputStopTimeout = time.Second
	if _, err := f.h.registry.Start(id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.registry.MarkRunning(id); err != nil {
		t.Fatal(err)
	}
	child := f.status("spawn_subagent", "start", spawnInput{Name: "review", Profile: "review", Message: "review", WorkDir: t.TempDir()})
	req := f.pendingApproval()
	f.h.reconcileHumanRequestState(id)
	if live, _ := f.h.registry.Get(id); live.State != SessionStatePaused {
		t.Fatal(live.State)
	}
	body := fmt.Sprintf(`{"stop_turn":true,"decisions":[{"tool_call_id":%q,"approved":false}]}`, child.ID)
	w := httptest.NewRecorder()
	f.h.handleApprovalDecision(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), id, req.ID)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	select {
	case msg := <-f.h.workers.workers[id].sendCh:
		if msg.Command == nil || msg.Command.Type != wire.CommandPause {
			t.Fatal("missing pause")
		}
	default:
		t.Fatal("no stop request")
	}
	if live, _ := f.h.registry.Get(id); live.State != SessionStatePausing {
		t.Fatal(live.State)
	}
	f.status("close_subagent", "close", map[string]string{"subagent_id": child.ID})
}

func TestStandaloneSubagents(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "ok") })
	ctx := t.Context()
	if err := f.h.catalog.RemoveSessionOrganization(ctx, f.parent.SessionID); err != nil {
		t.Fatal(err)
	}
	stored, err := f.h.store.Get(ctx, f.parent.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	stored.Capabilities.SessionToolsVersion = 0
	if err = f.h.store.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := f.call("list_sessions", "history", struct{}{}); err == nil {
		t.Fatal("unexpected history access")
	}
	for i := range 2 {
		if i == 1 {
			if _, err := f.h.catalog.EnsureSessionOrganization(ctx, f.parent.SessionID); err != nil {
				t.Fatal(err)
			}
		}
		child := f.status("spawn_subagent", fmt.Sprint(i), spawnInput{Name: "review", Profile: "review", Message: "test"})
		done := f.status("wait_subagent", "wait", map[string]string{"subagent_id": child.ID})
		if done.Status != "completed" || !strings.HasPrefix(done.ReportPath, filepath.Join(stored.WorkingDirectory, "artifacts", "subagent-reports")+string(os.PathSeparator)) {
			t.Fatalf("%+v", done)
		}
	}
}

func TestChannelSubagentAuthorization(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(data), "request_context") || !strings.Contains(string(data), "member") {
			t.Error("missing Channel actor context")
		}
		if strings.Contains(string(data), "channel_read_messages") {
			t.Error("child prompted to use unavailable Channel tools")
		}
		writeChildReport(w, "ok")
	})
	ctx := t.Context()
	store, err := channels.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	conn, err := store.PutConnection(ctx, channels.Connection{ID: "bot", Provider: channels.ProviderFeishu, AppID: "app", Enabled: true, OwnerSenderIDs: []string{"owner"}})
	if err != nil {
		t.Fatal(err)
	}
	conv, err := store.EnsureConversation(ctx, conn.ID, "chat", "group", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conv.Enabled, conv.SessionID, conv.WorkspaceID, conv.SenderPolicy = true, f.parent.SessionID, f.parent.WorkspaceID, channels.SenderPolicyAll
	if conv, err = store.PutConversation(ctx, conv); err != nil {
		t.Fatal(err)
	}
	f.h.channels = channels.NewService(store, nil, nil, nil)
	stored, err := f.h.store.Get(ctx, f.parent.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	stored.Capabilities.ChannelToolsVersion = 1
	if err = f.h.store.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	origin := &protocol.RequestContext{Source: channels.ProviderFeishu, ConnectionID: conn.ID, ConversationID: conv.ID, ExternalConversation: "chat", Actor: protocol.RequestActor{ID: "member"}}
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: f.parent.TurnID}},
		{ID: "channel:bot:message", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, RequestContext: origin}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "channel-turn"}},
	} {
		if _, err = f.h.store.AppendDisplayItem(ctx, f.parent.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	f.parent.TurnID = "channel-turn"
	args := spawnInput{Name: "review", Profile: "review", Message: "test", WorkDir: t.TempDir()}
	if _, err = f.call("spawn_subagent", "outside", args); err == nil {
		t.Fatal("Channel child escaped workspace")
	}
	args.WorkDir = ""
	child := f.status("spawn_subagent", "spawn", args)
	id := map[string]string{"subagent_id": child.ID}
	if done := f.status("wait_subagent", "wait", id); done.Status != "completed" {
		t.Fatalf("%+v", done)
	}
	next := map[string]string{"subagent_id": child.ID, "message": "again"}
	if status := f.status("send_subagent_message", "review", next); status.Round != 2 {
		t.Fatal(status)
	}
	f.status("wait_subagent", "again", id)
	other := origin.Clone()
	other.Actor.ID = "different"
	f.nextTurn("channel:bot:other", "other-turn", other)
	if list, err := f.call("list_subagents", "list", struct{}{}); err != nil || strings.Contains(list, child.ID) {
		t.Fatalf("another sender saw children %s %v", list, err)
	}
	if _, err := f.call("wait_subagent", "foreign", id); err == nil {
		t.Fatal("another sender could read the report")
	}
	f.nextTurn("channel:bot:back", "back-turn", origin)
	f.status("wait_subagent", "owner-wait", id)
	conv.Enabled = false
	if _, err = store.PutConversation(ctx, conv); err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]any{"spawn_subagent": args, "wait_subagent": id, "list_subagents": struct{}{}, "send_subagent_message": next, "close_subagent": id} {
		if _, err = f.call(name, "denied", input); err == nil {
			t.Fatal("revoked Channel allowed " + name)
		}
	}
}

func (f *childFixture) nextTurn(inputID, turn string, origin *protocol.RequestContext) {
	f.t.Helper()
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: f.parent.TurnID}},
		{ID: inputID, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, RequestContext: origin}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: turn}},
	} {
		if _, err := f.h.store.AppendDisplayItem(f.t.Context(), f.parent.SessionID, item); err != nil {
			f.t.Fatal(err)
		}
	}
	f.parent.TurnID = turn
}

func TestReviewerAcrossParentTurns(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), "review again") && !strings.Contains(string(data), "prior report") {
			t.Error("lost child history")
		}
		writeChildReport(w, "prior report")
	})
	first := f.status("spawn_subagent", "same-call", spawnInput{Name: "reviewer", Profile: "review", Message: "first"})
	id := map[string]string{"subagent_id": first.ID}
	if got := f.status("wait_subagent", "wait", id); got.Status != "completed" {
		t.Fatal(got)
	}
	f.h.subagents.stop(f.parent.SessionID, f.parent.Generation, "")
	f.nextTurn("next", "second", nil)
	if list, err := f.call("list_subagents", "list", struct{}{}); err != nil || !strings.Contains(list, first.ID) {
		t.Fatalf("lost reviewer %s %v", list, err)
	}
	next := map[string]string{"subagent_id": first.ID, "message": "review again"}
	f.status("send_subagent_message", "same-call", next)
	if got := f.status("wait_subagent", "wait", id); got.Status != "completed" || got.Round != 2 {
		t.Fatal(got)
	}
	f.nextTurn("session_tool:other:command", "third", nil)
	for name, args := range map[string]any{"close_subagent": id, "wait_subagent": id, "send_subagent_message": next} {
		if _, err := f.call(name, "foreign", args); err == nil {
			t.Fatal("delegated task accessed local child", name)
		}
	}
}

func TestReviewerIdleExpiry(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	first := f.status("spawn_subagent", "start", spawnInput{Name: "reviewer", Profile: "review", Message: "first"})
	id := map[string]string{"subagent_id": first.ID}
	f.status("wait_subagent", "wait", id)
	group := f.h.subagents.group(f.parent.SessionID, false)
	if group.expire(time.Now().Add(59*time.Minute)) || !group.expire(time.Now().Add(61*time.Minute)) {
		t.Fatal("incorrect idle expiry")
	}
	if _, err := f.call("wait_subagent", "expired", id); err == nil {
		t.Fatal("expired child was visible")
	}
}

func TestCompletedDelegatedChildrenReleaseQuota(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	f.nextTurn("session_tool:other:cmd", "delegated", nil)
	args := spawnInput{Name: "test", Message: "check", Profile: "review"}
	for i := 0; i < 6; i++ {
		child := f.status("spawn_subagent", fmt.Sprint(i), args)
		if s := f.status("wait_subagent", "wait", map[string]string{"subagent_id": child.ID}); s.Status != "completed" {
			t.Fatal(s)
		}
	}
	f.h.subagents.retire(f.parent.SessionID, f.parent.Generation, "delegated", true)
	f.nextTurn("local-request", "local", nil)
	items, err := f.call("list_subagents", "list", struct{}{})
	if err != nil || strings.Contains(items, "subagent_id") {
		t.Fatal(items, err)
	}
	_, err = f.call("spawn_subagent", "new", args)
	if err != nil {
		t.Fatalf("visible=%s ; spawn failed: %v", items, err)
	}
}

func TestDetachedChildBlocksSessionChanges(t *testing.T) {
	stop := make(chan struct{})
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	defer close(stop)
	f.status("spawn_subagent", "launch", spawnInput{Name: "test", Message: "check", Profile: "review", Background: true})
	h, id := f.h, f.parent.SessionID
	if _, err := h.store.AppendDisplayItem(t.Context(), id, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: f.parent.TurnID}}); err != nil {
		t.Fatal(err)
	}
	h.subagents.retire(id, f.parent.Generation, f.parent.TurnID, true)
	release, blocked, err := h.lockWorkspaceSessions(t.Context(), f.parent.WorkspaceID)
	release()
	if !blocked || err != nil {
		t.Errorf("workspace removal blocked=%t err=%v", blocked, err)
	}
	rec := httptest.NewRecorder()
	h.handleSessionApprovalPolicy(rec, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"approval_policy":"manual"}`)), id)
	if rec.Code != http.StatusConflict {
		t.Errorf("approval change status=%d %s", rec.Code, rec.Body)
	}
}
func TestBackgroundRoundUsage(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"report\",\"model\":\"reviewer\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":3,\"total_tokens\":14}}\n\ndata: [DONE]\n\n")
	})
	child := f.status("spawn_subagent", "launch", spawnInput{Name: "test", Message: "check", Profile: "review", Background: true})
	f.status("wait_subagent", "wait", map[string]string{"subagent_id": child.ID})
	activity, err := f.h.store.(*session.FileStore).UsageActivity(t.Context(), session.UsageFilter{Location: time.UTC})
	if err != nil || activity.AllTime.Total != 14 || activity.AllTime.Turns != 1 {
		t.Fatalf("background usage %+v err=%v", activity.AllTime, err)
	}
	if usage := sessionlog.ManagedChildUsage(f.h.items, f.parent.SessionID, f.parent.TurnID); usage != (protocol.Usage{}) {
		t.Fatalf("counted again on parent: %+v", usage)
	}
}
