package zotigod

import (
	"context"
	"os"
	"strings"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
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
	provider providers.Provider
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
	result := workspace.TriggerReview{Model: model.Model, Runtime: model.Agent, Error: "provider"}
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
		child, err := codexworker.NewTextThread(ctx, h.subagents.codex, dir, model.Model, model.ReasoningEffort, instructions)
		if err != nil {
			return result
		}
		defer child.Close()
		result.Calls = 1
		text, err := child.Run(ctx, data, nil, nil, func(...session.DisplayContentPart) {})
		if usage := child.Usage().Normalized(); usage.TotalTokens > 0 {
			result.Usage = &usage
		}
		if err == nil {
			result.Summary = reviewText(strings.TrimSpace(text), 4096)
			result.Error = ""
		}
		return result
	}
	result.Calls = 1
	stream, err := model.provider.StreamChat(ctx, []protocol.Message{protocol.NewSystemMessage(instructions), protocol.NewUserMessage(data)}, nil)
	if err == nil {
		consumeReview(ctx, stream, &result)
	}
	return result
}
