package zotigod

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestBackgroundSubagentDelivery(t *testing.T) {
	for _, scenario := range []string{"wait", "finish first", "finish later", "wait later", "close", "stop", "policy change"} {
		t.Run(scenario, func(t *testing.T) {
			unblock := make(chan struct{})
			abort := make(chan struct{})
			f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-unblock:
					writeChildReport(w, "background result")
				case <-abort:
				case <-r.Context().Done():
				}
			})
			defer close(abort)
			started := f.status("spawn_subagent", "start", spawnInput{Name: "background", Background: true, Profile: "review", Message: "check this"})
			if !started.Background {
				t.Fatal("not a background round")
			}
			id := map[string]string{"subagent_id": started.ID}
			group := f.h.subagents.group(f.parent.SessionID, false)
			group.mu.Lock()
			child := group.children[started.ID]
			done := child.done
			notified := make(chan struct{})
			notify := child.delivery.notify
			child.delivery.notify = func(ctx context.Context, status childStatus) {
				defer close(notified)
				notify(ctx, status)
			}
			group.mu.Unlock()
			if poll := f.status("wait_subagent", "poll", map[string]any{"subagent_id": started.ID, "timeout_ms": 0}); poll.Status != "running" {
				t.Fatal(poll)
			}
			switch scenario {
			case "close":
				f.status("close_subagent", "close", id)
			case "wait", "finish first":
				close(unblock)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("child did not finish")
				}
				if scenario == "wait" {
					f.status("wait_subagent", "read", id)
				}
			case "policy change":
				stored, err := f.h.store.Get(t.Context(), f.parent.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				stored.PromptConfig.Revision++
				if err := f.h.store.Put(t.Context(), stored); err != nil {
					t.Fatal(err)
				}
			}
			if receipts, err := f.h.catalog.TriggerHistory(t.Context(), f.parent.SessionID, ""); err != nil || len(receipts) != 0 {
				t.Fatalf("early delivery %v %v", receipts, err)
			}
			parent := f.parent
			terminal := sessionlog.PreviewRetirement(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: parent.TurnID}})
			f.nextTurn("input-2", "second", nil)
			f.h.subagents.retire(parent.SessionID, parent.Generation, terminal.TurnID, terminal.Completed && scenario != "stop")
			f.h.subagents.stop(parent.SessionID, parent.Generation, "")
			if scenario == "wait later" {
				go func() {
					for {
						group.mu.Lock()
						waiting := child.delivery != nil && child.delivery.waiters > 0
						group.mu.Unlock()
						if waiting {
							close(unblock)
							return
						}
						select {
						case <-t.Context().Done():
							return
						case <-time.After(time.Millisecond):
						}
					}
				}()
				if status := f.status("wait_subagent", "later", id); status.Report != "background result" {
					t.Fatal(status)
				}
			} else if scenario != "wait" && scenario != "finish first" {
				close(unblock)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("child timeout")
			}
			f.h.subagents.retire(parent.SessionID, parent.Generation, "", true)
			expect := scenario == "finish first" || scenario == "finish later"
			if expect || scenario == "policy change" {
				select {
				case <-notified:
				case <-time.After(5 * time.Second):
					t.Fatal("background notification did not settle")
				}
			}
			if expect {
				if rows, err := f.h.catalog.QueuedInputs(t.Context(), parent.SessionID); err != nil || len(rows) != 1 || !strings.Contains(string(rows[0].Payload), "background result") {
					t.Fatalf("queue %v, %v", rows, err)
				}
				if report := f.status("wait_subagent", "reread", id); report.Report != "background result" {
					t.Fatal(report)
				}
			} else if rows, err := f.h.catalog.QueuedInputs(t.Context(), parent.SessionID); err != nil || len(rows) != 0 {
				t.Fatalf("unexpected queue %v %v", rows, err)
			}
			group.mu.Lock()
			defer group.mu.Unlock()
			if child.delivery != nil && child.delivery.notify != nil {
				t.Fatal("notification not settled")
			}
		})
	}
}

