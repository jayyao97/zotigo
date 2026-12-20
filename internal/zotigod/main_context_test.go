package zotigod

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func referenceText(req wire.InputRequest) string {
	var lines []string
	for _, ref := range req.MainContext {
		lines = append(lines, ref.Excerpt)
	}
	return strings.Join(lines, "\n")
}

func TestMainAgentSessionContext(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var req struct {
			Messages []json.RawMessage
			Tools    []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) > 0 || len(req.Messages) != 2 {
			t.Errorf("summary request: %+v %v", req, err)
			return
		}
		input := string(req.Messages[1])
		if strings.Contains(input, "secret") || strings.Contains(input, "before-opt-in") {
			t.Errorf("leaked: %s", input)
		}
		if n == 1 && (!strings.Contains(input, "first-decision") || !strings.Contains(input, "second-decision")) {
			t.Errorf("lost merged dialogue: %s", input)
		}
		if n == 2 && (strings.Contains(input, "first-decision") || !strings.Contains(input, "third-decision") || !strings.Contains(input, "remembered")) {
			t.Errorf("bad delta: %s", input)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"remembered\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":2,\"total_tokens\":42}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	h, main, ordinary := mainFixture(t, server.URL)
	ctx := t.Context()
	add := func(item session.DisplayItem) {
		t.Helper()
		if _, err := h.store.AppendDisplayItem(ctx, ordinary.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	end := func(label string, kind session.DisplayItemType) {
		add(session.DisplayItem{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: label}}})
		add(session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "reasoning", Text: "secret"}, {Type: "text", Text: "result " + label}}})
		add(session.DisplayItem{Type: kind, Turn: &session.DisplayTurn{ID: label, LastAgentMessage: "result " + label}})
	}
	snapshot := func(id string, origin *protocol.RequestContext) string {
		req := wire.InputRequest{Command: wire.Command{ID: "local", Message: &wire.MessageCommandPayload{Text: "continue", RequestContext: origin}}}
		h.attachMainContext(ctx, id, &req)
		return referenceText(req)
	}
	patch := func(body string) {
		w := httptest.NewRecorder()
		h.handleMainSettings(w, httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	process := func(now time.Time, want bool) {
		t.Helper()
		ok, err := h.summarizeNext(ctx, now)
		if err != nil || ok != want {
			t.Fatalf("processed %v want %v err %v", ok, want, err)
		}
	}
	end("before-opt-in", session.DisplayItemTurnCompleted)
	process(time.Now().Add(time.Minute), false)
	if s := snapshot(main.SessionID, nil); !strings.Contains(s, "before-opt-in") || strings.Contains(s, "secret") || len(s) > 8192 {
		t.Fatalf("snapshot %q", s)
	}
	if snapshot(main.SessionID, &protocol.RequestContext{Source: "channel"}) != "" || snapshot(ordinary.SessionID, nil) != "" {
		t.Fatal("cross-origin leak")
	}
	if triggers, err := h.catalog.ListTriggers(ctx, main.SessionID); err != nil || len(triggers) != 0 {
		t.Fatal("implicit watch")
	}
	patch(`{"context_enabled":true,"context_profile":"local","review_enabled":false}`)
	process(time.Now().Add(time.Minute), false)
	end("first-decision", session.DisplayItemTurnFailed)
	end("second-decision", session.DisplayItemTurnInterrupted)
	process(time.Now(), false)
	process(time.Now().Add(time.Minute), true)
	process(time.Now().Add(time.Minute), false)
	if s := snapshot(main.SessionID, nil); !strings.Contains(s, "remembered") || !strings.Contains(s, "turn_interrupted") {
		t.Fatalf("missing summary %q", s)
	}
	listed, err := h.listToolSessions(ctx, main, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(listed)
	if !strings.Contains(string(data), "remembered") {
		t.Fatalf("missing memory in discovery: %s", data)
	}
	listed, err = h.listToolSessions(ctx, ordinary, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ = json.Marshal(listed)
	if strings.Contains(string(data), "remembered") {
		t.Fatalf("leaked summary in ordinary listing")
	}
	end("third-decision", session.DisplayItemTurnCompleted)
	process(time.Now().Add(time.Minute), true)
	runs, err := h.catalog.ContextUsage(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil || len(runs) != 2 || runs[0].Usage == nil || runs[0].Usage.TotalTokens != 42 || calls.Load() != 2 {
		t.Fatalf("runs=%+v err=%v calls=%d", runs, err, calls.Load())
	}
	if _, err = h.catalog.SetSessionArchived(ctx, ordinary.SessionID, true); err != nil {
		t.Fatal(err)
	}
	if snapshot(workerbase.MainSessionID, nil) != "" {
		t.Fatal("archived conversation included")
	}
	patch(`{"enabled":false}`)
	if h.mainSettings().ContextEnabled {
		t.Fatal("summary still enabled")
	}
}

func TestMainAgentContextTimeoutIsNotAnEmptyIndex(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := wire.InputRequest{Command: wire.Command{ID: "local", Message: &wire.MessageCommandPayload{Text: "continue"}}}
	h.attachMainContext(ctx, main.SessionID, &req)
	if !req.MainContextGaps["task"] || !req.MainContextGaps["session"] {
		t.Fatalf("missing timeout markers: %+v", req.MainContextGaps)
	}
	h.attachMainContext(t.Context(), main.SessionID, &req)
	if len(req.MainContextGaps) != 0 {
		t.Fatalf("stale timeout markers: %+v", req.MainContextGaps)
	}
}

func TestMainAgentLateSummaryAfterDelete(t *testing.T) {
	h, m, o := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	_, err := h.store.AppendDisplayItem(ctx, o.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn"}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := h.catalog.MainActivity(ctx, m.SessionID, workspace.MainActivityQuery{Limit: 1})
	if err != nil || len(v) != 1 {
		t.Fatal(v, err)
	}
	claimed, err := h.catalog.ClaimContext(ctx, v[0], time.Now())
	if err != nil || !claimed {
		t.Fatal(err)
	}
	if err = h.store.Delete(ctx, o.SessionID); err != nil {
		t.Fatal(err)
	}
	err = h.catalog.FinishContext(ctx, workspace.ContextReceipt{SessionID: o.SessionID, Sequence: v[0].Sequence, Finished: time.Now(), Calls: 1}, "private conversation")
	if err != nil {
		t.Fatal(err)
	}
	db, err := openSessionDiscovery(ctx, h.catalog.RootDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow("SELECT count(*) FROM main_context_runs WHERE session_id=? AND summary<>''", o.SessionID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("deleted summary restored")
	}
	runs, err := h.catalog.ContextUsage(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil || len(runs) != 1 || runs[0].Calls != 1 {
		t.Fatal(runs, err)
	}
}
func TestMainAgentAutomatedOrigin(t *testing.T) {
	h, m, o := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "old"}},
		{ID: "session_tool:example:call", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "automated followup"}},
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "new", LastAgentMessage: "ok"}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, o.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "what have I decided?"}}}
	h.attachMainContext(ctx, m.SessionID, &req)
	if !strings.Contains(referenceText(req), "automated followup") {
		t.Fatal(req.MainContext)
	}
	if !strings.Contains(referenceText(req), "delegation: automated followup") || strings.Contains(referenceText(req), "user_participated") {
		t.Fatal(req.MainContext)
	}
}

