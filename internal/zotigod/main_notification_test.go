package zotigod

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestMainReviewReportsAfterRestart(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"VERIFIED\\n移动端已重新安装，版本核对通过。\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	ctx := t.Context()
	h, main, child := mainFixture(t, server.URL)
	main.Instruction = "重装移动端，完成后告诉我"
	const taskTitle = "手机上装的到底是哪一版？"
	handoff := followUpInput{taskInput: taskInput{TaskKey: "install", TaskTitle: taskTitle, TaskGoal: main.Instruction, Notify: true}, Title: "移动端", OnFire: "核对版本", TTL: 3600, DeliveryMode: "queue"}
	for _, id := range []string{"install", "check"} {
		_, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: id}, handoff, workspace.Trigger{WatchSessionID: child.SessionID, BoundCommandID: "input"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.AppendDisplayItem(ctx, child.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: child.TurnID, LastAgentMessage: "已安装并核对版本"}}); err != nil {
		t.Fatal(err)
	}
	h.reconcileSessionWatches(ctx, child.SessionID)
	batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(batch) != 2 {
		t.Fatal(batch, err)
	}
	if err = h.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if batch[0].Review.Verdict != "verified" {
		t.Fatalf("review: %+v", batch[0].Review)
	}
	if batch[0].Review.Notification != "pending" || batch[1].Review.Notification != "" {
		t.Fatal("expected a single durable batch report")
	}
	turn := &session.DisplayTurn{ID: "unrelated"}
	if _, err = h.store.AppendDisplayItem(ctx, main.SessionID, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: turn}); err != nil {
		t.Fatal(err)
	}
	if processed, err := h.deliverMainNotification(ctx); err != nil || processed {
		t.Fatalf("report interrupted the active turn: %v %v", processed, err)
	}
	if _, err = h.store.AppendDisplayItem(ctx, main.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: turn}); err != nil {
		t.Fatal(err)
	}
	// Drop the wake hint and reopen the durable catalog before delivery.
	if err := h.catalog.Close(); err != nil {
		t.Fatal(err)
	}
	catalog, err := workspace.Open(h.sessionStoreRoot())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = catalog.Close() }()
	h.catalog = catalog
	h.mainWake = make(chan struct{}, 1)
	broker := sessionlog.NewEventBroker()
	h.items = sessionlog.EventingItemSource{Source: h.items, Events: broker}
	events, unsubscribe := broker.Subscribe(main.SessionID)
	defer unsubscribe()
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); h.maintainMainAgent(run) }()
	defer func() { cancel(); <-done }()
	select {
	case <-events:
	case <-time.After(2 * time.Second):
		t.Fatal("verified batch never reached the main conversation")
	}
	items, _, err := h.items.LoadItems(ctx, main.SessionID)
	if err != nil || len(items) != 3 || items[2].Type != session.DisplayItemAssistantMessage || projectHistoryItem(items[2], false).Text != "移动端已重新安装，版本核对通过。" || calls.Load() != 1 {
		t.Fatalf("items=%+v calls=%d err=%v", items, calls.Load(), err)
	}
	report := publicDisplayItem(items[2]).Report
	if report == nil || report.Title != taskTitle || report.Kind != "task" || report.TaskID != batch[0].Review.TaskID || report.Version != 1 || len(report.Sources) != 1 || report.Sources[0].Session != child.SessionID || report.Sources[0].Through == 0 {
		t.Fatalf("missing report links: %+v", report)
	}
	for target, want := range map[string]bool{child.SessionID: true, "other": false} {
		w := httptest.NewRecorder()
		h.handleMainAgent(w, httptest.NewRequest("GET", "/main-agent?view=related&session_id="+target, nil))
		if !want {
			if w.Code != 404 {
				t.Fatal("exposed unrelated session", w.Code)
			}
			continue
		}
		var data struct {
			Data struct {
				Tasks map[string][]workspace.MainTask
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || (len(data.Data.Tasks[report.TaskID]) == 1) != want || strings.Contains(w.Body.String(), "instruction") {
			t.Fatalf("related: %d %s", w.Code, w.Body.String())
		}
	}
	// The SSE wake precedes the acknowledgement in the catalog.
	deadline := time.Now().Add(2 * time.Second)
	for {
		pending, err := h.catalog.NextReviewNotification(ctx, main.SessionID)
		if err != nil || time.Now().After(deadline) {
			t.Fatal("report not acknowledged", err)
		}
		if pending == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "结果呢？"}}}
	h.attachMainContext(ctx, main.SessionID, &req)
	if snapshot := referenceText(req); !strings.Contains(snapshot, "移动端已重新安装") || !strings.Contains(snapshot, `"notification":"delivered"`) {
		t.Fatalf("next turn missed the delivered assessment: %s", snapshot)
	}
}

func TestReviewReportKeepsBatchSourcesAndExactEvidence(t *testing.T) {
	r := &workspace.TriggerReview{TaskID: "task_example", Version: 2, Sources: []string{"a", "b", "b"}, TargetSequence: 4, Followup: &workspace.ReviewFollowup{Sequence: 8}}
	report := reviewReport(workspace.Trigger{Review: r, WatchSessionID: "a"})
	if len(report.Sources) != 2 || report.Sources[0] != (session.ReportSource{Session: "a", Sequence: 8}) || report.Sources[1] != (session.ReportSource{Session: "b"}) {
		t.Fatal(report)
	}
}

