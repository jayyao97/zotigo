package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func recoveryFixture(t *testing.T, serve http.HandlerFunc) (*handler, []workspace.Trigger) {
	t.Helper()
	server := httptest.NewServer(serve)
	t.Cleanup(server.Close)
	h, main, child := mainFixture(t, server.URL)
	ctx := t.Context()
	handoff := followUpInput{taskInput: taskInput{TaskKey: "install", Notify: true}, Title: "install", OnFire: "verify versions", TTL: 3600, DeliveryMode: "queue"}
	for _, id := range []string{"install", "check"} {
		if _, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: id}, handoff, workspace.Trigger{WatchSessionID: child.SessionID, BoundCommandID: "input"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.AppendDisplayItem(ctx, child.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: child.TurnID, LastAgentMessage: "both installed"}}); err != nil {
		t.Fatal(err)
	}
	h.reconcileSessionWatches(ctx, child.SessionID)
	batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
	if err != nil || len(batch) != 2 {
		t.Fatal(batch, err)
	}
	return h, batch
}

func finishReviewResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"VERIFIED\\nBoth installed.\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":42}}\n\ndata: [DONE]\n\n")
}

func TestMainReviewShutdown(t *testing.T) {
	for _, mode := range []string{"update", "signal", "disabled", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			h, batch := recoveryFixture(t, func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-release
				finishReviewResponse(w)
			})
			h.updater = testUpdater(t)
			drain := func(want string) {
				rec := httptest.NewRecorder()
				h.handleUpdateDrain(rec, httptest.NewRequest("POST", "/updates/drain", nil))
				if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"data":`+want) {
					t.Errorf("expected drain %s: %s", want, rec.Body.String())
				}
			}
			run, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan error, 1)
			go func() { done <- h.processMainBatch(run, batch) }()
			select {
			case <-started:
			case <-time.After(4 * time.Second):
				close(release)
				t.Fatal("review did not start")
			}
			switch mode {
			case "update":
				drain("false")
			case "signal":
				stop()
			case "cancelled":
				h.main.mu.Lock()
				h.main.cancel()
				h.main.mu.Unlock()
			case "disabled":
				rec := httptest.NewRecorder()
				h.handleMainSettings(rec, httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(`{"review_enabled":false}`)))
				if rec.Code != 200 {
					t.Error(rec.Body.String())
				}
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if mode == "update" {
				drain("true")
				if err := h.processMainBatch(t.Context(), batch); !errors.Is(err, errReviewDraining) {
					t.Fatalf("review admission remained open: %v", err)
				}
			}
			if mode == "disabled" || mode == "cancelled" {
				if r := batch[0].Review; r.Notification != "" || r.Error != mode || r.RetryPending {
					t.Fatalf("cancelled review: %+v", r)
				}
			} else if r := batch[0].Review; r.Verdict != "verified" || r.Notification != "pending" {
				t.Fatalf("lost assessment: %+v", r)
			}
		})
	}
}

func crashReview(t *testing.T, h *handler, batch []workspace.Trigger) {
	t.Helper()
	var sources []string
	for _, tr := range batch {
		sources = append(sources, tr.WatchSessionID)
	}
	for _, tr := range batch {
		if _, err := h.recordExecution(t.Context(), tr); err != nil {
			t.Fatal(err)
		}
		tr.Review.State, tr.Review.SessionID = "running", "sess_review_crash"
		tr.Review.Sources = sources
		tr.Review.StartedAt = time.Now().UTC()
	}
	if err := h.catalog.SaveReviewBatch(t.Context(), batch, "queued"); err != nil {
		t.Fatal(err)
	}
}

func TestMainReviewShutdownGraceExpires(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	h, batch := recoveryFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			close(started)
			select {
			case <-r.Context().Done():
			case <-time.After(8 * time.Second):
				t.Error("shutdown did not cancel inference")
			}
			return
		}
		finishReviewResponse(w)
	})
	ctx, main := t.Context(), batch[0].SessionID
	run, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-started:
			stop()
		case <-run.Done():
		}
	}()
	if err := h.processMainBatch(run, batch); err != nil {
		t.Fatal(err)
	}
	retry := reopenReview(t, h, main, 2)
	if r := retry[0].Review; r.Error != "shutdown" || !r.RetryPending || r.Notification != "" {
		t.Fatalf("shutdown lost the retry: %+v", r)
	}
	// No wake hint is required after a process restart.
	h.mainWake = make(chan struct{}, 1)
	startup, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); h.maintainMainAgent(startup) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		tr, err := h.catalog.Trigger(ctx, batch[0].ID)
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("no report after restart: %+v %v", tr.Review, err)
		}
		if tr.Review.Notification == "delivered" {
			if tr.Review.Verdict != "verified" || calls.Load() != 2 {
				t.Fatalf("bad recovery: %+v calls=%d", tr.Review, calls.Load())
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMainReviewNoHistoricalBackfill(t *testing.T) {
	h, batch := recoveryFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("backfill") })
	crashReview(t, h, batch)
	for _, tr := range batch {
		tr.Review.State, tr.Review.Error = "interrupted", "timeout"
	}
	if err := h.catalog.SaveReviewBatch(t.Context(), batch, "running"); err != nil {
		t.Fatal(err)
	}
	reopenReview(t, h, batch[0].SessionID, 0)
}

func TestMainReviewOptInWithinBatch(t *testing.T) {
	h, batch := recoveryFixture(t, func(w http.ResponseWriter, _ *http.Request) { finishReviewResponse(w) })
	h.main.settings.ReviewSince = batch[1].Review.CreatedAt
	if err := h.processMainBatch(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	if batch[0].Review.State != "recorded" || batch[1].Review.Verdict != "verified" {
		t.Fatalf("mixed eligibility: %+v %+v", batch[0].Review, batch[1].Review)
	}
}

func reopenReview(t *testing.T, h *handler, main string, want int) []workspace.Trigger {
	t.Helper()
	if err := h.catalog.Close(); err != nil {
		t.Fatal(err)
	}
	catalog, err := workspace.Open(h.sessionStoreRoot())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })
	h.catalog = catalog
	batch, err := h.catalog.NextReviewBatch(t.Context(), main)
	if err != nil || len(batch) != want {
		t.Fatalf("want %d receipts, got %v, %v", want, batch, err)
	}
	return batch
}

func TestMainReviewCrashRecovery(t *testing.T) {
	var calls atomic.Int32
	h, batch := recoveryFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		finishReviewResponse(w)
	})
	ctx, main := t.Context(), batch[0].SessionID
	crashReview(t, h, batch)
	recovered := reopenReview(t, h, main, 2)
	if err := h.processMainBatch(ctx, recovered); err != nil {
		t.Fatal(err)
	}
	if r := recovered[0].Review; r.Verdict != "verified" || r.SessionID == batch[0].Review.SessionID || r.Notification != "pending" || recovered[1].Review.Notification != "" {
		t.Fatalf("lost recovery: %+v", r)
	}
	if err := h.processMainBatch(ctx, batch); !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("stale recovery admitted: %v", err)
	}
	reopenReview(t, h, main, 0)
	if sent, err := h.deliverMainNotification(ctx); err != nil || !sent {
		t.Fatal(sent, err)
	}
	reopenReview(t, h, main, 0)
	if sent, err := h.deliverMainNotification(ctx); err != nil || sent || calls.Load() != 1 {
		t.Fatal(sent, err, calls.Load())
	}
	for _, id := range []string{main, batch[0].WatchSessionID} {
		if rows, err := h.catalog.QueuedInputs(ctx, id); err != nil || len(rows) != 0 {
			t.Fatalf("execution replayed: %v %v", rows, err)
		}
	}
}

func TestMainReviewRecoveryInterruptedAgain(t *testing.T) {
	h, batch := recoveryFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("third attempt") })
	ctx, main := t.Context(), batch[0].SessionID
	crashReview(t, h, batch)
	claimed := reopenReview(t, h, main, 2)
	for _, tr := range claimed {
		tr.Review.RecoveryOf, tr.Review.SessionID = tr.Review.SessionID, "sess_review_retry"
	}
	if err := h.catalog.SaveReviewBatch(ctx, claimed, "running"); err != nil {
		t.Fatal(err)
	}
	// A late completion from the first process cannot settle the new claim.
	for _, tr := range batch {
		tr.Review.State, tr.Review.Notification = "reviewed", "pending"
	}
	if err := h.catalog.SaveReviewBatch(ctx, batch, "running"); !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("stale completion accepted: %v", err)
	}
	again := reopenReview(t, h, main, 2)
	if err := h.processMainBatch(ctx, again); err != nil {
		t.Fatal(err)
	}
	for _, tr := range again {
		if r := tr.Review; r.Error != "recovery_interrupted" || r.State != "interrupted" || r.Notification != "" || r.RetryPending {
			t.Fatalf("unexpected second recovery: %+v", r)
		}
	}
	reopenReview(t, h, main, 0)
}

func TestMainReviewRecoveryRechecksAuthority(t *testing.T) {
	for _, tc := range []struct{ change, reason string }{
		{"cancelled", "task_cancelled"}, {"closed", "task_closed"}, {"active", "superseded"},
		{"disabled", "disabled"}, {"re-enabled", "disabled"}, {"archived", "evidence"},
		{"corrected", "evidence"}, {"policy", "policy"},
	} {
		t.Run(tc.change, func(t *testing.T) {
			h, batch := recoveryFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unauthorized review") })
			ctx, main := t.Context(), batch[0].SessionID
			crashReview(t, h, batch)
			retry := reopenReview(t, h, main, 2)
			var err error
			switch tc.change {
			case "disabled":
				h.main.settings.ReviewEnabled = false
			case "re-enabled":
				h.main.settings.ReviewSince = time.Now().UTC()
			case "archived":
				_, err = h.catalog.SetSessionArchived(ctx, batch[0].WatchSessionID, true)
			case "corrected":
				_, err = h.store.AppendDisplayItem(ctx, batch[0].WatchSessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", LastAgentMessage: "different result"}})
			case "policy":
				err = h.applyStoredApprovalPolicy(ctx, main, agent.ApprovalPolicyBypass)
			default:
				_, err = h.catalog.ReviseMainTask(ctx, main, workspace.MainTask{ID: batch[0].Review.TaskID, Version: 2, State: tc.change, Goal: "replacement"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = h.processMainBatch(ctx, retry); err != nil {
				t.Fatal(err)
			}
			for _, tr := range retry {
				if r := tr.Review; r.Error != tc.reason || r.Notification != "" || r.RetryPending || r.Verdict != "" {
					t.Fatalf("invalid recovery: %+v", r)
				}
			}
			reopenReview(t, h, main, 0)
		})
	}
}

func TestMainReviewStreamRecovery(t *testing.T) {
	for _, mode := range []string{"success", "interrupted", "filtered", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			h, batch := recoveryFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 2 && mode == "success" {
					finishReviewResponse(w)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				reason := "null"
				switch mode {
				case "filtered":
					reason = `"content_filter"`
				case "unknown":
					reason = `"unsupported"`
				}
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"VERIFIED\\nPartial\"},\"finish_reason\":%s}],\"usage\":{\"total_tokens\":5}}\n\n", reason)
			})
			ctx, main := t.Context(), batch[0].SessionID
			if err := h.processMainBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
			if r := batch[0].Review; r.Verdict != "" || r.Notification != "" || r.Error == "" {
				t.Fatalf("partial response accepted: %+v", r)
			}
			if mode == "filtered" || mode == "unknown" {
				reopenReview(t, h, main, 0)
				return
			}
			retry := reopenReview(t, h, main, 2)
			if err := h.processMainBatch(ctx, retry); err != nil {
				t.Fatal(err)
			}
			r := retry[0].Review
			if r.RecoveryOf != batch[0].Review.SessionID || r.Calls != 1 || r.Previous == nil || r.Previous.Calls != 1 || r.Previous.Usage == nil || r.Previous.Usage.TotalTokens != 5 || r.RetryPending || calls.Load() != 2 {
				t.Fatalf("retry not bounded: %+v", r)
			}
			if mode == "success" {
				if r.Verdict != "verified" || r.Notification != "pending" || r.Error != "" || r.Usage == nil || r.Usage.TotalTokens != 42 {
					t.Fatalf("bad recovery: %+v", r)
				}
			} else if r.State != "interrupted" || r.Error == "" || r.Notification != "" {
				t.Fatalf("lost failure: %+v", r)
			}
			reopenReview(t, h, main, 0)
		})
	}
}

func TestReviewCatalogHandoff(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.StateDirEnv, root)
	current, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = current.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if next := newDefaultHandler(handlerOptions{serviceContext: ctx}); next != nil || ctx.Err() == nil {
		t.Fatal("replacement served without waiting for exclusive catalog access")
	}
}

func TestReviewMissingTerminal(t *testing.T) {
	for _, tc := range []struct{ provider, model, data, want string }{
		{"gemini", "fixture", `{"candidates":[{"content":{"role":"model","parts":[{"text":"VERIFIED\npartial"}]}}]}`, "stream_interrupted"},
		{"gemini", "fixture", `{"promptFeedback":{"blockReason":"SAFETY"}}`, "incomplete"},
		{"openai", "gpt-5", `{"type":"response.output_text.delta","output_index":0,"delta":"VERIFIED\npartial"}`, "stream_interrupted"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\n", tc.data)
			}))
			defer server.Close()
			p, err := providers.NewProvider(config.ProfileConfig{Provider: tc.provider, Model: tc.model, APIKey: "fixture", BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			result := (&handler{}).runMainInference(t.Context(), mainInference{provider: p}, "verify", "result")
			if result.Error != tc.want || result.Summary != "" {
				t.Fatalf("accepted partial stream or lost interruption: %+v", result)
			}
		})
	}
}

func TestReviewClaimRejectsArchivedSource(t *testing.T) {
	h, batch := recoveryFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("called model") })
	ctx := t.Context()
	crashReview(t, h, batch)
	for _, tr := range batch {
		tr.Review.RecoveryOf, tr.Review.SessionID = tr.Review.SessionID, "sess_review_new"
	}
	if _, err := h.catalog.SetSessionArchived(ctx, batch[0].WatchSessionID, true); err != nil {
		t.Fatal(err)
	}
	if err := h.catalog.SaveReviewBatch(ctx, batch, "running"); !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("archived source claimed: %v", err)
	}
	if h.reviewStillAllowed(ctx, batch) {
		t.Fatal("archived evidence allowed before inference")
	}
}

func TestReviewLegacyCorrection(t *testing.T) {
	h, batch := recoveryFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("evaluated changed evidence") })
	ctx := t.Context()
	for _, tr := range batch {
		tr.Review.State, tr.Review.SessionID = "running", "sess_review_old"
		tr.Review.TargetTurn, tr.Review.Outcome = "turn", string(session.DisplayItemTurnCompleted)
	}
	if err := h.catalog.SaveReviewBatch(ctx, batch, "queued"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, batch[0].WatchSessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", LastAgentMessage: "correction"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.processMainBatch(ctx, batch); err != nil || batch[0].Review.Error != "evidence" {
		t.Fatal(err, batch[0].Review)
	}
}

func TestReviewReconcileDurableCompletion(t *testing.T) {
	for _, mode := range []string{"first", "retry", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			h, batch := recoveryFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				finishReviewResponse(w)
			})
			ctx, main := t.Context(), batch[0].SessionID
			crashReview(t, h, batch)
			if mode == "retry" {
				for _, tr := range batch {
					tr.Review.RecoveryOf, tr.Review.SessionID = tr.Review.SessionID, "sess_review_new"
				}
				if err := h.catalog.SaveReviewBatch(ctx, batch, "running"); err != nil {
					t.Fatal(err)
				}
			}
			var events []reviewEvidence
			for _, tr := range batch {
				item, err := h.recordExecution(ctx, tr)
				if err != nil {
					t.Fatal(err)
				}
				event, err := h.reviewEvidence(ctx, tr, item)
				if err != nil {
					t.Fatal(err)
				}
				event.Objective = tr.OnFire
				events = append(events, event)
			}
			if result := h.reviewEvents(ctx, batch, events, h.mainSettings(), false); result.Error != "" {
				t.Fatal(result.Error)
			}
			restarted := reopenReview(t, h, main, 2)
			if mode == "disabled" {
				h.main.settings.ReviewEnabled = false
			}
			if err := h.processMainBatch(ctx, restarted); err != nil {
				t.Fatal(err)
			}
			r := restarted[0].Review
			if mode == "disabled" {
				if r.Usage == nil || r.Usage.TotalTokens != 42 || r.Model != "fixture" || r.Error != "disabled" || r.Notification != "" || r.Summary != "" || r.Verdict != "" || calls.Load() != 1 {
					t.Fatal(r)
				}
				return
			}
			if r.SessionID != batch[0].Review.SessionID || r.Verdict != "verified" || r.Notification != "pending" || r.Usage == nil || r.Usage.TotalTokens != 42 || calls.Load() != 1 {
				t.Fatalf("lost completion: %+v calls=%d", r, calls.Load())
			}
			reopenReview(t, h, main, 0)
		})
	}
}

func TestReviewUsageAcrossDays(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			h, batch := recoveryFixture(t, func(w http.ResponseWriter, _ *http.Request) { finishReviewResponse(w) })
			ctx, main := t.Context(), batch[0].SessionID
			crashReview(t, h, batch)
			day := time.Now().UTC().Truncate(24 * time.Hour)
			for _, tr := range batch {
				r := tr.Review
				r.State, r.RetryPending, r.Error = "interrupted", true, "timeout"
				r.FinishedAt, r.Model, r.Calls, r.Usage = day.Add(-time.Minute), "original", 1, &protocol.Usage{TotalTokens: 5}
			}
			if err := h.catalog.SaveReviewBatch(ctx, batch, "running"); err != nil {
				t.Fatal(err)
			}
			if blocked {
				h.main.settings.ReviewEnabled = false
			}
			if err := h.processMainBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				start  time.Time
				model  string
				tokens int
			}{{day.Add(-24 * time.Hour), "original", 5}, {day, "fixture", 42}} {
				if blocked && tc.start.Equal(day) {
					continue
				}
				rows, err := h.catalog.ReviewHistory(ctx, main, tc.start, tc.start.Add(24*time.Hour), true)
				if err != nil || len(rows) != 2 {
					t.Fatalf("usage rows %v %v", rows, err)
				}
				for _, row := range rows {
					r := row.Review
					if r.Model != tc.model || r.Usage == nil || r.Usage.TotalTokens != tc.tokens || r.Calls != 1 {
						t.Fatal(r)
					}
				}
			}
		})
	}
}

func TestReviewDeniedDuringProviderRetry(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	var revoke func()
	h, batch := recoveryFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			revoke()
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		finishReviewResponse(w)
	})
	revoke = func() {
		if _, err := h.catalog.SetSessionArchived(ctx, batch[0].WatchSessionID, true); err != nil {
			t.Error(err)
		}
	}
	if err := h.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if r := batch[0].Review; calls.Load() != 1 || r.RetryPending || r.Notification != "" || r.Error != "policy" {
		t.Fatalf("calls=%d review=%+v", calls.Load(), r)
	}
}

func TestReviewDeadlineDuringSettlement(t *testing.T) {
	h, batch := recoveryFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected retry") })
	ctx := t.Context()
	crashReview(t, h, batch)
	run, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if err := h.finishMainReview(ctx, run, batch, workspace.MainTask{}, workspace.TriggerReview{Error: "incomplete"}, false); err != nil {
		t.Fatal(err)
	}
	if r := batch[0].Review; r.Error != "incomplete" || r.RetryPending || r.State != "failed" {
		t.Fatal(r)
	}
}

func TestReviewInterruptedRead(t *testing.T) {
	h, batch := recoveryFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call1\",\"type\":\"function\",\"function\":{\"name\":\"zotigo_read_session\",\"arguments\":\"{}\"}}]}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"total_tokens\":123}}\n\ndata: [DONE]\n\n")
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	model, err := prepareMainInference(runtimeSelection{Profile: "local"}, "")
	if err != nil {
		t.Fatal(err)
	}
	model.review = batch
	model.reader = func(context.Context, json.RawMessage) (string, error) { cancel(); return "", context.Canceled }
	result := h.runMainInference(ctx, model, "review", "result")
	if result.Error != "timeout" || result.Usage == nil || result.Usage.TotalTokens != 123 || result.Calls != 1 {
		t.Fatalf("lost interruption: %+v", result)
	}
}

func TestReviewPartialReset(t *testing.T) {
	stream := make(chan protocol.Event, 2)
	stream <- protocol.Event{Type: protocol.EventTypeContentDelta, ContentPartDelta: &protocol.ContentPartDelta{Text: "VERIFIED\npartial"}}
	stream <- protocol.NewErrorEvent(fmt.Errorf("read: %w", syscall.ECONNRESET))
	close(stream)
	var result workspace.TriggerReview
	consumeReviewLimit(t.Context(), stream, &result, 4096)
	if result.Error != "stream_interrupted" || result.Summary != "" {
		t.Fatal(result)
	}
}