func TestMainAgentAbandonedSummary(t *testing.T) {
	h, m, o := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	_, err := h.store.AppendDisplayItem(ctx, o.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn"}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := h.catalog.MainActivity(ctx, m.SessionID, workspace.MainActivityQuery{Limit: 1})
	if err != nil || len(v) != 1 {
		t.Fatal(v, err)
	}
	now := time.Now()
	claimed, err := h.catalog.ClaimContext(ctx, v[0], now)
	if err != nil || !claimed {
		t.Fatal(err)
	}
	if err = h.catalog.InterruptContextRuns(ctx); err != nil {
		t.Fatal(err)
	}
	runs, err := h.catalog.ContextUsage(ctx, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || len(runs) != 1 || runs[0].Error != "interrupted" || runs[0].Usage != nil || runs[0].SessionID != o.SessionID || !runs[0].Finished.Equal(now) {
		t.Fatal(runs, err)
	}
	if ok, err := h.catalog.ClaimContext(ctx, v[0], now); err != nil || ok {
		t.Fatal("replayed interrupted claim", err)
	}
}

func TestMainAgentSkipsUnreadableContextPage(t *testing.T) {
	h, _, ordinary := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	h.main.settings.ContextEnabled = true
	h.main.settings.ContextSince = time.Now().Add(-time.Second)
	var good string
	for i := range 9 {
		target := newSession(ordinary.Stored.WorkingDirectory, "local")
		if err := h.persistSession(ctx, target); err != nil {
			t.Fatal(err)
		}
		if _, err := h.catalog.AssignSession(ctx, target.ID, ordinary.WorkspaceID); err != nil {
			t.Fatal(err)
		}
		if i < 8 {
			if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "restricted", RequestContext: &protocol.RequestContext{ConnectionID: "channel"}}}); err != nil {
				t.Fatal(err)
			}
		} else {
			good = target.ID
		}
		if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "end"}}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := h.summarizeNext(ctx, time.Now().Add(time.Minute)); err != nil || !ok {
		t.Fatalf("blocked session %s, processed=%v err=%v", good, ok, err)
	}
}

func TestMainAgentSharedReviewVisibility(t *testing.T) {
	tr := workspace.Trigger{WatchSessionID: "visible", Review: &workspace.TriggerReview{Summary: "shared", Sources: []string{"visible", "archived"}}}
	if visibleReview(tr, map[string]bool{"visible": true}) {
		t.Fatal("shared result exposed an archived sibling")
	}
	if !visibleReview(tr, map[string]bool{"visible": true, "archived": true}) {
		t.Fatal("active batch hidden")
	}
	tr.Review.Sources = nil
	if visibleReview(tr, map[string]bool{"visible": true}) {
		t.Fatal("legacy summary with unknown sources exposed")
	}
}

