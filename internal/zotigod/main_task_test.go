package zotigod

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"

	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestBoardUsesLatestActivityInWindow(t *testing.T) {
	start := time.Date(2026, 5, 4, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	history := map[string][]workspace.MainTask{"a": {
		{Version: 3, State: "cancelled", CreatedAt: end, Instruction: "private"},
		{Version: 2, CreatedAt: start},
		{Version: 1, CreatedAt: start.Add(-time.Hour)},
	}}
	receipts := []workspace.Trigger{{Review: &workspace.TriggerReview{TaskID: "a", CreatedAt: end}}}
	check := func(want time.Time) {
		t.Helper()
		rows := boardTasks(history, receipts, start, end)["a"]
		if len(rows) != 1 || rows[0].Version != 3 || rows[0].State != "cancelled" ||
			rows[0].Instruction != "" || !rows[0].BoardAt.Equal(want) {
			t.Fatalf("wrong board row: %+v", rows)
		}
	}
	check(start)
	receipts[0].Review.CreatedAt = start.Add(time.Hour)
	check(start.Add(time.Hour))
}

func TestMainTaskRevisions(t *testing.T) {
	h, m, o := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	register := func(id string, in taskInput) workspace.Trigger {
		tr, _, err := h.registerTrigger(ctx, m, wire.RuntimeToolRequest{CallID: id}, followUpInput{taskInput: in, Title: id, OnFire: "check", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	m.Instruction = "original A and B"
	a, b := register("a", taskInput{}), register("b", taskInput{})
	if a.Review.TaskID == b.Review.TaskID || a.Review.TaskID == m.TurnID {
		t.Fatal("unrelated goals merged")
	}
	if register("a", taskInput{}).Review.TaskID != a.Review.TaskID {
		t.Fatal("unstable replay")
	}
	m.TurnID = "correction"
	m.Instruction = "fix A only"
	req := wire.RuntimeToolRequest{CallID: "revision", Arguments: json.RawMessage(fmt.Sprintf(`{"action":"revise","task_id":%q,"task_version":1,"task_goal":"new A","acceptance":"logs","notify":true}`, a.Review.TaskID))}
	if _, err := h.updateMainTask(ctx, o, req); err == nil {
		t.Fatal("ordinary caller revised task")
	}
	for range 2 {
		next, err := h.updateMainTask(ctx, m, req)
		if err != nil || next.Version != 2 || next.Acceptance != "logs" {
			t.Fatal(next, err)
		}
	}
	req.CallID = "competing"
	if _, err := h.updateMainTask(ctx, m, req); err == nil {
		t.Fatal("stale revision accepted")
	}
	if h.validateTask(ctx, m, taskInput{TaskID: a.Review.TaskID, TaskVersion: 1}) == nil {
		t.Fatal("stale dispatch")
	}
	pending, err := h.catalog.AttentionReceipts(ctx, m.SessionID)
	if err != nil || len(pending) != 2 {
		t.Fatal("missing revised task awaiting work", pending, err)
	}
	next := register("new", taskInput{TaskID: a.Review.TaskID, TaskVersion: 2})
	fire := func(tr workspace.Trigger, text string) {
		if _, err := h.enqueueTrigger(ctx, tr, text); err != nil {
			t.Fatal(err)
		}
	}
	fire(a, "late")
	fire(next, "current")
	batch, err := h.catalog.NextReviewBatch(ctx, m.SessionID)
	if err != nil || len(batch) != 1 || batch[0].ID != a.ID {
		t.Fatal("mixed versions", err)
	}
	// Simulate an evaluator that read v1 before a concurrent edit committed.
	// A claim must still revalidate against the latest task in its transaction.
	claim, review := batch[0], *batch[0].Review
	review.State, review.SessionID = "running", "stale-review"
	claim.Review = &review
	if err := h.catalog.SaveReviewBatch(ctx, []workspace.Trigger{claim}, "queued"); !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("expected stale claim to conflict, got %v", err)
	}
	if err = h.processMainBatch(ctx, batch); err != nil || batch[0].Review.State != "recorded" || batch[0].Review.Calls != 0 {
		t.Fatal("obsolete inference", err)
	}
	h.main.settings.ReviewEnabled = false
	batch, err = h.catalog.NextReviewBatch(ctx, m.SessionID)
	if err != nil || len(batch) != 1 {
		t.Fatal(err)
	}
	if err = h.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	attention, err := h.catalog.AttentionReceipts(ctx, m.SessionID)
	// Only B is still waiting. A was recorded without review or pending delivery.
	if err != nil || len(attention) != 1 || attention[0].ID != b.ID {
		t.Fatal(attention, err)
	}
	rec := httptest.NewRecorder()
	h.handleMainAgent(rec, httptest.NewRequest("GET", "/main-agent?view=task&task_id="+a.Review.TaskID, nil))
	for _, want := range []string{"original A and B", "fix A only", "new A", "late", "current"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatal(rec.Body.String())
		}
	}
	if strings.Contains(rec.Body.String(), b.ID) {
		t.Fatal("unrelated trigger")
	}
	result, err := h.listTriggers(ctx, m, wire.RuntimeToolRequest{Arguments: json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, a.Review.TaskID))})
	if err != nil || !strings.Contains(fmt.Sprint(result), "untrusted_callback:current") || strings.Contains(fmt.Sprint(result), "late") {
		t.Fatal(result, err)
	}
	req.Arguments = json.RawMessage(fmt.Sprintf(`{"action":"cancel","task_id":%q,"task_version":2}`, a.Review.TaskID))
	if _, err = h.updateMainTask(ctx, m, req); err != nil {
		t.Fatal(err)
	}
	attention, err = h.catalog.AttentionReceipts(ctx, m.SessionID)
	if err != nil || len(attention) != 1 || attention[0].ID != b.ID {
		t.Fatal(attention, err)
	}
}

