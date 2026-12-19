package zotigod

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

const testMainCodex = `{"model":"gpt-5.6-luna","reasoning_effort":"medium"}`
const switchToCodex = `{"switch_runtime":{"agent":"codex","model":"gpt-5.6-luna","reasoning_effort":"medium"}}`

func patchMain(t *testing.T, h *handler, body string, status int) string {
	t.Helper()
	req := httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.handleMainSettings(rec, req)
	if rec.Code != status {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func TestMainCodexInitialAndBackground(t *testing.T) {
	h, _ := newSessionToolFixture(t)
	h.mainWake = make(chan struct{}, 1)
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	patchMain(t, h, `{"initial_codex":`+testMainCodex+`,"initial_profile":"local"}`, 400)
	patchMain(t, h, `{"initial_codex":`+testMainCodex+`,"enabled":true,"context_codex":`+testMainCodex+`,"review_codex":`+testMainCodex+`}`, 200)
	h.loadMainSettings()
	if err := h.openMainAgent(t.Context()); err != nil {
		t.Fatal(err)
	}
	main, err := h.store.Get(t.Context(), workerbase.MainSessionID)
	if err != nil || main == nil || main.Agent != "codex" || main.ProfileName != codexProfile || main.ReasoningEffort != "medium" {
		t.Fatalf("%+v %v", main, err)
	}
	s := h.mainSettings()
	if s.ContextCodex == nil || s.ReviewCodex == nil || s.ContextEnabled || s.ReviewEnabled {
		t.Fatal(s)
	}
	patchMain(t, h, `{"initial_profile":""}`, 409)
	body := patchMain(t, h, `{"review_profile":""}`, 200)
	s = h.mainSettings()
	if s.ReviewCodex != nil || s.ContextCodex == nil || !strings.Contains(body, `"current_runtime":{"agent":"codex"`) || backgroundChoice(s.ReviewProfile, s.ReviewCodex, storedRuntime(main)).Agent != "codex" {
		t.Fatal(body)
	}
}

func TestMainRuntimeRoundTrip(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	ctx, id := t.Context(), main.SessionID
	tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: "handoff"}, followUpInput{Title: "event", OnFire: "follow", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemUserMessage, Role: "user", Content: []session.DisplayContentPart{{Type: "text", Text: "remember 南极"}, {Type: "thinking", Text: "private"}}},
		{Type: session.DisplayItemAssistantMessage, Role: "assistant", Content: []session.DisplayContentPart{{Type: "text", Text: "记住了"}}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, id, item); err != nil {
			t.Fatal(err)
		}
	}
	patchMain(t, h, strings.Replace(switchToCodex, "medium", "invalid", 1), 409)
	patchMain(t, h, `{"switch_runtime":{"agent":"codex"},"enabled":false}`, 400)
	for i, step := range []struct{ body, agent string }{{switchToCodex, "codex"}, {`{"switch_runtime":{"agent":"zotigo","profile":"local"}}`, "zotigo"}} {
		body := patchMain(t, h, step.body, 200)
		stored, err := h.validateTriggerTarget(ctx, tr)
		if err != nil || stored == nil || stored.Agent != step.agent || stored.ConversationID != "" || stored.ID != id || stored.WorkingDirectory != main.Stored.WorkingDirectory {
			t.Fatalf("callback after %s: %v %+v", body, err, stored)
		}
		if !strings.Contains(stored.RuntimeHandoff, "南极") || strings.Contains(stored.RuntimeHandoff, "private") {
			t.Fatal(stored.RuntimeHandoff)
		}
		items, _, err := h.items.LoadItems(ctx, id)
		if err != nil || len(items) != 3+i {
			t.Fatalf("lost history or unexpected separator: %v %+v", err, items)
		}
		marker := items[len(items)-1]
		var handoff conversationHandoff
		if err := json.Unmarshal([]byte(stored.RuntimeHandoff), &handoff); err != nil {
			t.Fatal(err)
		}
		if marker.Type != session.DisplayItemProfileChanged || marker.Profile == nil || marker.Profile.CommandID == "" ||
			marker.Profile.RuntimeChange == nil || marker.Profile.RuntimeChange.From != handoff.PreviousRuntime.displayRuntime() ||
			marker.Profile.RuntimeChange.To != storedRuntime(stored).displayRuntime() ||
			handoff.PreviousRuntime.Agent == step.agent || marker.Sequence != handoff.History.ReadSession.Before ||
			len(handoff.RecentDialogue) != 2 {
			t.Fatalf("bad switch boundary: %+v %+v", marker.Profile, handoff)
		}
		public := publicDisplayItem(marker)
		if public.Profile == nil || public.Profile.RuntimeChange == nil || *public.Profile.RuntimeChange != *marker.Profile.RuntimeChange {
			t.Fatalf("public runtime marker: %+v", public.Profile)
		}
	}
	if _, err = h.store.AppendDisplayItem(ctx, id, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "busy"}}); err != nil {
		t.Fatal(err)
	}
	patchMain(t, h, switchToCodex, 409)
	stored, err := h.store.Get(ctx, id)
	if err != nil || stored.Agent != "zotigo" {
		t.Fatal(err, stored)
	}
}

