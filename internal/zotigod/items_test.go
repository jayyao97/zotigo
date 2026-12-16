package zotigod

import (
	"encoding/json"
	"testing"

	"github.com/jayyao97/zotigo/core/protocol"
	zotigosession "github.com/jayyao97/zotigo/core/session"
)

func TestPublicDisplayTurnIncludesUsage(t *testing.T) {
	usage := protocol.Usage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10, CacheReadInputTokens: 4}
	got := publicDisplayTurn(&zotigosession.DisplayTurn{ID: "turn-1", DurationMS: 1250, Usage: &usage})
	if got == nil || got.Usage == nil || *got.Usage != usage {
		t.Fatalf("public turn usage = %#v, want %#v", got, usage)
	}
}

func TestPublicItemsPreserveCodexActivityMarker(t *testing.T) {
	for _, activity := range []bool{false, true} {
		item := zotigosession.DisplayItem{Type: zotigosession.DisplayItemAssistantMessage, Content: []zotigosession.DisplayContentPart{{Type: "tool_call", ToolCall: &zotigosession.DisplayToolCall{Name: "codex.lookup", CodexActivity: activity}}}}
		data, err := json.Marshal(publicDisplayItem(item))
		if err != nil {
			t.Fatal(err)
		}
		var got zotigosession.DisplayItem
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Content[0].ToolCall.CodexActivity != activity {
			t.Fatalf("lost activity marker: %s", data)
		}
	}
}