func TestMainAgentLongTurnOrigin(t *testing.T) {
	for _, channel := range []bool{false, true} {
		h, m, o := mainFixture(t, "http://127.0.0.1:1")
		ctx := t.Context()
		cmd := &session.DisplayCommand{Type: wire.CommandMessage, Text: "long input"}
		if channel {
			cmd.RequestContext = &protocol.RequestContext{ConnectionID: "channel"}
		}
		add := func(item session.DisplayItem) session.DisplayItem {
			stored, err := h.store.AppendDisplayItem(ctx, o.SessionID, item)
			if err != nil {
				t.Fatal(err)
			}
			return stored
		}
		add(session.DisplayItem{ID: "session_tool:source:call", Type: session.DisplayItemUserMessage, Command: cmd})
		steer := add(session.DisplayItem{ID: "local", Type: session.DisplayItemSteeringMessage, Command: &session.DisplayCommand{Type: wire.CommandSteering, Text: "direct follow-up"}, Turn: &session.DisplayTurn{ID: "end"}, Content: []session.DisplayContentPart{{Type: "text", Text: "direct follow-up"}}})
		for range 70 {
			add(session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "fragment"}}})
		}
		terminal := add(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "end", LastAgentMessage: "long result"}})
		v := workspace.SessionActivity{ID: o.SessionID, Sequence: terminal.Sequence}
		for _, since := range []time.Time{{}, time.Now().Add(-time.Hour)} {
			a, err := h.activityExcerpt(ctx, v, since)
			if channel != (err != nil) || (!channel && (len(a.Dialogue) == 0 || a.Origin != "delegation" || !a.Direct || !a.LastUserMessageAt.Equal(steer.CreatedAt))) {
				t.Fatalf("channel=%v dialogue=%v err=%v", channel, a.Dialogue, err)
			}
		}
		tr := workspace.Trigger{SessionID: m.SessionID, WatchSessionID: o.SessionID, BoundCommandID: "session_tool:source:call", Review: &workspace.TriggerReview{}}
		evidence, err := h.reviewEvidence(ctx, tr, &terminal)
		if channel != (err != nil) || (!channel && (len(evidence.Messages) != 4 || !evidence.Direct || evidence.hasUserText)) {
			t.Fatalf("channel=%v evidence=%v err=%v", channel, evidence, err)
		}
		if channel {
			add(session.DisplayItem{ID: "later", Type: session.DisplayItemUserMessage})
			correction := add(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: terminal.Turn})
			if _, err := h.reviewEvidence(ctx, tr, &correction); err == nil {
				t.Fatal("a later local turn exposed the channel terminal")
			}
		}
	}
}

func TestMainTurnOrigin(t *testing.T) {
	end := &session.DisplayTurn{ID: "current"}
	for _, source := range []string{protocol.RequestSourceSchedule, protocol.RequestSourceTrigger} {
		var p turnParticipation
		p.observe(session.DisplayItem{Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{RequestContext: &protocol.RequestContext{Source: source}}}, end)
		p.observe(session.DisplayItem{Type: session.DisplayItemSteeringMessage, ID: "trigger:id", Turn: end}, end)
		p.observe(session.DisplayItem{Type: session.DisplayItemSteeringMessage, ID: "other", Turn: &session.DisplayTurn{ID: "past"}}, end)
		if p.Origin != source || p.Direct || !p.LastUserMessageAt.IsZero() {
			t.Fatal(p)
		}
	}
}

func TestMainAgentImageOnlyTurn(t *testing.T) {
	for _, end := range []session.DisplayItemType{session.DisplayItemTurnCompleted, session.DisplayItemTurnFailed} {
		h, m, o := mainFixture(t, "http://127.0.0.1:1")
		ctx := t.Context()
		reply := ""
		if end == session.DisplayItemTurnCompleted {
			reply = "image result"
		}
		for _, item := range []session.DisplayItem{
			{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "old request"}}},
			{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "old reply"}}},
			{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "first"}},
			{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "image", Image: &session.DisplayMediaPart{FileID: "private"}}}},
			{Type: end, Turn: &session.DisplayTurn{ID: "second", LastAgentMessage: reply}},
		} {
			if _, err := h.store.AppendDisplayItem(ctx, o.SessionID, item); err != nil {
				t.Fatal(err)
			}
		}
		req := wire.InputRequest{Command: wire.Command{Message: &wire.MessageCommandPayload{Text: "latest"}}}
		h.attachMainContext(ctx, m.SessionID, &req)
		snapshot := referenceText(req)
		if !strings.Contains(snapshot, "user: [attachment omitted]") || strings.Contains(snapshot, "old ") || strings.Contains(snapshot, "private") || !strings.Contains(snapshot, reply) {
			t.Fatalf("%s: %s", end, snapshot)
		}
	}
}
