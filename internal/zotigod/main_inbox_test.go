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
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestMainInboxOptIn(t *testing.T) {
	fresh, _ := newSessionToolFixture(t)
	patchMain(t, fresh, `{"enabled":true,"context_enabled":true,"inbox_enabled":true}`, 409)
	h, _, _ := mainFixture(t, "http://127.0.0.1:1")
	patchMain(t, h, `{"inbox_enabled":true}`, 400)
	patchMain(t, h, `{"context_enabled":true}`, 200)
	if h.mainSettings().InboxEnabled {
		t.Fatal("upgrade opted in")
	}
	patchMain(t, h, `{"inbox_enabled":true}`, 200)
	first := h.mainSettings().InboxSince
	if first.IsZero() {
		t.Fatal("no cutoff")
	}
	patchMain(t, h, `{"context_enabled":false}`, 200)
	patchMain(t, h, `{"context_enabled":true}`, 200)
	if h.mainSettings().InboxEnabled {
		t.Fatal("opt-in restored")
	}
	patchMain(t, h, `{"inbox_enabled":true}`, 200)
	if !h.mainSettings().InboxSince.After(first) {
		t.Fatal("stale cutoff")
	}
	patchMain(t, h, `{"enabled":false}`, 200)
	if h.mainSettings().InboxEnabled {
		t.Fatal("disable did not cascade")
	}
}

func TestMainInboxLifecycle(t *testing.T) {
	for _, mode := range []string{"report", "silent", "read", "disabled", "stale", "invalid", "routine", "archive", "busy", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "secret-reasoning") || strings.Contains(string(raw), `"tools":[{`) {
					t.Error("private content or tools")
				}
				response := "ATTENTION\nNeeds a decision"
				if strings.Contains(string(raw), "INBOX_DECISION") {
					calls.Add(1)
					if !strings.Contains(string(raw), "Needs a decision") || !strings.Contains(string(raw), "choice 0") || !strings.Contains(string(raw), "choice 1") || !strings.Contains(string(raw), "my priority") {
						t.Errorf("missing evidence: %s", raw)
					}
					response = "NOTIFY\nWhich deployment?"
					if mode == "silent" {
						response = "SILENT"
					}
					if mode == "invalid" {
						response = "execute an action"
					}
				} else if mode == "routine" {
					response = "MEMORY\nAll done"
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", response)
			}))
			defer srv.Close()
			h, main, ordinary := mainFixture(t, srv.URL)
			patchMain(t, h, `{"context_enabled":true,"inbox_enabled":true}`, 200)
			add := func(id string, item session.DisplayItem) {
				t.Helper()
				if _, err := h.store.AppendDisplayItem(ctx, id, item); err != nil {
					t.Fatal(err)
				}
			}
			ask := func(id, text string) {
				add(id, session.DisplayItem{Type: session.DisplayItemUserMessage, ID: text, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: text}, Content: []session.DisplayContentPart{{Type: "text", Text: text}}})
			}
			end := func(id, turn string) {
				add(id, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: turn, LastAgentMessage: "done"}})
			}
			ask(main.SessionID, "my priority")
			add(main.SessionID, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "history"}})
			end(main.SessionID, "history")
			var ids []string
			for i := range 2 {
				target := newSession(ordinary.Stored.WorkingDirectory, "local")
				if err := h.persistSession(ctx, target); err != nil {
					t.Fatal(err)
				}
				if _, err := h.catalog.AssignSession(ctx, target.ID, ordinary.WorkspaceID); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, target.ID)
				ask(target.ID, fmt.Sprintf("choice %d", i))
				add(target.ID, session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "reasoning", Text: "secret-reasoning"}}})
				end(target.ID, "final")
				if ok, err := h.summarizeNext(ctx, time.Now().Add(time.Minute)); !ok || err != nil {
					t.Fatal(ok, err)
				}
			}
			if done, err := h.processInbox(ctx, time.Now()); done || err != nil {
				t.Fatal("didn't coalesce", err)
			}
			if mode == "read" {
				req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "what changed?"}}}
				h.attachMainContext(ctx, main.SessionID, &req)
				if !strings.Contains(referenceText(req), "choice 0") {
					t.Fatal(req.MainContext)
				}
				h.observeMainContext(req.MainContext)
			}
			done, err := h.processInbox(ctx, time.Now().Add(time.Minute))
			want := mode != "read" && mode != "routine"
			if err != nil || done != want || (calls.Load() == 1) != want {
				t.Fatal(done, err, calls.Load())
			}
			if done, err = h.processInbox(ctx, time.Now().Add(time.Minute)); done || err != nil {
				t.Fatal("repeated", done, err)
			}
			if !want {
				return
			}
			costs, err := h.catalog.ContextUsage(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			if err != nil || len(costs) != 3 {
				t.Fatal(costs, err)
			}
			switch mode {
			case "disabled":
				patchMain(t, h, `{"inbox_enabled":false}`, 200)
				patchMain(t, h, `{"inbox_enabled":true}`, 200)
			case "stale":
				ask(ids[0], "later")
				end(ids[0], "later")
			case "archive":
				if _, err := h.catalog.SetSessionArchived(ctx, ids[0], true); err != nil {
					t.Fatal(err)
				}
			case "busy":
				ask(main.SessionID, "busy")
				add(main.SessionID, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "busy"}})
				if ok, err := h.deliverInbox(ctx); err != nil || ok {
					t.Fatal(ok, err)
				}
				end(main.SessionID, "busy")
			case "duplicate":
				report, err := h.catalog.NextInboxReport(ctx)
				if err != nil || report == nil {
					t.Fatal(report, err)
				}
				add(main.SessionID, session.DisplayItem{ID: "main_inbox_" + report.ID, Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: report.Message}}})
			}
			if _, err := h.deliverInbox(ctx); err != nil {
				t.Fatal(err)
			}
			if ok, err := h.deliverInbox(ctx); err != nil || ok {
				t.Fatal(ok, err)
			}
			items, _, err := h.items.LoadItems(ctx, main.SessionID)
			data, _ := json.Marshal(items)
			if err != nil || strings.Count(string(data), "Which deployment?") != map[bool]int{true: 1}[mode == "report" || mode == "busy" || mode == "duplicate"] {
				t.Fatalf("%s %v", data, err)
			}
			if mode == "report" {
				req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "second"}}}
				h.attachMainContext(ctx, main.SessionID, &req)
				if !strings.Contains(referenceText(req), `"already_delivered":"Which deployment?"`) {
					t.Fatal(req.MainContext)
				}
				ask(main.SessionID, "second")
				h.attachMainContext(ctx, main.SessionID, &req)
				if strings.Contains(referenceText(req), "already_delivered") {
					t.Fatal(req.MainContext)
				}
			}
		})
	}
}

func TestMainInboxForegroundObservation(t *testing.T) {
	workers := newWorkerRegistry()
	const id = workerbase.MainSessionID
	worker := newWorkerConnection(id, "local", nil, workers)
	workers.workers[id] = worker
	seen := 0
	workers.onMainContext = func(refs []wire.MainReference) { seen += len(refs) }
	for _, applied := range []bool{false, true} {
		submission, err := workers.BeginInput(id, wire.InputRequest{MainContext: []wire.MainReference{{Key: "session:x"}}})
		if err != nil {
			t.Fatal(err)
		}
		msg := <-worker.sendCh
		worker.resolveInput(wire.InputResult{RequestID: msg.InputRequest.RequestID, Command: &wire.Command{Type: wire.CommandMessage, MainContextApplied: applied}})
		if _, err := submission.Await(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if seen != 1 {
		t.Fatal(seen)
	}
}
