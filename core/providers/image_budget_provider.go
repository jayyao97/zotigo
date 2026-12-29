package providers

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/debug"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/tools"
)

// ErrRequestTooLarge is deliberately distinct from token/context exhaustion.
// Retrying compaction with the same oversized payload cannot recover a 413.
var ErrRequestTooLarge = errors.New("provider: request body too large")

type imageBudgetProvider struct {
	Provider
	limit  int
	images imageCache
}

// ImageTurn remembers the turn boundary and successful reductions for
// an append-only transcript. Steering and recovery can append user-role
// messages without starting a new turn. Its zero value is ready
// for use. A provider can serve multiple agents, so it must not own this state.
type ImageTurn struct {
	last atomic.Pointer[imagePlan]
	// historyStart is set before any steering input can arrive. It excludes
	// transient system prompt messages prepended by the agent.
	historyStart *int
}

func NewImageTurn(historyStart int) *ImageTurn {
	return &ImageTurn{historyStart: &historyStart}
}

type imagePlan struct {
	currentTurn int
	level       int
	omitted     int
}

type imageTurnKey struct{}

// WithImageTurn shares image decisions across sequential main generations.
// Start a fresh turn for a new input, replaced history or changed provider.
func WithImageTurn(ctx context.Context, turn *ImageTurn, promptCount int) context.Context {
	return context.WithValue(ctx, imageTurnKey{}, imageRequest{turn: turn, promptCount: promptCount})
}

type imageRequest struct {
	turn        *ImageTurn
	promptCount int
}

// WithImageBudget is installed by native HTTP adapters alongside their guarded
// transport. Registry-only/custom providers retain their own stream contract.
func WithImageBudget(factory FactoryFunc) FactoryFunc {
	return func(cfg config.ProfileConfig) (Provider, error) {
		limit, err := requestByteLimit(cfg.Params)
		if err != nil {
			return nil, err
		}
		provider, err := factory(cfg)
		if err != nil {
			return nil, err
		}
		return &imageBudgetProvider{Provider: provider, limit: limit}, nil
	}
}

func (p *imageBudgetProvider) StreamChat(ctx context.Context, messages []protocol.Message, toolList []tools.Tool, opts ...StreamChatOption) (<-chan protocol.Event, error) {
	request, _ := ctx.Value(imageTurnKey{}).(imageRequest)
	turn := request.turn
	plan := initialImagePlan(messages)
	if turn != nil {
		if last := turn.last.Load(); last != nil {
			plan = *last
		}
		if turn.historyStart != nil {
			plan.currentTurn = *turn.historyStart + request.promptCount
		}
	}
	prepared, omitted, err := p.images.prepareMessages(ctx, messages, plan, p.limit/2)
	if err != nil {
		return nil, err
	}
	out := make(chan protocol.Event)
	go func() {
		defer close(out)
		// Like the native streams, callers drain through close. Preserve terminal
		// events even after cancellation so usage and final state are not lost.
		send := func(event protocol.Event) { out <- event }
		limit := p.limit
		for attempt := 0; ; attempt++ {
			if err := ctx.Err(); err != nil {
				return
			}
			debug.Logf("provider image budget: attempt=%d limit=%d level=%d omitted=%d newly_omitted=%d", attempt, limit, plan.level, omitted, omitted-plan.omitted)
			plan.omitted = omitted
			budget := &requestBudget{limit: limit}
			attemptCtx, cancel := context.WithCancel(withRequestBudget(ctx, budget))
			stream, callErr := p.Provider.StreamChat(attemptCtx, prepared, toolList, opts...)
			terminal := protocol.NewErrorEvent(callErr)
			emitted := false
			if callErr == nil {
				for event := range stream {
					if event.Type == protocol.EventTypeError && event.Error != nil {
						terminal = event
						cancel()
						// Native adapters close their stream on error. Drain so none
						// can be left blocked sending during retry/cancellation.
						for range stream {
						}
						break
					}
					emitted = true
					send(event)
				}
			}
			cancel()
			debug.Logf("provider request budget: attempt=%d bytes=%d rejected=%v", attempt, budget.wireBytes.Load(), budget.tooLarge.Load())
			if terminal.Error == nil {
				if turn != nil && ctx.Err() == nil {
					turn.last.Store(&plan)
				}
				return
			}
			if !budget.tooLarge.Load() {
				send(terminal)
				return
			}
			// Never replay a partially delivered stream or replay tool execution.
			if emitted || plan.level == 2 || ctx.Err() != nil {
				send(protocol.NewErrorEvent(fmt.Errorf("%w: image reduction could not fit the request; reduce current input/attachments or start a new session (original history is unchanged)", ErrRequestTooLarge)))
				return
			}
			// Enforce strictly smaller serialized requests on the next attempt,
			// including when the upstream limit is smaller than our default.
			// Local rejection records limit+1: retain the configured hard cap
			// while reducing image quality. Halving the whole cap would also
			// remove room for text that image reduction cannot shrink.
			limit = min(limit, int(budget.wireBytes.Load())-1)
			if limit <= 0 {
				send(protocol.NewErrorEvent(ErrRequestTooLarge))
				return
			}
			plan.level++
			prepared, omitted, err = p.images.prepareMessages(ctx, messages, plan, limit/2)
			if err != nil {
				send(protocol.NewErrorEvent(err))
				return
			}
		}
	}()
	return out, nil
}
