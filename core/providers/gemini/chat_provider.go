package gemini

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/tools"
	"google.golang.org/genai"
)

// ChatProvider implements providers.Provider for Google Gemini.
type ChatProvider struct {
	client        *genai.Client
	model         string
	temperature   *float32
	maxTokens     int32
	thinkingLevel string // "", "low", "medium", "high"
}

func (p *ChatProvider) Name() string {
	return "gemini-chat"
}

func (p *ChatProvider) StreamChat(ctx context.Context, messages []protocol.Message, toolsList []tools.Tool, opts ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	resolved := providers.ResolveOptions(opts)
	contents, config, err := convertToGeminiParams(messages, toolsList, resolved.ToolChoice)
	if err != nil {
		return nil, err
	}

	if p.temperature != nil {
		config.Temperature = p.temperature
	}
	if p.maxTokens > 0 {
		config.MaxOutputTokens = p.maxTokens
	}

	// Configure thinking — per-call override wins over the provider default.
	level := resolved.ReasoningEffort
	if level == "" {
		level = p.thinkingLevel
	}
	if level != "" {
		tc := &genai.ThinkingConfig{IncludeThoughts: true}
		switch level {
		case "low":
			tc.ThinkingLevel = genai.ThinkingLevelLow
		case "medium":
			tc.ThinkingLevel = genai.ThinkingLevelMedium
		case "high":
			tc.ThinkingLevel = genai.ThinkingLevelHigh
		}
		config.ThinkingConfig = tc
	}

	ch := make(chan protocol.Event)

	go func() {
		defer close(ch)

		contentStarted := false
		contentIndex := 0
		toolCallIndex := 0

		var lastUsageMetadata *genai.GenerateContentResponseUsageMetadata
		blocked := false

		for resp, err := range p.client.Models.GenerateContentStream(ctx, p.model, contents, config) {
			if err != nil {
				ch <- protocol.NewErrorEvent(providers.WrapIfContextLength(err))
				return
			}

			if resp == nil {
				continue
			}

			// Track usage metadata from each chunk (last one has final counts)
			if resp.UsageMetadata != nil {
				lastUsageMetadata = resp.UsageMetadata
			}
			if feedback := resp.PromptFeedback; feedback != nil && feedback.BlockReason != "" && feedback.BlockReason != genai.BlockedReasonUnspecified {
				blocked = true
			}
			if len(resp.Candidates) == 0 {
				continue
			}

			candidate := resp.Candidates[0]

			if candidate.Content != nil {
				for _, part := range candidate.Content.Parts {
					// Thinking/reasoning content (Gemini thought parts)
					if part.Thought && part.Text != "" {
						ch <- protocol.NewReasoningDeltaEvent(part.Text)
						continue
					}

					// Text content
					if part.Text != "" {
						contentStarted = true
						ch <- protocol.Event{
							Type:             protocol.EventTypeContentDelta,
							Index:            contentIndex,
							ContentPartDelta: &protocol.ContentPartDelta{Text: part.Text},
						}
					}

					// Function call
					if part.FunctionCall != nil {
						fc := part.FunctionCall

						callID := fc.ID
						if callID == "" {
							callID = fmt.Sprintf("gemini_call_%d", toolCallIndex)
						}

						argsJSON, _ := json.Marshal(fc.Args)

						// Emit delta sequence for protocol consistency
						ch <- protocol.Event{
							Type:  protocol.EventTypeToolCallDelta,
							Index: toolCallIndex,
							ToolCallDelta: &protocol.ToolCallDelta{
								Type: protocol.ToolCallDeltaTypeID,
								ID:   callID,
							},
						}
						ch <- protocol.Event{
							Type:  protocol.EventTypeToolCallDelta,
							Index: toolCallIndex,
							ToolCallDelta: &protocol.ToolCallDelta{
								Type: protocol.ToolCallDeltaTypeName,
								Name: fc.Name,
							},
						}
						ch <- protocol.Event{
							Type:  protocol.EventTypeToolCallDelta,
							Index: toolCallIndex,
							ToolCallDelta: &protocol.ToolCallDelta{
								Type:      protocol.ToolCallDeltaTypeArgs,
								Arguments: string(argsJSON),
							},
						}

						// Emit tool call end
						ch <- protocol.Event{
							Type:  protocol.EventTypeToolCallEnd,
							Index: toolCallIndex,
							ToolCall: &protocol.ToolCall{
								Index:     toolCallIndex,
								ID:        callID,
								Name:      fc.Name,
								Arguments: string(argsJSON),
							},
						}
						toolCallIndex++
					}
				}
			}

			// Check finish reason
			if candidate.FinishReason != "" && candidate.FinishReason != genai.FinishReasonUnspecified {
				if contentStarted {
					ch <- protocol.Event{
						Type:  protocol.EventTypeContentEnd,
						Index: contentIndex,
					}
				}

				reason := mapFinishReason(candidate.FinishReason)
				finishEvt := protocol.NewFinishEvent(reason)
				if lastUsageMetadata != nil {
					finishEvt.Usage = geminiUsage(lastUsageMetadata)
				}
				ch <- finishEvt
				return
			}
		}

		// If stream ends without explicit finish reason
		if contentStarted {
			ch <- protocol.Event{
				Type:  protocol.EventTypeContentEnd,
				Index: contentIndex,
			}
		}
		finishEvt := protocol.NewFinishEvent(protocol.FinishReasonStop)
		if blocked {
			finishEvt.FinishReason = protocol.FinishReasonContentFilter
		} else {
			finishEvt.MissingTerminal = true
		}
		if lastUsageMetadata != nil {
			finishEvt.Usage = geminiUsage(lastUsageMetadata)
		}
		ch <- finishEvt
	}()

	return ch, nil
}

func geminiUsage(m *genai.GenerateContentResponseUsageMetadata) *protocol.Usage {
	// PromptTokenCount is the full prompt size including any cached
	// content. Subtract the cached portion so InputTokens carries only
	// the uncached input — see protocol.Usage for the convention.
	cached := int(m.CachedContentTokenCount)
	input := max(int(m.PromptTokenCount)-cached, 0)
	var reasoning *int
	// The SDK uses a scalar and cannot distinguish an omitted count from zero.
	if m.ThoughtsTokenCount > 0 {
		count := int(m.ThoughtsTokenCount)
		reasoning = &count
	}
	return &protocol.Usage{
		ReasoningTokens: reasoning,
		InputTokens:     input,
		// Thinking tokens are generated output even when not surfaced as text.
		OutputTokens:         int(m.CandidatesTokenCount + m.ThoughtsTokenCount),
		TotalTokens:          int(m.TotalTokenCount),
		CacheReadInputTokens: cached,
	}
}

func mapFinishReason(fr genai.FinishReason) protocol.FinishReason {
	switch fr {
	case genai.FinishReasonStop:
		return protocol.FinishReasonStop
	case genai.FinishReasonMaxTokens:
		return protocol.FinishReasonLength
	case genai.FinishReasonSafety, genai.FinishReasonRecitation,
		genai.FinishReasonBlocklist, genai.FinishReasonProhibitedContent,
		genai.FinishReasonSPII, genai.FinishReasonImageSafety,
		genai.FinishReasonImageProhibitedContent:
		return protocol.FinishReasonContentFilter
	default:
		return protocol.FinishReasonUnknown
	}
}
