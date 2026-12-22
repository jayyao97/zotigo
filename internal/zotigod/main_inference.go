package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func backgroundChoice(profile string, codex *codexSettingsRequest, fallback runtimeSelection) runtimeSelection {
	if codex != nil {
		return codexMainRuntime(codex)
	}
	if profile != "" {
		return runtimeSelection{Agent: "zotigo", Profile: profile}
	}
	return fallback
}

type mainInference struct {
	runtimeSelection
	provider    providers.Provider
	reader      workerbase.ReviewReader
	review      []workspace.Trigger
	outputLimit int
}

func prepareMainInference(choice runtimeSelection, dir string) (mainInference, error) {
	model := mainInference{runtimeSelection: choice}
	if choice.Agent == "codex" {
		return model, nil
	}
	cfg, err := config.NewManager().LoadForDir(dir)
	if err != nil {
		return model, err
	}
	name, profile, err := cfg.ResolveProfile(choice.Profile)
	if err != nil {
		return model, err
	}
	model.Profile, model.Model = name, profile.Model
	model.provider, err = providers.NewProvider(profile)
	return model, err
}

func (h *handler) runMainInference(ctx context.Context, model mainInference, instructions, data string) workspace.TriggerReview {
	if model.outputLimit == 0 {
		model.outputLimit = 4096
	}
	result := workspace.TriggerReview{Model: model.Model, ProfileName: model.Profile, Runtime: model.Agent, Error: "provider"}
	denied := func() workspace.TriggerReview {
		result.Error = "policy"
		if ctx.Err() != nil {
			result.Error = "timeout"
		}
		return result
	}
	if ctx.Err() != nil {
		result.Error = "timeout"
		return result
	}
	if model.Agent == "codex" {
		dir, err := os.MkdirTemp("", "zotigo-text-*")
		if err != nil {
			result.Error = "storage"
			return result
		}
		defer func() { _ = os.RemoveAll(dir) }()
		child, err := codexworker.NewTextThread(ctx, h.subagents.codex, dir, model.Model, model.ReasoningEffort, instructions, model.reader)
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				result.Error = "stream_interrupted"
			}
			return result
		}
		defer child.Close()
		if !h.reviewStillAllowed(ctx, model.review) {
			return denied()
		}
		result.Calls = 1
		text, err := child.Run(ctx, data, nil, nil, func(...session.DisplayContentPart) {})
		if usage := child.Usage().Normalized(); usage.TotalTokens > 0 {
			result.Usage = &usage
		}
		if err == nil {
			result.Summary = reviewText(strings.TrimSpace(text), model.outputLimit)
			result.Error = ""
		} else if errors.Is(err, io.ErrUnexpectedEOF) {
			result.Error = "stream_interrupted"
		}
		return result
	}
	messages := []protocol.Message{protocol.NewSystemMessage(instructions), protocol.NewUserMessage(data)}
	var available []tools.Tool
	if model.reader != nil {
		available = []tools.Tool{&workerbase.SessionRuntimeTool{Spec: workerbase.ReviewReadSpec()}}
	}
	var total protocol.Usage
	if len(model.review) > 0 {
		ctx = providers.WithRequestGuard(ctx, func(attempt context.Context) bool {
			return h.reviewStillAllowed(attempt, model.review)
		})
	}
	for {
		if !h.reviewStillAllowed(ctx, model.review) {
			return denied()
		}
		result.Calls++
		attempt, cancel := context.WithCancel(ctx)
		stream, err := model.provider.StreamChat(attempt, messages, available)
		if err != nil {
			cancel()
			result.Error = "provider"
			return result
		}
		result.Usage = nil
		request := consumeReviewLimit(ctx, stream, &result, model.outputLimit)
		// Parsing can finish early on cancellation, malformed output or a
		// terminal event. Release any producer still publishing to this stream.
		cancel()
		for range stream {
		}
		if result.Usage != nil {
			total = total.Add(*result.Usage)
		}
		if total.TotalTokens > 0 {
			result.Usage = &total
		}
		if len(request.Content) == 0 || len(available) == 0 {
			return result
		}
		var replies []protocol.ToolResult
		for _, part := range request.Content {
			call := part.ToolCall
			if call == nil {
				continue
			}
			if call.Name != available[0].Name() || call.ID == "" {
				result.Error = "tool"
				return result
			}
			text, err := model.reader(ctx, json.RawMessage(call.Arguments))
			if err != nil {
				text = err.Error()
			}
			replies = append(replies, protocol.ToolResult{ToolCallID: call.ID, ToolName: call.Name, Type: protocol.ToolResultTypeText, Text: text, IsError: err != nil})
		}
		messages = append(messages, request, protocol.NewToolMessage(replies))
	}
}
