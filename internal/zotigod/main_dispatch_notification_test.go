package zotigod

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestMainDispatchNotification(t *testing.T) {
	for _, tc := range []struct {
		name, tool, fields, status, reply, delivery string
	}{
		{"default_send", "send_session_message", "", "requested", "VERIFIED\nDone", "delivered"},
		{"default_create", "create_session", "", "requested", "VERIFIED\nDone", "delivered"},
		{"steer_duplicate", "send_session_message", "", "requested", "VERIFIED\nNO_ALERT\nDone", "suppressed"},
		{"steer_new", "create_session", "", "requested", "VERIFIED\nALERT\nDone", "delivered"},
		{"steer_missing", "create_session", "", "requested", "VERIFIED\nDone", "delivered"},
		{"steer_explicit", "send_session_message", `,"notify":true`, "requested", "VERIFIED\nDone", "delivered"},
		{"steer_blocked", "create_session", "", "requested", "BLOCKED\nNO_ALERT\nMissing input", "delivered"},
		{"steer_condition", "create_session", `,"notify_when":"if blocked"`, "conditional", "VERIFIED\nNO_ALERT\nDone", "suppressed"},
		{"silent_send", "send_session_message", `,"notify":false`, "not_requested", "VERIFIED\nDone", ""},
		{"silent_create", "create_session", `,"notify":false`, "not_requested", "VERIFIED\nDone", ""},
		{"match", "create_session", `,"notify_when":"if blocked"`, "conditional", "BLOCKED\nALERT\nMissing input", "delivered"},
		{"no_match", "send_session_message", `,"notify_when":"if blocked"`, "conditional", "VERIFIED\nNO_ALERT\nDone", "suppressed"},
		{"no_decision", "send_session_message", `,"notify_when":"if blocked"`, "conditional", "VERIFIED\nDone", "suppressed"},
		{"disabled", "create_session", "", "review_disabled", "", ""},
		{"disabled_condition", "send_session_message", `,"notify_when":"if blocked"`, "review_disabled", "", ""},
		{"explicit", "send_session_message", `,"notify":true`, "requested", "VERIFIED\nDone", "delivered"},
		{"legacy", "send_session_message", "", "not_requested", "VERIFIED\nDone", ""},
		{"conflict", "send_session_message", `,"notify":false,"notify_when":"if blocked"`, "invalid", "", ""},
		{"group_silent", "send_session_message", `,"task_key":"joint","notify":false`, "invalid", "", ""},
		{"group_condition", "create_session", `,"task_key":"joint","notify_when":"if blocked"`, "invalid", "", ""},
		{"empty", "create_session", `,"notify_when":""`, "invalid", "", ""},
		{"null_condition", "send_session_message", `,"notify_when":null`, "invalid", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			steered := strings.HasPrefix(tc.name, "steer_")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				prompt := strings.ReplaceAll(string(body), `\"`, `"`)
				if !strings.Contains(prompt, `"origin":"main_agent"`) || strings.Contains(prompt, `"user_participated":true`) != steered ||
					strings.Contains(prompt, "already acknowledged") != (steered && tc.fields == "") {
					t.Errorf("unexpected review provenance or delivery policy: %s", prompt)
				}
				if tc.reply == "" {
					t.Error("unexpected model call")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", tc.reply)
			}))
			defer server.Close()
			h, main, child := mainFixture(t, server.URL)
			if tc.status == "review_disabled" {
				patchMain(t, h, `{"review_enabled":false}`, 200)
			}
			h.workers.workers[main.SessionID] = newWorkerConnection(main.SessionID, main.Generation, nil, h.workers)
			appendItem := func(id string, item session.DisplayItem) {
				t.Helper()
				if _, err := h.store.AppendDisplayItem(ctx, id, item); err != nil {
					t.Fatal(err)
				}
			}
			appendItem(main.SessionID, session.DisplayItem{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "delegate"}})
			appendItem(main.SessionID, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: main.TurnID}})
			req := wire.RuntimeToolRequest{Namespace: "zotigo", Name: tc.tool, CallID: "dispatch", TurnID: main.TurnID}
			turnKey, callKey := toolDigest(main.SessionID, main.TurnID), toolDigest(req.CallID)
			target, _ := h.registry.Get(child.SessionID)
			if tc.tool == "create_session" {
				target = newSession(main.Stored.WorkingDirectory, main.Stored.ProfileName)
				target.ID = "sess_tool_" + toolDigest(turnKey, callKey)
				req.Arguments = json.RawMessage(`{"initial_message":"check"` + tc.fields + `}`)
			} else {
				appendItem(child.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: child.TurnID}})
				req.Arguments = json.RawMessage(fmt.Sprintf(`{"session_id":%q,"text":"check"%s}`, child.SessionID, tc.fields))
			}
			target.State = SessionStateRunning
			h.registry.Add(target)
			worker := newWorkerConnection(target.ID, "fixture", nil, h.workers)
			h.workers.workers[target.ID] = worker
			if tc.name == "legacy" {
				// Pre-upgrade write, interrupted before watch registration. No notify in the journal.
				op := sessionToolOperation{ApprovalPolicy: main.Stored.ApprovalPolicy, WorkspaceID: main.WorkspaceID, Destination: child.WorkspaceID, SourceSessionID: main.SessionID, SourceTurnID: main.TurnID, Name: "send_message", CallID: req.CallID, TargetID: target.ID, Input: sessionToolWriteInput{SessionID: target.ID, Text: "check"}}
				dir := filepath.Join(h.sessionStoreRoot(), "runtime-tool-operations", turnKey)
				if err := saveSessionToolOperation(dir, filepath.Join(dir, callKey+".json"), op); err != nil {
					t.Fatal(err)
				}
			}
			if tc.status == "invalid" {
				if strings.HasPrefix(tc.name, "group_") {
					h.callbackBaseURL = server.URL
					_, err := h.createCallback(ctx, main, wire.RuntimeToolRequest{CallID: "group", Arguments: json.RawMessage(`{"title":"group","on_fire":"check","task_key":"joint","notify":true}`)})
					if err != nil {
						t.Fatal(err)
					}
				}
				_, err := h.executeRuntimeTool(ctx, main.SessionID, main.Generation, req)
				if err == nil || !strings.Contains(err.Error(), "notify") || len(worker.sendCh) != 0 {
					t.Fatal("invalid condition not rejected before dispatch", err)
				}
				return
			}
			go func() {
				select {
				case <-ctx.Done():
				case msg := <-worker.sendCh:
					input := msg.InputRequest
					cmd, err := sessionlog.AppendAcceptedInput(ctx, h.items, target.ID, input.Command)
					if err != nil {
						worker.resolveInput(wire.InputResult{RequestID: input.RequestID, Error: err.Error()})
						return
					}
					worker.resolveInput(wire.InputResult{RequestID: input.RequestID, Command: &cmd})
				}
			}()
			var id string
			for range 2 {
				res, err := h.executeRuntimeTool(ctx, main.SessionID, main.Generation, req)
				var out map[string]any
				if err != nil || json.Unmarshal([]byte(res), &out) != nil || out["notification_status"] != tc.status || out["notify"] != (tc.status != "not_requested") || out["review_enabled"] != (tc.status != "review_disabled") {
					t.Fatalf("receipt: %s %v", res, err)
				}
				if tc.status == "review_disabled" && !strings.Contains(fmt.Sprint(out["notification_hint"]), "Board only") {
					t.Fatal(res)
				}
				if strings.Contains(tc.fields, "notify_when") && out["notify_when"] != "if blocked" {
					t.Fatal("condition lost", res)
				}
				next, _ := out["review_trigger_id"].(string)
				if next == "" || (id != "" && id != next) {
					t.Fatal(res)
				}
				id = next
			}
			if tc.status == "review_disabled" {
				patchMain(t, h, `{"review_enabled":true}`, 200)
			}
			appendItem(main.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: main.TurnID}})
			appendItem(target.ID, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "work"}})
			if steered {
				appendItem(target.ID, session.DisplayItem{ID: "local", Type: session.DisplayItemSteeringMessage, Turn: &session.DisplayTurn{ID: "work"}, Content: []session.DisplayContentPart{{Type: "text", Text: "I saw that result"}}, Command: &session.DisplayCommand{Type: wire.CommandSteering, Text: "I saw that result"}})
			}
			appendItem(target.ID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "work", LastAgentMessage: "result"}})
			h.reconcileSessionWatches(ctx, target.ID)
			batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
			if err != nil || len(batch) != 1 || batch[0].ID != id {
				t.Fatal(batch, err)
			}
			if err = h.processMainBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
			checkAttention := func(want bool) {
				t.Helper()
				rows, err := h.catalog.AttentionReceipts(ctx, main.SessionID)
				if err != nil || (len(rows) > 0) != want {
					t.Fatalf("want attention=%t got %d receipts %v", want, len(rows), err)
				}
			}
			checkAttention(tc.delivery == "delivered")
			for _, want := range []bool{tc.delivery == "delivered", false} {
				if done, err := h.deliverMainNotification(ctx); err != nil || done != want {
					t.Fatal(done, err)
				}
			}
			tr, err := h.catalog.Trigger(ctx, id)
			checkAttention(strings.HasPrefix(tc.reply, "BLOCKED")) // blocked verdict still needs attention
			wantState := "reviewed"
			if tc.status == "review_disabled" {
				wantState = "recorded"
			}
			if err != nil || tr.State != "fired" || tr.Review.State != wantState || tr.Review.Notification != tc.delivery {
				t.Fatal(tr.Review, err)
			}
			items, _, err := h.items.LoadItems(ctx, main.SessionID)
			if err != nil || (tc.delivery == "delivered" && (len(items) != 4 || items[3].Type != session.DisplayItemAssistantMessage)) || (tc.delivery != "delivered" && len(items) != 3) {
				t.Fatal(items, err)
			}
			if tc.name == "default_send" || tc.name == "default_create" {
				snapshot := func() string {
					t.Helper()
					req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "progress"}}}
					h.attachMainContext(ctx, main.SessionID, &req)
					for _, ref := range req.MainContext {
						if ref.Key == "session:"+target.ID {
							var cursor, detail map[string]json.RawMessage
							if json.Unmarshal([]byte(ref.Status), &cursor) != nil || json.Unmarshal([]byte(ref.Excerpt), &detail) != nil {
								t.Fatal(ref)
							}
							for _, key := range []string{"origin", "user_participated", "last_user_message_at", "previous_main_task", "original_origin", "task_id"} {
								if string(cursor[key]) != string(detail[key]) {
									t.Fatal(key, ref)
								}
							}
							return ref.Excerpt
						}
					}
					t.Fatal("missing context", req.MainContextGaps)
					return ""
				}
				if s := snapshot(); !strings.Contains(s, `"origin":"main_agent"`) || !strings.Contains(s, tr.Review.TaskID) || strings.Contains(s, "user_participated") {
					t.Fatal(s)
				}
				appendItem(target.ID, session.DisplayItem{ID: "followup", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "another request"}})
				appendItem(target.ID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "later", LastAgentMessage: "answered"}})
				h.reconcileSessionWatches(ctx, target.ID)
				s := snapshot()
				for _, part := range []string{`"origin":"direct_user"`, `"user_participated":true`, "last_user_message_at", "previous_main_task", tr.Review.TaskID, "another request"} {
					if !strings.Contains(s, part) {
						t.Fatal(s)
					}
				}
				if strings.Contains(s, `"original_origin":"main_agent"`) != (tc.tool == "create_session") {
					t.Fatal(s)
				}
				if next, err := h.catalog.NextReviewBatch(ctx, main.SessionID); err != nil || len(next) != 0 {
					t.Fatal(next, err)
				}
			}
		})
	}
}
