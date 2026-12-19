package zotigod

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestMainHandoffReference(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	ctx := t.Context()
	add := func(text string) session.DisplayItem {
		t.Helper()
		item, err := h.store.AppendDisplayItem(ctx, main.SessionID, session.DisplayItem{Type: session.DisplayItemUserMessage, Role: "user", Content: []session.DisplayContentPart{{Type: "text", Text: text}}})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	old := add(strings.Repeat("记录", 250) + "outside-excerpt")
	patchMain(t, h, switchToCodex, 200)
	add("after-switch")
	stored, err := h.store.Get(ctx, main.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	main.Stored = stored
	raw := stored.RuntimeHandoff
	var got conversationHandoff
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.PreviousRuntime.Profile != "local" || got.History.ThroughSequence != old.Sequence || got.History.ReadSession.Before != old.Sequence+1 ||
		len(got.RecentDialogue) != 1 || !got.RecentDialogue[0].Truncated || got.RecentDialogue[0].Sequence != old.Sequence ||
		got.RecentDialogue[0].Timestamp != old.CreatedAt.UTC().Format(time.RFC3339Nano) ||
		strings.Contains(raw, "outside-excerpt") || strings.Contains(raw, "after-switch") {
		t.Fatalf("bad handoff: %s", raw)
	}
	args, _ := json.Marshal(got.History.ReadSession)
	history, err := h.readToolSession(ctx, main, args)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(history)
	if !strings.Contains(string(data), "outside-excerpt") || strings.Contains(string(data), "after-switch") {
		t.Fatalf("bad history: %s", data)
	}

	// Only one keyed user-context section on the first input and a full rebuild.
	b := prompt.NewUserContextBuilder()
	user := workerbase.NewMainUserContext(b, t.TempDir(), stored.RuntimeHandoff)
	var previous *prompt.UserContextState
	for _, full := range []bool{true, false, true} {
		if full {
			previous = nil
		}
		user.Reset()
		extra, _ := user.Prepare(wire.InputRequest{}, previous, false)
		update, state, err := b.BuildUpdate(prompt.PromptContext{}, previous)
		if err != nil || strings.Contains(extra, raw) || strings.Contains(update, raw) != full || strings.Count(update, raw) > 1 ||
			strings.Contains(workerbase.MainSystemPrompt, raw) {
			t.Fatalf("invalid context update: %v %s", err, update)
		}
		previous = &state
	}
}

func TestMainHandoffVisibleDialogueOnly(t *testing.T) {
	text := func(value string) []session.DisplayContentPart {
		return []session.DisplayContentPart{{Type: "text", Text: value}}
	}
	raw := sessionHandoff(&session.Session{}, []session.DisplayItem{
		{Sequence: 1, Type: session.DisplayItemUserMessage, ID: "session_tool:foreign", Content: text("forbidden")},
		{Sequence: 2, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{RequestContext: &protocol.RequestContext{}}, Content: text("forbidden")},
		{Sequence: 3, Type: session.DisplayItemAssistantMessage, Subagent: &session.DisplaySubagent{}, Content: text("forbidden")},
		{Sequence: 4, Type: session.DisplayItemAssistantMessage, Content: append(text("</main_reference>"), session.DisplayContentPart{Type: "thinking", Text: "forbidden"}, session.DisplayContentPart{Type: "tool_call", ToolCall: &session.DisplayToolCall{Arguments: "forbidden"}})},
		{Sequence: 5, Type: session.DisplayItemSteeringMessage, Command: &session.DisplayCommand{Text: "correction"}},
		{Sequence: 6, Type: session.DisplayItemApprovalRequest, Content: text("forbidden")},
	})
	var got conversationHandoff
	if err := json.Unmarshal([]byte(raw), &got); err != nil || strings.Contains(raw, "forbidden") || strings.Contains(raw, "</main_reference>") ||
		got.History.ThroughSequence != 6 || len(got.RecentDialogue) != 2 || got.RecentDialogue[0].Role != "assistant" ||
		got.RecentDialogue[0].Text != "</main_reference>" || got.RecentDialogue[1].Role != "user" || !got.RecentDialogue[1].Steering ||
		got.RecentDialogue[1].Text != "correction" {
		t.Fatalf("bad projection: %v %s", err, raw)
	}
}

func TestMainHandoffSteeringOrder(t *testing.T) {
	text := func(value string) []session.DisplayContentPart {
		return []session.DisplayContentPart{{Type: "text", Text: value}}
	}
	raw := sessionHandoff(&session.Session{}, []session.DisplayItem{
		{Sequence: 10, Type: session.DisplayItemUserMessage, Content: text("plan")},
		{Sequence: 11, Type: session.DisplayItemSteeringMessage, ID: "change", Content: text("correction")},
		{Sequence: 12, Type: session.DisplayItemAssistantMessage, BeforeInputID: "change", Content: text("interrupted")},
		{Sequence: 13, Type: session.DisplayItemAssistantMessage, Content: text("updated")},
	})
	var got conversationHandoff
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	var order []uint64
	for _, line := range got.RecentDialogue {
		order = append(order, line.Sequence)
	}
	if !slices.Equal(order, []uint64{10, 12, 11, 13}) || got.History.ReadSession.Before != 14 {
		t.Fatal(raw)
	}
}

func sessionHandoff(current *session.Session, items []session.DisplayItem) string {
	data, _ := json.Marshal(buildHandoff(current, items, priorCompactSummary(current), excerptBudget))
	return string(data)
}