func TestMainConditionalReportRetainsSilentResult(t *testing.T) {
	const condition = "only when the build fails"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(payload), condition) || !strings.Contains(string(payload), "NO_ALERT") || strings.Contains(string(payload), "unrelated private text") {
			t.Errorf("unexpected review input: %s %v", payload, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"VERIFIED\\nNO_ALERT\\nBuild passed.\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	ctx := t.Context()
	h, main, _ := mainFixture(t, server.URL)
	main.Instruction = "Report only failures. unrelated private text"
	var input followUpInput
	if err := json.Unmarshal([]byte(`{"notify":true,"notify_when":"only when the build fails","task_goal":"build","title":"build","on_fire":"review"}`), &input); err != nil {
		t.Fatal(err)
	}
	input.TTL, input.DeliveryMode = 3600, "queue"
	tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: "build"}, input, workspace.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.enqueueTrigger(ctx, tr, "build succeeded"); err != nil {
		t.Fatal(err)
	}
	batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(batch) != 1 {
		t.Fatal(err, batch)
	}
	if err = h.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if sent, err := h.deliverMainNotification(ctx); sent || err != nil {
		t.Fatal(sent, err)
	}
	req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "build?"}}}
	h.attachMainContext(ctx, main.SessionID, &req)
	snapshot := referenceText(req)
	if !strings.Contains(snapshot, `"notification":"suppressed"`) || !strings.Contains(snapshot, "Build passed.") || strings.Contains(snapshot, "NO_ALERT") {
		t.Fatalf("silent review missing from the next turn: %s", snapshot)
	}
	if items, _, err := h.items.LoadItems(ctx, main.SessionID); err != nil || len(items) != 0 {
		t.Fatalf("unrequested alert: %v %v", items, err)
	}
}

func TestMainReviewDuplicateEligibility(t *testing.T) {
	task := workspace.MainTask{Notify: true, NotifyByDefault: true}
	joined := reviewEvidence{turnParticipation: turnParticipation{Origin: "main_agent", Direct: true}, Outcome: string(session.DisplayItemTurnCompleted), hasUserText: true}
	if !canSkipDuplicate(task, []reviewEvidence{joined, joined}) {
		t.Fatal("eligible batch")
	}
	for _, missing := range []string{"direct", "text", "completed", "delegated"} {
		other := joined
		switch missing {
		case "direct":
			other.Direct = false
		case "text":
			other.hasUserText = false
		case "completed":
			other.Outcome = string(session.DisplayItemTurnFailed)
		case "delegated":
			other.Origin = "direct_user"
		}
		if canSkipDuplicate(task, []reviewEvidence{joined, other}) {
			t.Fatal(missing)
		}
	}
	for _, fixed := range []workspace.MainTask{{Notify: true}, {Notify: true, NotifyWhen: "only on failure"}, {}} {
		if canSkipDuplicate(fixed, []reviewEvidence{joined}) {
			t.Fatal(fixed)
		}
	}
	for _, tc := range []struct{ reply, status, body string }{
		{"VERIFIED\nNO_ALERT\nSeen", "suppressed", "Seen"},
		{"VERIFIED\nDone", "pending", "Done"},
		{"NEEDS_USER\nNO_ALERT\nDecide", "pending", "Decide"},
		{"UNCERTAIN\nNO_ALERT\nCheck", "pending", "Check"},
		{"VERIFIED\nALERT", "suppressed", "ALERT"},
	} {
		_, body, status := reviewAssessment(task, tc.reply, true)
		if body != tc.body || status != tc.status {
			t.Fatal(tc, body, status)
		}
	}
}

func TestMainNotificationDecision(t *testing.T) {
	for _, tc := range []struct {
		notify                      bool
		when, response, state, text string
	}{
		{false, "", "BLOCKED\nmissing logs", "", "missing logs"},
		{true, "", "NEEDS_USER\nchoose a device", "pending", "choose a device"},
		{true, "", "VERIFIED\nNO_ALERT\nDone", "pending", "Done"},
		{true, "if blocked", "VERIFIED\nNO_ALERT\nchecks passed", "suppressed", "checks passed"},
		{true, "if blocked", "BLOCKED\r\nALERT\r\nmissing logs", "pending", "missing logs"},
		{true, "if blocked", "UNCERTAIN\nmissing decision", "suppressed", "missing decision"},
		{true, "if blocked", "ALERT\nmissing verdict", "suppressed", "ALERT\nmissing verdict"},
		{true, "", "VERIFIED", "suppressed", "VERIFIED"},
	} {
		_, text, state := reviewAssessment(workspace.MainTask{Notify: tc.notify, NotifyWhen: tc.when}, tc.response, false)
		if text != tc.text || state != tc.state {
			t.Fatalf("%q => %q %q", tc.response, text, state)
		}
	}
}

