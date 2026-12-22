package openai

import (
	"encoding/json"
	"errors"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
)

// openAIUsage maps an OpenAI-shaped usage record onto protocol.Usage.
// Prompt counts include cached reads and, where reported, cache writes;
// both are subtracted so InputTokens is the uncached remainder.
//
// The official API reports no cache writes, but compatible services that
// front Anthropic-style caching add cache_write_tokens (some relays also
// spell it cached_creation_tokens) to the token details. The SDK does not
// model the field, so it is read from the raw details JSON.
func openAIUsage(prompt, cached, output, total int64, detailsJSON string) *protocol.Usage {
	written := cacheWriteTokens(detailsJSON)
	return &protocol.Usage{
		InputTokens:              max(int(prompt-cached)-written, 0),
		OutputTokens:             int(output),
		TotalTokens:              int(total),
		CacheCreationInputTokens: written,
		CacheReadInputTokens:     int(cached),
	}
}

func cacheWriteTokens(detailsJSON string) int {
	if detailsJSON == "" {
		return 0
	}
	var details struct {
		CacheWrite    *int `json:"cache_write_tokens"`
		CacheCreation *int `json:"cached_creation_tokens"`
	}
	if json.Unmarshal([]byte(detailsJSON), &details) != nil {
		return 0
	}
	for _, value := range []*int{details.CacheWrite, details.CacheCreation} {
		if value != nil && *value > 0 {
			return *value
		}
	}
	return 0
}

// The SDK intercepts a top-level error before decoding the chunk. Recover
// any accompanying usage so the retry policy can recognize a billed request.
// Always surface the original error, even when the usage cannot be parsed.
func streamErrorEvent(err error, previous *protocol.Usage) protocol.Event {
	event := protocol.NewErrorEvent(providers.WrapIfContextLength(err))
	event.Usage = previous
	var failure *ssestream.StreamError
	if errors.As(err, &failure) {
		event.Usage = errorFrameUsage(failure.Event.Data, previous)
	}
	return event
}

func errorFrameUsage(data []byte, previous *protocol.Usage) *protocol.Usage {
	var frame struct {
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(data, &frame) != nil || len(frame.Usage) == 0 {
		return previous
	}
	var chat openai.CompletionUsage
	var response responses.ResponseUsage
	if json.Unmarshal(frame.Usage, &response) == nil && (response.InputTokens > 0 || response.OutputTokens > 0) {
		return responseUsage(&response)
	}
	if json.Unmarshal(frame.Usage, &chat) == nil && (chat.PromptTokens > 0 || chat.CompletionTokens > 0 || chat.TotalTokens > 0) {
		return chatUsage(&chat)
	}
	return previous
}
