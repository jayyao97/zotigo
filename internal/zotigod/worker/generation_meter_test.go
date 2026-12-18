package worker

import (
	"context"
	"testing"

	"github.com/jayyao97/zotigo/core/observability"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

func TestMainAgentGenerationMeter(t *testing.T) {
	ctx := t.Context()
	source := &sessionlogtest.ItemSource{Items: map[string][]session.DisplayItem{}}
	display := sessionlog.NewLog("test", source)
	meter := &generationMeter{Observer: observability.Noop{}, display: display}
	var late context.Context
	for _, enabled := range []bool{true, false} {
		if _, err := display.StartTurnWithRuntime(ctx, session.DisplayRuntime{MeasureCalls: enabled}); err != nil {
			t.Fatal(err)
		}
		if late != nil {
			meter.EndGeneration(late, observability.GenerationOutput{}, nil, nil)
		}
		for range 2 {
			sample := meter.StartGeneration(ctx, observability.GenerationMain, "fast", nil, nil, nil)
			meter.EndGeneration(sample, observability.GenerationOutput{}, &protocol.Usage{InputTokens: 10, OutputTokens: 2}, nil)
		}
		sample := meter.StartGeneration(ctx, observability.GenerationClassifier, "guard", nil, nil, nil)
		meter.EndGeneration(sample, observability.GenerationOutput{}, nil, context.DeadlineExceeded)
		late = meter.StartGeneration(ctx, observability.GenerationMain, "late", nil, nil, nil)
		if err := display.HandleEvent(ctx, protocol.Event{Type: protocol.EventTypeContentDelta, ContentPartDelta: &protocol.ContentPartDelta{Type: protocol.ContentTypeText, Text: "ok"}}); err != nil {
			t.Fatal(err)
		}
		if err := display.HandleEvent(ctx, protocol.Event{Type: protocol.EventTypeToolCallEnd, ToolCall: &protocol.ToolCall{ID: "spawn", Name: "zotigo_spawn_subagent"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := display.AppendItem(ctx, session.DisplayItem{Type: session.DisplayItemAssistantMessage, Subagent: &session.DisplaySubagent{ToolCallID: "spawn", Usage: &protocol.Usage{InputTokens: 360, OutputTokens: 40}}}); err != nil {
			t.Fatal(err)
		}
		if err := display.HandleEvent(ctx, protocol.NewFinishEvent("stop")); err != nil {
			t.Fatal(err)
		}
		items := source.Items["test"]
		turn := items[len(items)-1].Turn
		if !enabled {
			if turn.FirstTextMS != nil || turn.Generations != nil || turn.ChildUsage != nil {
				t.Fatal("ordinary turn metered")
			}
			continue
		}
		if turn.ChildUsage == nil || turn.ChildUsage.TotalTokens != 400 {
			t.Fatalf("child usage: %+v", turn)
		}
		g := turn.Generations
		if turn.FirstTextMS == nil || len(g) != 2 || g[0].Stage != "main" || g[0].Calls != 2 || g[0].Usage.TotalTokens != 24 || g[1].Stage != "classifier" || g[1].Failures != 1 || g[1].Missing != 1 {
			t.Fatalf("%+v", turn)
		}
	}
}
