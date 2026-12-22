package openai

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jayyao97/zotigo/core/debug"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/respjson"
)

type ChatProvider struct {
	client          openai.ChatCompletionService
	model           string
	reasoningEffort string // "", "low", "medium", "high" — default for calls
	maxOutputTokens int64
}

func (p *ChatProvider) Name() string {
	return "openai-chat"
}

func (p *ChatProvider) StreamChat(ctx context.Context, messages []protocol.Message, toolsList []tools.Tool, opts ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	resolved := providers.ResolveOptions(opts)
	effort := resolved.ReasoningEffort
	if effort == "" {
		effort = p.reasoningEffort
	}

	params, err := convertToChatParams(messages, toolsList, effort, resolved.ToolChoice)
	if err != nil {
		return nil, err
	}

	params.Model = p.model
	params.MaxCompletionTokens = openai.Int(p.maxOutputTokens)
	start := time.Now()
	debug.Logf("openai stream start model=%s messages=%d tools=%d reasoning=%s", p.model, len(messages), len(toolsList), effort)

	stream := p.client.NewStreaming(ctx, params)

	ch := make(chan protocol.Event)

	go func() {
		defer close(ch)
		defer func() { _ = stream.Close() }()

		acc := openai.ChatCompletionAccumulator{}
		var rejectedToolDelta bool

		contentStarted := false
		hasOutput := false
		contentIndex := 0
		var finishReason string
		var lastUsage *openai.CompletionUsage
		var firstChunkAt time.Time

		for stream.Next() {
			if firstChunkAt.IsZero() {
				firstChunkAt = time.Now()
				debug.Logf("openai stream first_chunk model=%s ttft=%s", p.model, firstChunkAt.Sub(start).Round(time.Millisecond))
			}
			chunk := stream.Current()
			accepted := acc.AddChunk(chunk)

			// The final chunk (with empty choices) carries full usage including
			// PromptTokensDetails. The SDK accumulator doesn't accumulate nested
			// detail fields, so we capture the raw usage from the last chunk.
			if chunk.Usage.TotalTokens > 0 || chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 {
				u := chunk.Usage
				lastUsage = &u
			}

			for _, choice := range chunk.Choices {
				if choice.Index != 0 {
					continue
				}

				delta := choice.Delta

				// 1. Reasoning Delta (non-standard OpenAI fields).
				// DeepSeek, llama.cpp (--reasoning-format deepseek), OpenRouter,
				// and gpt-oss all stream thinking content under custom keys that
				// the official SDK drops into ExtraFields. Surface them as
				// reasoning content so the TUI can render a Thinking block.
				if text := extractReasoningDelta(delta.JSON.ExtraFields); text != "" {
					ch <- protocol.NewReasoningDeltaEvent(text)
				}

				// 2. Content Delta
				if delta.Content != "" {
					hasOutput = true
					contentStarted = true
					ch <- protocol.Event{
						Type:             protocol.EventTypeContentDelta,
						Index:            contentIndex,
						ContentPartDelta: &protocol.ContentPartDelta{Text: delta.Content},
					}
				}

				// 3. Tool Call Delta
				if len(delta.ToolCalls) > 0 {
					if !accepted {
						rejectedToolDelta = true
					}
					for _, tc := range delta.ToolCalls {
						idx := max(0, int(tc.Index))
						ch <- protocol.Event{
							Type:  protocol.EventTypeToolCallDelta,
							Index: idx,
							ToolCallDelta: &protocol.ToolCallDelta{
								ID:        tc.ID,
								Name:      tc.Function.Name,
								Arguments: tc.Function.Arguments,
							},
						}
					}
				}

				// 4. Content End
				if content, ok := acc.JustFinishedContent(); ok {
					if contentStarted {
						ch <- protocol.Event{
							Type:  protocol.EventTypeContentEnd,
							Index: contentIndex,
							ContentPart: &protocol.ContentPart{
								Type: protocol.ContentTypeText,
								Text: content,
							},
						}
						contentStarted = false
					}
				}

				// 5. Finish Reason — save it but don't return yet;
				// the usage chunk (with empty choices) arrives after this.
				if choice.FinishReason != "" {
					if contentStarted {
						ch <- protocol.Event{
							Type:  protocol.EventTypeContentEnd,
							Index: contentIndex,
						}
						contentStarted = false
					}
					finishReason = choice.FinishReason
				}
			}
		}

		if err := stream.Err(); err != nil {
			debug.Logf("openai stream error model=%s duration=%s err=%v", p.model, time.Since(start).Round(time.Millisecond), err)
			ch <- streamErrorEvent(err, chatUsage(lastUsage))
			return
		}

		// A comment-only stream has no model result. A synthetic empty finish
		// could trigger another generation in the caller.
		if !hasOutput && finishReason == "" {
			event := protocol.NewErrorEvent(errors.New("chat stream ended before a terminal event"))
			event.MissingTerminal = true
			event.Usage = chatUsage(lastUsage)
			ch <- event
			return
		}

		// The SDK's JustFinishedToolCall depends on delta type transitions.
		// Even empty content can mask a tool delta, and parallel calls can
		// interleave. Publish the accumulated calls once, in index order,
		// only after a successful terminal frame and a clean stream.
		if finishReason == "tool_calls" || finishReason == "stop" {
			var calls []openai.ChatCompletionMessageToolCallUnion
			if len(acc.Choices) > 0 {
				calls = acc.Choices[0].Message.ToolCalls
			}
			if rejectedToolDelta || (finishReason == "tool_calls" && len(calls) == 0) {
				ch <- streamErrorEvent(errors.New("chat stream missing tool call data"), chatUsage(lastUsage))
				return
			}
			for _, call := range calls {
				if call.ID == "" || call.Function.Name == "" {
					ch <- streamErrorEvent(errors.New("chat stream missing tool call ID or function name"), chatUsage(lastUsage))
					return
				}
			}
			for idx, call := range calls {
				ch <- protocol.Event{
					Type:  protocol.EventTypeToolCallEnd,
					Index: idx,
					ToolCall: &protocol.ToolCall{
						Index:     idx,
						ID:        call.ID,
						Name:      call.Function.Name,
						Arguments: call.Function.Arguments,
					},
				}
			}
		}

		// Emit finish event after stream ends with usage from the final chunk
		reason := mapFinishReason(finishReason)
		finishEvt := protocol.NewFinishEvent(reason)
		finishEvt.MissingTerminal = finishReason == ""
		finishEvt.Usage = chatUsage(lastUsage)
		debug.Logf(
			"openai stream end model=%s duration=%s finish=%s usage_in=%d usage_out=%d usage_total=%d",
			p.model,
			time.Since(start).Round(time.Millisecond),
			reason,
			func() int {
				if lastUsage == nil {
					return 0
				}
				return int(lastUsage.PromptTokens)
			}(),
			func() int {
				if lastUsage == nil {
					return 0
				}
				return int(lastUsage.CompletionTokens)
			}(),
			func() int {
				if lastUsage == nil {
					return 0
				}
				return int(lastUsage.TotalTokens)
			}(),
		)
		ch <- finishEvt
	}()

	return ch, nil
}