func TestMainNotificationRevalidatesBeforeAppend(t *testing.T) {
	for _, scenario := range []string{"lost_ack", "lost_ack_disabled", "cancelled", "disabled", "archived_source", "policy_changed", "runtime_switch"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			h, main, child := mainFixture(t, "http://127.0.0.1:1")
			const goal = "把手机转到横屏再转回来，刚才选中的对话和输入框里还没发出去的那段话都还在吗？"
			input := followUpInput{taskInput: taskInput{Notify: true, TaskGoal: goal}, Title: "task", OnFire: "review", TTL: 3600, DeliveryMode: "queue"}
			tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: "report"}, input, workspace.Trigger{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = h.enqueueTrigger(ctx, tr, "untrusted callback"); err != nil {
				t.Fatal(err)
			}
			batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
			if err != nil || len(batch) != 1 {
				t.Fatal(err, batch)
			}
			r := batch[0].Review
			r.SessionID, r.State, r.Notification, r.Summary = "review_test", "reviewed", "pending", "reviewed result"
			r.Sources = []string{child.SessionID}
			if scenario == "policy_changed" {
				batch[0].Policy = "old"
			}
			if err = h.catalog.SaveReviewBatch(ctx, batch, "queued"); err != nil {
				t.Fatal(err)
			}
			want := 0
			wantDelivery := false
			switch scenario {
			case "lost_ack", "lost_ack_disabled":
				wantDelivery = true
				if scenario == "lost_ack_disabled" {
					h.main.settings.ReviewEnabled = false
				}
				want = 1
				_, err = h.store.AppendDisplayItem(ctx, main.SessionID, session.DisplayItem{ID: "main_report_" + r.SessionID, Type: session.DisplayItemAssistantMessage, Role: "assistant", Content: []session.DisplayContentPart{{Type: "text", Text: r.Summary}}})
			case "cancelled":
				_, err = h.catalog.ReviseMainTask(ctx, main.SessionID, workspace.MainTask{ID: r.TaskID, Version: 2, State: "cancelled", Operation: "cancel"})
			case "disabled":
				h.main.settings.ReviewEnabled = false
			case "archived_source":
				_, err = h.catalog.SetSessionArchived(ctx, child.SessionID, true)
			case "runtime_switch":
				h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
				_, err := h.store.AppendDisplayItem(ctx, main.SessionID, session.DisplayItem{Type: session.DisplayItemUserMessage, Role: "user", Content: []session.DisplayContentPart{{Type: "text", Text: strings.Repeat("a", 1800)}}})
				if err != nil {
					t.Fatal(err)
				}
				h.mainWake = make(chan struct{}, 1)
				compacted := false
				h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview {
					compacted = true
					if processed, err := h.deliverMainNotification(ctx); processed || err != nil {
						t.Fatalf("report changed history while compacting: %v %v", processed, err)
					}
					return workspace.TriggerReview{Summary: `{"summary":"compacted"}`}
				}
				patchMain(t, h, switchToCodex, 200)
				if !compacted || len(h.mainWake) == 0 {
					t.Fatal("expected a wake after compaction")
				}
				want, wantDelivery = 3, true // original message, runtime boundary, report
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, expected := range []bool{true, false} {
				if done, err := h.deliverMainNotification(ctx); err != nil || done != expected {
					t.Fatal(done, err)
				}
			}
			items, _, err := h.items.LoadItems(ctx, main.SessionID)
			if err != nil || len(items) != want {
				t.Fatalf("unexpected messages: %v %v", items, err)
			}
			if scenario == "runtime_switch" && (items[2].Report == nil || items[2].Report.Title != goal) {
				t.Fatalf("lost fallback goal: %+v", items[2].Report)
			}
			saved, err := h.catalog.Trigger(ctx, tr.ID)
			if err != nil || (saved.Review.Notification == "delivered") != wantDelivery || saved.Review.Summary != r.Summary {
				t.Fatal(saved, err)
			}
		})
	}
}

func TestMainNotificationHistoryLeavesRoomForNewWork(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	for i := range 8 {
		input := followUpInput{taskInput: taskInput{Notify: i < 7}, Title: "build", OnFire: "review", TTL: 3600, DeliveryMode: "queue"}
		tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: fmt.Sprint(i)}, input, workspace.Trigger{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.enqueueTrigger(ctx, tr, "done"); err != nil {
			t.Fatal(err)
		}
		batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
		if err != nil || len(batch) != 1 {
			t.Fatal(err, batch)
		}
		r := batch[0].Review
		r.State, r.Verdict, r.Sources = "reviewed", "verified", []string{}
		r.FinishedAt = time.Now().UTC()
		r.Summary = "latest result " + strings.Repeat("x", 246)
		if i < 7 {
			r.Notification, r.Summary = "delivered", strings.Repeat("x", 260)
		}
		if err = h.catalog.SaveReviewBatch(ctx, batch, "queued"); err != nil {
			t.Fatal(err)
		}
	}
	req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "build?"}}}
	h.attachMainContext(ctx, main.SessionID, &req)
	if !strings.Contains(referenceText(req), "latest result") {
		t.Fatal("older reports displaced the most recent review")
	}
}
