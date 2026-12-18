package agent

import (
	"strings"
	"testing"

	"github.com/jayyao97/zotigo/core/compaction"
	"github.com/jayyao97/zotigo/core/protocol"
)

func TestTurnReferenceUsesProviderProjection(t *testing.T) {
	a := calibratedTestAgent()
	a.conversation.history = []protocol.Message{protocol.NewUserMessage("next")}
	ctx := WithTurnContext(t.Context(), "ref data:image/png;base64,AAAA")
	messages, input, _, err := a.buildContext(ctx)
	if err != nil || !strings.Contains(messages[0].Content[0].Text, "[inline media payload omitted]") {
		t.Fatalf("unprojected reference %v %v", messages, err)
	}
	expected := a.compressor.ProjectPrompt(withTurnReference(ctx, a.conversation.history), 2000)
	if input.HistoryDigest != compaction.ContextDigest(expected) {
		t.Fatal("provider and calibration digests differ")
	}
}

func TestTurnReferenceCountsTowardsCompaction(t *testing.T) {
	for _, calibrated := range []bool{false, true} {
		a := calibratedTestAgent()
		history := a.conversation.history
		ctx := WithTurnContext(t.Context(), strings.Repeat("transient-secret ", 400))
		last := len(history) - 1
		if calibrated {
			history[last].Metadata.ContextInput.HistoryDigest = compaction.ContextDigest(withTurnReference(ctx, history[:last]))
		} else {
			history[last].Metadata = nil
			tokens, _ := a.compressor.ContextTokens(history, a.contextPromptLocked())
			a.compressor = compaction.NewCompressor(compaction.CompressorConfig{ContextWindowSize: tokens + 1, TriggerRatio: 1})
		}
		msgs, _, result, err := a.buildContext(ctx)
		if err != nil || result == nil || calibrated && result.OriginalTokens < 527163 {
			t.Fatalf("calibrated=%v result=%+v err=%v", calibrated, result, err)
		}
		if compaction.ContextDigest(msgs) == compaction.ContextDigest(a.conversation.history) {
			t.Fatal("missing temporary reference")
		}
		for _, msg := range a.conversation.history {
			for _, part := range msg.Content {
				if strings.Contains(part.Text, "transient-secret") {
					t.Fatal("temporary reference retained after compaction")
				}
			}
		}
	}
}

func TestTurnContextDoesNotMutateHistory(t *testing.T) {
	history := []protocol.Message{protocol.NewUserMessage("old"), protocol.NewUserMessage("continue")}
	out := withTurnReference(WithTurnContext(t.Context(), "activity"), history)
	if len(out) != 2 || len(out[1].Content) != 2 || out[1].Content[1].Text != "continue" || len(out[0].Content) != 1 {
		t.Fatalf("bad projection: %+v", out)
	}
	if len(history[1].Content) != 1 || history[1].Content[0].Text != "continue" || len(withTurnReference(t.Context(), history)[1].Content) != 1 {
		t.Fatal("reference leaked to history or later turn")
	}
}