func chatUsage(u *openai.CompletionUsage) *protocol.Usage {
	if u == nil {
		return nil
	}
	usage := openAIUsage(u.PromptTokens, u.PromptTokensDetails.CachedTokens,
		u.CompletionTokens, u.TotalTokens, u.PromptTokensDetails.RawJSON())
	if details := u.CompletionTokensDetails; details.JSON.ReasoningTokens.Valid() {
		count := int(details.ReasoningTokens)
		usage.ReasoningTokens = &count
	}
	return usage
}

// reasoningDeltaKeys enumerates the non-standard JSON keys different
// OpenAI-compatible servers use to stream thinking content alongside
// the regular `content` field. We probe each in order and return the
// first non-empty string found on a given chunk.
//
//   - reasoning_content: DeepSeek, llama.cpp (--reasoning-format deepseek),
//     Qwen3-thinking via llama.cpp, gpt-oss
//   - reasoning:         OpenRouter passthrough, some LM Studio builds
//   - thinking:          occasional older llama.cpp builds
var reasoningDeltaKeys = []string{"reasoning_content", "reasoning", "thinking"}

// extractReasoningDelta pulls a thinking-content fragment out of the
// SDK's ExtraFields map for a single streaming chunk. Returns "" when
// no recognized key carries a non-empty string.
func extractReasoningDelta(extra map[string]respjson.Field) string {
	if len(extra) == 0 {
		return ""
	}
	for _, key := range reasoningDeltaKeys {
		f, ok := extra[key]
		if !ok || !f.Valid() {
			continue
		}
		var s string
		if err := json.Unmarshal([]byte(f.Raw()), &s); err != nil {
			continue
		}
		if s != "" {
			return s
		}
	}
	return ""
}

func mapFinishReason(fr string) protocol.FinishReason {
	switch fr {
	case "stop":
		return protocol.FinishReasonStop
	case "length":
		return protocol.FinishReasonLength
	case "tool_calls":
		return protocol.FinishReasonToolCalls
	case "content_filter":
		return protocol.FinishReasonContentFilter
	default:
		return protocol.FinishReasonUnknown
	}
}
