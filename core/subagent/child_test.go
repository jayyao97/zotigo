package subagent

import (
	"testing"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/transport"
)

func TestMissingChildDecisionsAreDenied(t *testing.T) {
	pending := []*agent.PendingAction{{ToolCallID: "one"}, {ToolCallID: "two"}, {ToolCallID: "three"}}
	denied := DeniedToolResults([]transport.ApprovalResult{{ToolCallID: "one", Approved: true}, {ToolCallID: "two", Reason: "declined"}}, pending)
	if len(denied) != 2 || denied["two"].Reason != "declined" || !denied["three"].IsError {
		t.Fatal(denied)
	}
}

func TestEmptyRoundDoesNotReuseLastReport(t *testing.T) {
	history := []protocol.Message{protocol.NewUserMessage("review"), protocol.NewAssistantMessage("previous")}
	if LatestReport(history) != "previous" {
		t.Fatal("missing report")
	}
	history = append(history, protocol.NewUserMessage("check again"), protocol.NewAssistantMessage(" "))
	if LatestReport(history) != "" {
		t.Fatal("stale report")
	}
}
