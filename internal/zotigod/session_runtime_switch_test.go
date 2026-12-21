package zotigod

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
)

func TestHandoffDirectBudget(t *testing.T) {
	for _, c := range []struct {
		n, bytes int
		direct   bool
	}{{0, 0, true}, {8, 512, true}, {8, 513, false}, {9, 1, false}, {1, 1200, true}, {1, 1201, false}} {
		items := make([]session.DisplayItem, c.n)
		for i := range items {
			items[i] = session.DisplayItem{Sequence: uint64(i + 1), Type: session.DisplayItemUserMessage, Role: "user", Content: []session.DisplayContentPart{{Type: "text", Text: strings.Repeat("a", c.bytes)}}}
		}
		got := buildHandoff(&session.Session{}, items, "", excerptBudget)
		if got.fitsDirectly() != c.direct {
			t.Errorf("%+v", c)
		}
	}
}

func TestOrdinaryRuntimeSwitch(t *testing.T) {
	h, _, caller := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	ctx, id := t.Context(), caller.SessionID
	h.workers.Detach(id)
	if err := h.store.(*session.FileStore).UpdateProfile(ctx, id, "local", time.Now()); err != nil {
		t.Fatal(err)
	}
	add := func(item session.DisplayItem) session.DisplayItem {
		t.Helper()
		item, err := h.store.AppendDisplayItem(ctx, id, item)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	add(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed"}})
	change := func(target string, code int) *session.Session {
		t.Helper()
		rec := httptest.NewRecorder()
		h.handleRuntimeSwitch(rec, httptest.NewRequest("POST", "/sessions/"+id+"/runtime", strings.NewReader(target)), id)
		if rec.Code != code {
			t.Fatalf("%d: %s", rec.Code, rec.Body)
		}
		stored, err := h.store.Get(ctx, id)
		if err != nil || stored == nil || stored.ID != id {
			t.Fatal(err)
		}
		if code == 200 && (!strings.Contains(rec.Body.String(), id) || !strings.Contains(rec.Body.String(), `"agent":"`+stored.Agent+`"`)) {
			t.Fatal(rec.Body)
		}
		return stored
	}
	const codex = `{"agent":"codex","model":"gpt-5.6-luna","reasoning_effort":"medium"}`
	const native = `{"agent":"zotigo","profile":"local"}`
	h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview {
		t.Fatal("short conversation called a model")
		return workspace.TriggerReview{}
	}
	saved := change(codex, 200)
	if saved.Agent != "codex" || !strings.Contains(saved.RuntimeHandoff, "test") {
		t.Fatal(saved.RuntimeHandoff)
	}
	old := add(session.DisplayItem{Type: session.DisplayItemUserMessage, Role: "user", Content: []session.DisplayContentPart{{Type: "text", Text: strings.Repeat("甲", 501) + "outside-excerpt"}}})
	fail := func() {
		t.Helper()
		s := change(native, 409)
		if s.Agent != saved.Agent || s.RuntimeHandoff != saved.RuntimeHandoff || s.SnapshotVersion != saved.SnapshotVersion {
			t.Error("changed runtime on failure")
		}
	}
	for _, result := range []workspace.TriggerReview{{Error: "timeout", Summary: `{"summary":"incomplete"}`}, {Summary: "bad json"}, {Summary: `{"summary":" "}`}} {
		h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview { return result }
		fail()
	}
	items, _, err := h.items.LoadItems(ctx, id)
	if err != nil || items[len(items)-1].Sequence != old.Sequence {
		t.Fatal("unexpected marker", err)
	}
	checkSwitching := func(want bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.handleSessionGet(rec, httptest.NewRequest("GET", "/sessions/"+id, nil), id)
		var got Session
		if err := decodeAPIData(t, rec.Body.Bytes(), &got); err != nil || got.RuntimeSwitching != want || got.Working {
			t.Fatalf("switching=%t, working=%t, err=%v", got.RuntimeSwitching, got.Working, err)
		}
	}
	checkSwitching(false)
	concurrent := true
	h.compactRuntime = func(_ context.Context, m mainInference, _, data string) workspace.TriggerReview {
		checkSwitching(true)
		if m.Agent != "codex" || m.ReasoningEffort != "medium" || !strings.Contains(data, "outside-excerpt") {
			t.Fatal("missing compact input")
		}
		if concurrent {
			add(session.DisplayItem{Type: session.DisplayItemAssistantMessage, Role: "assistant", Content: []session.DisplayContentPart{{Type: "text", Text: "updated"}}})
		}
		return workspace.TriggerReview{Summary: `{"summary":"confirmed"}`}
	}
	fail()
	checkSwitching(false)
	concurrent = false
	caller.Stored = change(native, 200)
	checkSwitching(false)
	var got conversationHandoff
	if err := json.Unmarshal([]byte(caller.Stored.RuntimeHandoff), &got); err != nil || got.CompactSummary != "confirmed" || got.History.ReadSession.SessionID != id || caller.Stored.Agent != "zotigo" {
		t.Fatal(err, caller.Stored.RuntimeHandoff)
	}
	args, _ := json.Marshal(got.History.ReadSession)
	history, err := h.readToolSession(ctx, caller, args)
	raw, _ := json.Marshal(history)
	if err != nil || !strings.Contains(string(raw), "outside-excerpt") || !strings.Contains(string(raw), "updated") {
		t.Fatal(err, history)
	}
}

func TestSwitchChecksExternalCodexHistory(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	patchMain(t, h, switchToCodex, 200)
	ctx, id := t.Context(), main.SessionID
	store := h.store.(*session.FileStore)
	if err := store.UpdateBackendBinding(ctx, id, "codex", "", "external", ""); err != nil {
		t.Fatal(err)
	}
	rpc := &codexSyncRPC{thread: codexworker.Thread{ID: "external", UpdatedAt: time.Now().Unix(), Turns: []codexworker.Turn{{ID: "first", Status: "inProgress"}}}}
	h.codexSync = &codexSessionSyncer{host: &codexSyncHost{rpc: rpc}, items: h.items}
	target := runtimeSelection{Agent: "zotigo", Profile: "local"}
	if err := h.switchRuntime(ctx, id, target, nil); err == nil {
		t.Fatal("switched away from an external turn")
	}
	rpc.thread.Turns[0].Status = "completed"
	rpc.thread.Turns[0].Items = []codexworker.ThreadItem{{ID: "first-answer", Type: "agentMessage", Text: "from Codex App " + strings.Repeat("x", 1500)}}
	h.compactRuntime = func(_ context.Context, _ mainInference, _, input string) workspace.TriggerReview {
		if !strings.Contains(input, "from Codex App") {
			t.Fatal("missed external history")
		}
		if len(rpc.thread.Turns) == 1 {
			rpc.thread.Turns = append(rpc.thread.Turns, codexworker.Turn{ID: "second", Status: "completed", Items: []codexworker.ThreadItem{{ID: "second-answer", Type: "agentMessage", Text: "during compact"}}})
		}
		return workspace.TriggerReview{Summary: `{"summary":"complete"}`}
	}
	if err := h.switchRuntime(ctx, id, target, nil); err == nil || !strings.Contains(err.Error(), "session changed") {
		t.Fatalf("stale handoff: %v", err)
	}
	if err := h.switchRuntime(ctx, id, target, nil); err != nil {
		t.Fatal(err)
	}
	stored, err := store.Get(ctx, id)
	if err != nil || !strings.Contains(stored.RuntimeHandoff, "during compact") {
		t.Fatalf("missing external turn: %v", err)
	}
}
