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