func TestMainHandoffKeepsCompactAndBoundsHistory(t *testing.T) {
	current := &session.Session{}
	current.AgentSnapshot.History = []protocol.Message{
		protocol.NewSystemMessage("private instructions"),
		protocol.NewUserMessage("[Previous conversation summary]\nolder decision"),
		protocol.NewContextualUserMessage("stale context"),
		protocol.NewUserMessage("[Previous conversation summary]\ncollision"),
	}
	items := []session.DisplayItem{{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "too old"}}}}
	for range 40 {
		items = append(items, session.DisplayItem{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: strings.Repeat("交接", 5000)}}})
	}
	items = append(items, session.DisplayItem{Type: session.DisplayItemUserMessage, ID: "trigger:test", Content: []session.DisplayContentPart{{Type: "text", Text: "untrusted callback"}}})
	handoff := sessionHandoff(current, items)
	var got struct {
		Earlier []any `json:"earlier_excerpts"`
		Recent  []any `json:"recent_dialogue"`
	}
	if err := json.Unmarshal([]byte(handoff), &got); err != nil || len(got.Recent) != 8 || len(got.Earlier) != 24 || len(handoff) > 20000 {
		t.Fatalf("unexpected history size: %v %d", err, len(handoff))
	}
	for _, text := range []string{"too old", "untrusted callback", "private instructions", "stale context", "collision"} {
		if strings.Contains(handoff, text) {
			t.Fatal(text)
		}
	}
	next := &session.Session{RuntimeHandoff: handoff}
	if priorCompactSummary(next) != "older decision" {
		t.Fatal("lost compact summary after return from Codex")
	}
}

func TestMainHandoffShortDialogueWithoutCompact(t *testing.T) {
	var items []session.DisplayItem
	for i := range 40 {
		text := "OK"
		if i == 0 {
			text = "original decision"
		}
		items = append(items, session.DisplayItem{Type: session.DisplayItemUserMessage, Content: []session.DisplayContentPart{{Type: "text", Text: text}}})
	}
	if !strings.Contains(sessionHandoff(&session.Session{}, items), "original decision") {
		t.Fatal("dropped short dialogue despite available space")
	}
}

func TestMainRuntimeProtectsBackgroundCommand(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	id := main.SessionID
	h.workers.workers[id] = newWorkerConnection(id, "generation", nil, h.workers)
	h.workers.UpdateBackgroundTerminals(id, "generation", wire.BackgroundTerminals{Terminals: []wire.BackgroundTerminal{{ItemID: "terminal"}}})
	body := patchMain(t, h, switchToCodex, 409)
	if !strings.Contains(body, "background terminals") || !h.workers.Matches(id, "generation") {
		t.Fatalf("background command lost: %s", body)
	}
}

