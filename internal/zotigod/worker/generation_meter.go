package worker

import (
	"context"
	"time"

	"github.com/jayyao97/zotigo/core/observability"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

// Retain the configured observer, including its span context and close path.
type generationMeter struct {
	observability.Observer
	display *sessionlog.Log
}

type measurementKey struct{}
type measurement struct {
	turn, stage, model string
	start              time.Time
}

func (m *generationMeter) StartGeneration(ctx context.Context, kind observability.GenerationKind, model string, msgs []protocol.Message, available []tools.Tool, metadata map[string]any) context.Context {
	ctx = m.Observer.StartGeneration(ctx, kind, model, msgs, available, metadata)
	sample := measurement{turn: m.display.CurrentTurnID(), stage: string(kind), model: model, start: time.Now()}
	return context.WithValue(ctx, measurementKey{}, sample)
}

func (m *generationMeter) EndGeneration(ctx context.Context, output observability.GenerationOutput, usage *protocol.Usage, err error) {
	if sample, ok := ctx.Value(measurementKey{}).(measurement); ok {
		m.display.RecordGeneration(sample.turn, sample.stage, sample.model, time.Since(sample.start), usage, err != nil)
	}
	m.Observer.EndGeneration(ctx, output, usage, err)
}