func TestBackgroundNotificationClaim(t *testing.T) {
	sent := make(chan string, 2)
	delivery := &childDelivery{waiters: 1, detached: true, result: &childStatus{Round: 1}, notify: func(ctx context.Context, s childStatus) { sent <- fmt.Sprint(s.Round) }}
	delivery.tryNotify(t.Context())
	if delivery.notify == nil {
		t.Fatal("wait did not take precedence")
	}
	delivery.waiters--
	delivery.tryNotify(t.Context())
	delivery.tryNotify(t.Context())
	if !delivery.inFlight || delivery.notify == nil {
		t.Fatal("claim was not atomic")
	}
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("unread result not delivered")
	}
}

func TestDelegatedTaskCannotStartBackgroundChild(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected child request") })
	f.nextTurn("session_tool:other:cmd", "delegated", nil)
	if _, err := f.call("spawn_subagent", "call", spawnInput{Name: "test", Message: "test", Background: true}); err == nil {
		t.Fatal("delegation expanded to a callback")
	}
}

func TestBackgroundReportReachesParentWorker(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "finished review") })
	h, caller := f.h, f.parent
	running, _ := h.registry.Get(caller.SessionID)
	running.State = SessionStateRunning
	h.registry.Add(running)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	api := newHandler(h.registry, h.items, handlerOptions{store: h.store, catalog: h.catalog, serviceContext: ctx})
	server := httptest.NewServer(api)
	defer server.Close()
	worker, generation := connectWorkerForActivation(t, server, caller.SessionID, "0")
	defer worker.Close()
	markWorkerReady(t, server, caller.SessionID, generation)
	if err := worker.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(spawnInput{Name: "reviewer", Profile: "review", Message: "review", Background: true})
	req := wire.RuntimeToolRequest{RequestID: "call", Namespace: "zotigo", TurnID: caller.TurnID, CallID: "call", Name: "spawn_subagent", Arguments: args}
	if err := worker.WriteJSON(wire.Message{Type: wire.MessageRuntimeToolRequest, RuntimeToolRequest: &req}); err != nil {
		t.Fatal(err)
	}
	var launch wire.Message
	if err := worker.ReadJSON(&launch); err != nil {
		t.Fatal(err)
	}
	if result := launch.RuntimeToolResult; result == nil || result.Error != "" || !strings.Contains(result.Text, "subagent_id") {
		t.Fatalf("launch=%+v", result)
	}
	item, err := h.store.AppendDisplayItem(ctx, caller.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: caller.TurnID}})
	if err != nil {
		t.Fatal(err)
	}
	retire := sessionlog.PreviewRetirement(item)
	if err := worker.WriteJSON(wire.Message{Type: wire.MessageDisplayWake, PreviewRetirement: &retire}); err != nil {
		t.Fatal(err)
	}
	var input wire.Message
	if err := worker.ReadJSON(&input); err != nil {
		t.Fatal(err)
	}
	request := input.InputRequest
	if request == nil || !request.StartOnly || !request.RequirePromptRevision || request.Command.Message.RequestContext.Source != "trigger" || !strings.Contains(request.Command.Message.Text, "finished review") {
		t.Fatalf("wrong follow-up %+v", request)
	}
	accepted, err := sessionlog.AppendAcceptedInput(ctx, h.items, caller.SessionID, request.Command)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.WriteJSON(wire.Message{Type: wire.MessageInputResult, InputResult: &wire.InputResult{RequestID: request.RequestID, Command: &accepted}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := h.catalog.QueuedInputByID(ctx, caller.SessionID, request.Command.ID)
		if err != nil {
			t.Fatal(err)
		}
		if row != nil && row.State == "sent" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("notification not acknowledged")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBackgroundReportSurvivesFullQueueDuringUpdate(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	h, id := f.h, f.parent.SessionID
	for i := 0; i < 16; i++ {
		_, _, err := h.catalog.CreateTrigger(t.Context(), workspace.Trigger{ID: fmt.Sprintf("pending%d", i), WorkspaceID: f.parent.WorkspaceID, SessionID: id, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 100; i++ {
		if err := h.catalog.QueueInput(t.Context(), id, fmt.Sprint(i), []byte(`{"message":{"text":"queued"}}`)); err != nil {
			t.Fatal(err)
		}
	}
	child := f.status("spawn_subagent", "launch", spawnInput{Name: "test", Message: "check", Profile: "review", Background: true})
	g := h.subagents.group(id, false)
	g.mu.Lock()
	done := g.children[child.ID].done
	g.mu.Unlock()
	h.updater = testUpdater(t)
	rec := httptest.NewRecorder()
	h.handleUpdateDrain(rec, httptest.NewRequest("POST", "/updates/drain", nil))
	if !h.updater.Draining() || !strings.Contains(rec.Body.String(), `"data":false`) {
		t.Fatal(rec.Body.String())
	}
	h.subagents.retire(id, f.parent.Generation, f.parent.TurnID, true)
	<-done

	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); {
		rows, err := h.catalog.QueuedInputs(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 101 && strings.Contains(string(rows[100].Payload), child.ID) && !h.subagents.blocksUpdate() {
			if err := h.catalog.RecoverQueuedInputs(t.Context()); err != nil {
				t.Fatal(err)
			}
			persisted, err := h.catalog.QueuedInputs(t.Context(), id)
			if err != nil || len(persisted) != 101 || !strings.Contains(string(persisted[100].Payload), child.ID) {
				t.Fatalf("report lost after recovery: %v", err)
			}
			if err := validateQueueCapacity(persisted[1:], "edited", nil); err != nil {
				t.Fatalf("cannot edit ordinary messages: %v", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("full queue stalled the update or dropped the report")
}

func TestInterruptedWaitPreservesBackgroundReport(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	h, id := f.h, f.parent.SessionID
	child := f.status("spawn_subagent", "launch", spawnInput{Name: "test", Message: "check", Profile: "review", Background: true})
	args, _ := json.Marshal(map[string]string{"subagent_id": child.ID})
	req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "wait_subagent", RequestID: "unacknowledged", CallID: "wait", TurnID: f.parent.TurnID, Arguments: args}
	if _, err := h.executeRuntimeTool(t.Context(), id, f.parent.Generation, req); err != nil {
		t.Fatal(err)
	}
	h.subagents.retire(id, f.parent.Generation, f.parent.TurnID, true)
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		rows, err := h.catalog.QueuedInputs(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("unacknowledged wait consumed the report")
}

func TestAcknowledgedWaitWinsDuringQueueAdmission(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	h, id := f.h, f.parent.SessionID
	child := f.status("spawn_subagent", "launch", spawnInput{Name: "test", Message: "check", Profile: "review", Background: true})
	g := h.subagents.group(id, false)
	g.mu.Lock()
	delivery := g.children[child.ID].delivery
	done := g.children[child.ID].done
	notify := delivery.notify
	settled := make(chan struct{})
	delivery.notify = func(ctx context.Context, s childStatus) { defer close(settled); notify(ctx, s) }
	g.mu.Unlock()
	<-done
	unlock := h.queueOps.lock(id)
	parent := f.parent
	f.nextTurn("new", "next", nil)
	h.subagents.retire(id, parent.Generation, parent.TurnID, true)
	args, _ := json.Marshal(map[string]string{"subagent_id": child.ID})
	req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: "wait_subagent", RequestID: "read", CallID: "wait", TurnID: f.parent.TurnID, Arguments: args}
	_, err := h.executeRuntimeTool(t.Context(), id, parent.Generation, req)
	h.subagents.finishWait(childWaitKey{childOwner{id, parent.Generation, req.TurnID}, req.RequestID}, true)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-settled:
	case <-time.After(3 * time.Second):
		t.Fatal("queue admission stalled")
	}
	if rows, err := h.catalog.QueuedInputs(t.Context(), id); err != nil || len(rows) != 0 {
		t.Fatalf("duplicate notification: %v %v", rows, err)
	}
}

func TestUnreadReportSurvivesLongParentTurn(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "finished") })
	h, id := f.h, f.parent.SessionID
	child := f.status("spawn_subagent", "launch", spawnInput{Name: "test", Message: "check", Profile: "review", Background: true})
	g := h.subagents.group(id, false)
	g.mu.Lock()
	done := g.children[child.ID].done
	g.mu.Unlock()
	<-done
	g.mu.Lock()
	g.children[child.ID].idleSince = time.Now().Add(-2 * time.Hour)
	g.mu.Unlock()
	if g.expire(time.Now()) {
		t.Fatal("pending notification expired before the parent ended")
	}
	h.subagents.retire(id, f.parent.Generation, f.parent.TurnID, true)
	if g.expire(time.Now()) {
		t.Fatal("missing delivery window after parent retired")
	}
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		rows, err := h.catalog.QueuedInputs(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("missing background report")
}

func TestBackgroundReportReservationLimit(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	for i := 0; i < maxChildren; i++ {
		if err := f.h.catalog.QueueInput(t.Context(), f.parent.SessionID, fmt.Sprintf("trigger:tr_child_%d", i), []byte(`{"message":{"text":"report"}}`)); err != nil {
			t.Fatal(err)
		}
	}
	input := spawnInput{Name: "test", Message: "check", Profile: "review", Background: true}
	if _, err := f.call("spawn_subagent", "full", input); err == nil {
		t.Fatal("accepted a background round without report capacity")
	}
	input.Background = false
	child := f.status("spawn_subagent", "foreground", input)
	f.status("wait_subagent", "wait", map[string]string{"subagent_id": child.ID})
}

func TestExpiredReportReleasesReservationBeforeRetry(t *testing.T) {
	f := newChildFixture(t, func(w http.ResponseWriter, r *http.Request) { writeChildReport(w, "done") })
	h, id := f.h, f.parent.SessionID
	for i := 0; i < maxChildren-1; i++ {
		if err := h.catalog.QueueInput(t.Context(), id, fmt.Sprintf("trigger:tr_child_%d", i), []byte(`{"message":{"text":"report"}}`)); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the group alive after the old child's retention period ends.
	keep := f.status("spawn_subagent", "keep", spawnInput{Name: "keep", Message: "check", Profile: "review"})
	f.status("wait_subagent", "wait", map[string]string{"subagent_id": keep.ID})
	input := spawnInput{Name: "test", Message: "check", Profile: "review", Background: true}
	old := f.status("spawn_subagent", "old", input)
	g := h.subagents.group(id, false)
	g.mu.Lock()
	child := g.children[old.ID]
	done := child.done
	notify := child.delivery.notify
	settled := make(chan struct{})
	child.delivery.notify = func(ctx context.Context, s childStatus) { defer close(settled); notify(ctx, s) }
	g.mu.Unlock()
	<-done
	unlock := h.queueOps.lock(id)
	h.subagents.retire(id, f.parent.Generation, f.parent.TurnID, true)
	g.mu.Lock()
	child.idleSince = time.Now().Add(-2 * time.Hour)
	g.mu.Unlock()
	expired := g.expire(time.Now())
	f.nextTurn("next-input", "next", nil)
	_, err := f.call("spawn_subagent", "new", input)
	unlock()
	if expired || err != nil {
		t.Fatalf("could not reuse expired slot: group expired=%v, err=%v", expired, err)
	}
	select {
	case <-settled:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery stalled")
	}
	if rows, err := h.catalog.QueuedInputs(t.Context(), id); err != nil || len(rows) != maxChildren-1 {
		t.Fatalf("expired report queued after slot reuse: %d %v", len(rows), err)
	}
}