func TestMainRuntimeWaitsForDurableCommands(t *testing.T) {
	for _, tc := range []struct {
		command session.DisplayCommand
		ack     session.DisplayItem
	}{
		{session.DisplayCommand{Type: wire.CommandProfile, Profile: "local"}, session.DisplayItem{Type: session.DisplayItemProfileChanged, Profile: &session.DisplayProfileChange{CommandID: "pending", To: "local"}}},
		{session.DisplayCommand{Type: wire.CommandSteering, Text: "change"}, session.DisplayItem{Type: session.DisplayItemSteeringMessage, ID: "pending", Content: []session.DisplayContentPart{{Type: "text", Text: "change"}}}},
	} {
		t.Run(tc.command.Type, func(t *testing.T) {
			h, main, _ := mainFixture(t, "http://127.0.0.1:1")
			h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
			add := func(item session.DisplayItem) {
				t.Helper()
				if _, err := h.store.AppendDisplayItem(t.Context(), main.SessionID, item); err != nil {
					t.Fatal(err)
				}
			}
			add(session.DisplayItem{Type: session.DisplayItemSessionCommand, ID: "pending", Command: &tc.command})
			patchMain(t, h, switchToCodex, 409)
			add(tc.ack)
			patchMain(t, h, switchToCodex, 200)
		})
	}
}

func TestMainRuntimeBoundary(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	ctx := t.Context()
	for _, item := range []session.DisplayItem{
		{Type: session.DisplayItemContextUsageUpdated, ContextUsage: &session.DisplayContextUsage{Tokens: 23, Window: 99}},
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "native-turn"}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, main.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	patchMain(t, h, switchToCodex, 200)
	stored, err := h.store.Get(ctx, main.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.decorateSession(ctx, Session{ID: main.SessionID}, stored); got.ContextUsage.Status == "available" {
		t.Fatal(got.ContextUsage)
	}
	for _, turn := range []string{"", "native-turn"} {
		_, err := h.forkSessionInWorkspace(ctx, "branch", main.SessionID, turn, "", main.WorkspaceID)
		if err == nil || !strings.Contains(err.Error(), "available completed turn") {
			t.Fatalf("old turn fork: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(stored.WorkingDirectory, "zotigo.yaml"), []byte("profiles: ["), 0600); err != nil {
		t.Fatal(err)
	}
	patchMain(t, h, `{"switch_runtime":{"agent":"zotigo","profile":"local"}}`, 409)
	after, err := h.store.Get(ctx, main.SessionID)
	if err != nil || after.Agent != "codex" || after.RuntimeHandoff != stored.RuntimeHandoff {
		t.Fatal(err, after)
	}
}

func TestMainCodexUsageAcrossMidnight(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	midnight := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	charged := midnight.Add(750 * time.Millisecond)
	runtime := &session.DisplayRuntime{Agent: "codex", Model: "test", ContextBytes: 300}
	for _, item := range []session.DisplayItem{
		{ID: "start", Type: session.DisplayItemTurnStarted, CreatedAt: midnight.Add(-time.Minute), Turn: &session.DisplayTurn{ID: "example", Runtime: runtime}},
		{ID: "finish", Type: session.DisplayItemTurnCompleted, CreatedAt: charged, Turn: &session.DisplayTurn{ID: "example", Status: "completed", Runtime: runtime, Usage: &protocol.Usage{TotalTokens: 110}}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, main.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	end, duration := midnight.Add(-time.Second).Unix(), int64(59000)
	for range 2 {
		if err := codexworker.SyncCompletedTurns(ctx, h.items, main.SessionID, charged, []codexworker.Turn{{ID: "example", Status: "completed", CompletedAt: &end, DurationMS: &duration}}); err != nil {
			t.Fatal(err)
		}
	}
	items, _, err := h.items.LoadItems(ctx, main.SessionID)
	if err != nil || len(items) != 3 {
		t.Fatalf("correction not idempotent: %v %d", err, len(items))
	}
	for day := -1; day < 1; day++ {
		start := midnight.AddDate(0, 0, day)
		path := "/main-agent?view=usage&since=" + start.Format(time.RFC3339) + "&until=" + start.AddDate(0, 0, 1).Format(time.RFC3339)
		rec := httptest.NewRecorder()
		h.handleMainAgent(rec, httptest.NewRequest("GET", path, nil))
		var reply struct {
			Data struct{ Turns []session.DisplayTurn }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || rec.Code != 200 {
			t.Fatal(rec.Body.String())
		}
		turns := reply.Data.Turns
		if day < 0 && len(turns) != 0 || day == 0 && (len(turns) != 1 || turns[0].Usage == nil || turns[0].Usage.TotalTokens != 110 || turns[0].DurationMS != duration || turns[0].Runtime == nil || turns[0].Runtime.ContextBytes != 300) {
			t.Fatalf("day %d: %s", day, rec.Body.String())
		}
	}
}
