package zotigod

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestAttentionIndex(t *testing.T) {
	h, main, child := mainFixture(t, "http://127.0.0.1:1")
	h.main.settings.Enabled = false
	id := child.SessionID
	if _, err := h.registry.Start(id); err != nil {
		t.Fatal(err)
	}
	h.registry.MarkWorking(id, "", "")
	ctx := t.Context()
	appendItem := func(v session.DisplayItem) {
		if _, err := h.store.AppendDisplayItem(ctx, id, v); err != nil {
			t.Fatal(err)
		}
	}
	q := func(s string) string {
		w := httptest.NewRecorder()
		h.handleAttention(w, httptest.NewRequest("GET", "/attention"+s, nil))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		return w.Body.String()
	}
	appendItem(session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "active"}})
	a := &session.DisplayApproval{ID: "a", TurnID: "active"}
	appendItem(session.DisplayItem{Type: session.DisplayItemApprovalRequest, Approval: a})
	if body := q(""); !strings.Contains(body, `"kind":"approval"`) || strings.Contains(body, main.SessionID) {
		t.Fatal(body)
	}
	if body := q("?q=" + id); strings.Contains(body, "approval") || !strings.Contains(body, id) {
		t.Fatal(body)
	}
	if body := q("?q=" + id[len(id)-5:] + "%20sess_"); !strings.Contains(body, id) {
		t.Fatal("session suggestions should match terms in either order", body)
	}
	store := h.store.(*session.FileStore)
	if err := store.InvalidateDisplayIndex(ctx, id); err != nil {
		t.Fatal(err)
	}
	if body := q(""); !strings.Contains(body, `"partial":true`) || !strings.Contains(body, id) || strings.Contains(body, "approval") {
		t.Fatal(body)
	}
	if err := store.RebuildDisplayIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if body := q(""); strings.Contains(body, `"partial":true`) || !strings.Contains(body, "approval") {
		t.Fatal(body)
	}
	appendItem(session.DisplayItem{Type: session.DisplayItemApprovalDecision, Approval: a})
	if body := q(""); strings.Contains(body, "approval") {
		t.Fatal(body)
	}
	h.main.settings.Enabled = true
	if body := q(""); strings.Contains(body, main.SessionID) {
		t.Fatal(body)
	}
}

func TestAttentionLongLiveTurn(t *testing.T) {
	h, _, child := mainFixture(t, "http://127.0.0.1:1")
	id := child.SessionID
	if _, err := h.registry.Start(id); err != nil {
		t.Fatal(err)
	}
	h.registry.MarkWorking(id, "", "")
	ctx := t.Context()
	turn := &session.DisplayTurn{ID: "long"}
	rows := []session.DisplayItem{{Type: session.DisplayItemTurnStarted, Turn: turn}}
	for range liveRequestEventLimit {
		rows = append(rows, session.DisplayItem{Type: session.DisplayItemContextUsageUpdated, ContextUsage: &session.DisplayContextUsage{Tokens: 23, Window: 99}})
	}
	interaction := &session.DisplayInteraction{ID: "q", TurnID: turn.ID, IsBlocking: true}
	approval := &session.DisplayApproval{ID: "a", TurnID: turn.ID}
	rows = append(rows, session.DisplayItem{Type: session.DisplayItemInteractionRequest, Interaction: interaction, Turn: turn})
	// Another worker can publish status events while the question is open.
	for range 64 {
		rows = append(rows, session.DisplayItem{Type: session.DisplayItemContextUsageUpdated, ContextUsage: &session.DisplayContextUsage{Tokens: 25, Window: 99}})
	}
	store := h.store.(*session.FileStore)
	if _, err := store.AppendDisplayItems(ctx, id, rows); err != nil {
		t.Fatal(err)
	}
	if err := store.RebuildDisplayIndex(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(kind string) {
		t.Helper()
		got, partial, err := h.attentionRequests(ctx)
		if err != nil || partial || (kind == "" && len(got) != 0) || (kind != "" && (len(got) != 1 || got[0].Kind != kind || got[0].Session != id)) {
			t.Fatalf("want %q, got %v, partial %t, err %v", kind, got, partial, err)
		}
		if kind == "" {
			kind = "busy"
		}
		if got := h.mainWorkerActivity(ctx, id); got != kind {
			t.Fatalf("expected board activity %q, got %q", kind, got)
		}
	}
	check("input")
	appendItem := func(row session.DisplayItem) {
		t.Helper()
		if _, err := h.store.AppendDisplayItem(ctx, id, row); err != nil {
			t.Fatal(err)
		}
	}
	appendItem(session.DisplayItem{Type: session.DisplayItemInteractionResponse, Interaction: interaction, Turn: turn})
	check("")
	appendItem(session.DisplayItem{Type: session.DisplayItemApprovalRequest, Approval: approval, Turn: turn})
	check("approval")
	appendItem(session.DisplayItem{Type: session.DisplayItemTurnInterrupted, Turn: turn})
	check("")
}

func TestAttentionRequiresDeliveredCurrentDecision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"NEEDS_USER\\nChoose a destination.\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	h, main, _ := mainFixture(t, server.URL)
	ctx := t.Context()
	for _, key := range []string{"build", "docs"} {
		input := followUpInput{taskInput: taskInput{TaskKey: key, TaskGoal: key, Notify: key == "build"}, Title: key, OnFire: "review", TTL: 3600, DeliveryMode: "queue"}
		tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: key}, input, workspace.Trigger{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.enqueueTrigger(ctx, tr, "waiting on user"); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		batch, err := h.catalog.NextReviewBatch(ctx, main.SessionID)
		if err != nil || len(batch) != 1 {
			t.Fatal(batch, err)
		}
		if err = h.processMainBatch(ctx, batch); err != nil {
			t.Fatal(err)
		}
		if batch[0].Review.State != "reviewed" {
			t.Fatal(batch[0].Review)
		}
	}
	if items, _, err := h.attentionRequests(ctx); err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
	if sent, err := h.deliverMainNotification(ctx); !sent || err != nil {
		t.Fatal(sent, err)
	}
	if items, _, err := h.attentionRequests(ctx); err != nil || len(items) != 1 || items[0].Title != "build" {
		t.Fatal(items, err)
	}
}