func TestMainTaskPendingDecisions(t *testing.T) {
	h, _, target := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	id := target.SessionID
	turn := &session.DisplayTurn{ID: "check"}
	approval := &session.DisplayApproval{ID: "confirm", TurnID: turn.ID}
	input := &session.DisplayInteraction{ID: "question", TurnID: turn.ID, IsBlocking: true}
	for _, step := range []struct {
		item     session.DisplayItem
		activity string
	}{
		{session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: turn}, "busy"},
		{session.DisplayItem{Type: session.DisplayItemApprovalRequest, Turn: turn, Approval: approval}, "approval"},
		{session.DisplayItem{Type: session.DisplayItemApprovalDecision, Turn: turn, Approval: approval}, "busy"},
		{session.DisplayItem{Type: session.DisplayItemInteractionRequest, Turn: turn, Interaction: input}, "input"},
		{session.DisplayItem{Type: session.DisplayItemInteractionResponse, Turn: turn, Interaction: input}, "busy"},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, id, step.item); err != nil {
			t.Fatal(err)
		}
		if got := h.mainWorkerActivity(ctx, id); got != step.activity {
			t.Fatalf("after %s: got %q, want %q", step.item.Type, got, step.activity)
		}
	}
}

func TestMainTaskRevisionDay(t *testing.T) {
	h, m, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	tr, _, err := h.registerTrigger(ctx, m, wire.RuntimeToolRequest{CallID: "first"}, followUpInput{Title: "A", OnFire: "review", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	next := workspace.MainTask{ID: tr.Review.TaskID, Version: 2, State: "active", SourceTurn: "another", Goal: "new", CreatedAt: day, Operation: "second"}
	if _, err = h.catalog.ReviseMainTask(ctx, m.SessionID, next); err != nil {
		t.Fatal(err)
	}
	found, err := h.catalog.ReviewHistory(ctx, m.SessionID, day, day.Add(24*time.Hour), false)
	if err != nil || len(found) != 1 || found[0].ID != tr.ID {
		t.Fatal(found, err)
	}
	usage, err := h.catalog.ReviewHistory(ctx, m.SessionID, day, day.Add(24*time.Hour), true)
	if err != nil || len(usage) != 0 {
		t.Fatal("revision alone invented usage", usage, err)
	}
}

func TestMainTaskVerdict(t *testing.T) {
	for text, want := range map[string]string{"BLOCKED\nmissing logs": "blocked", "NEEDS_USER\napproval": "needs_user", "VERIFIED\npass": "verified", "VERIFIED": "uncertain", "free text": "uncertain"} {
		if got, _, _ := reviewAssessment(workspace.MainTask{}, text, false); got != want {
			t.Fatal(text, got)
		}
	}
}

func TestUserTaskDecision(t *testing.T) {
	h, m, _ := mainFixture(t, "http://127.0.0.1:1")
	tr, _, err := h.registerTrigger(t.Context(), m, wire.RuntimeToolRequest{CallID: "test-decision"}, followUpInput{taskInput: taskInput{TaskTitle: "install", TaskGoal: "install and verify", CompletionMode: "user", Notify: true, NotifyWhen: "if ok"}, Title: "test", OnFire: "check", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	id := tr.Review.TaskID
	decide := func(action string, v, code int) {
		w := httptest.NewRecorder()
		h.handleTaskDecision(w, httptest.NewRequest("POST", "/main-agent/task", strings.NewReader(fmt.Sprintf(`{"task_id":%q,"task_version":%d,"action":%q}`, id, v, action))))
		if w.Code != code {
			t.Fatalf("%s %d: %d %s", action, v, w.Code, w.Body.String())
		}
	}
	decide("reopen", 1, 409)
	decide("complete", 1, 200)
	decide("close", 1, 409)
	decide("reopen", 2, 200)
	task, err := h.catalog.MainTask(t.Context(), m.SessionID, id)
	if err != nil || task.State != "active" || task.Version != 3 || task.Current(tr.Review) || task.Title != "install" || task.Goal != "install and verify" || task.NotifyWhen != "if ok" || task.CompletionMode != "user" {
		t.Fatalf("%+v %v", task, err)
	}
	decide("close", 3, 200)
	decide("invalid", 4, 400)
}
