package workerbase

import (
	"testing"

	"github.com/jayyao97/zotigo/core/protocol"
)

func TestReasoningIsASubsetOfOutput(t *testing.T) {
	n := 3
	sample := protocol.Usage{ReasoningTokens: &n, OutputTokens: 7}.Normalized()
	total := protocol.Usage{}.Add(sample).Add(sample)
	if total.TotalTokens != 14 || total.OutputTokens != 14 || total.ReasoningTokens == nil || *total.ReasoningTokens != 6 {
		t.Fatal(total)
	}
	first := TurnUsageDelta(protocol.Usage{}, sample)
	if first.ReasoningTokens == nil || *first.ReasoningTokens != n {
		t.Fatal(first)
	}
	if TurnUsageDelta(protocol.Usage{OutputTokens: 1}, sample).ReasoningTokens != nil {
		t.Fatal("unknown baseline")
	}
	delta := TurnUsageDelta(sample, total)
	if delta.ReasoningTokens == nil || *delta.ReasoningTokens != 3 || delta.OutputTokens != 7 {
		t.Fatal(delta)
	}
	if total.Add(protocol.Usage{OutputTokens: 2}).ReasoningTokens != nil {
		t.Fatal("partial reporting was presented as complete")
	}
}

func TestTurnUsageDeltaEmptyAfterReasoning(t *testing.T) {
	first, copyCount := 3, 3
	before := protocol.Usage{ReasoningTokens: &first, OutputTokens: 7}
	after := protocol.Usage{ReasoningTokens: &copyCount, OutputTokens: 7}
	for _, unchanged := range []protocol.Usage{before, after} {
		if delta := TurnUsageDelta(before, unchanged); delta != (protocol.Usage{}) {
			t.Fatalf("no inference should produce no usage, got %+v", delta)
		}
	}
	after.OutputTokens++
	if delta := TurnUsageDelta(before, after); delta.ReasoningTokens == nil || *delta.ReasoningTokens != 0 || delta.OutputTokens != 1 {
		t.Fatalf("lost reported zero reasoning on a measured turn: %+v", delta)
	}
}
