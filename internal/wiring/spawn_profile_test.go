package wiring

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/executor"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/tools"
)

type spawnLiveProfileProvider struct {
	mu    sync.Mutex
	model string
	calls int
}

func (p *spawnLiveProfileProvider) Name() string { return "spawn-live-profile" }

func (p *spawnLiveProfileProvider) StreamChat(_ context.Context, _ []protocol.Message, _ []tools.Tool, _ ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	model := p.model
	p.mu.Unlock()
	ch := make(chan protocol.Event, 3)
	go func() {
		defer close(ch)
		if model == "main-model" && call == 1 {
			ch <- protocol.Event{
				Type: protocol.EventTypeToolCallEnd,
				ToolCall: &protocol.ToolCall{
					ID:        "call_spawn_live",
					Name:      "spawn",
					Arguments: `{"description":"review","prompt":"Check","profile":"gemini-neon","agent_type":"explore"}`,
				},
			}
			ch <- protocol.NewFinishEvent(protocol.FinishReasonToolCalls)
			return
		}
		ch <- protocol.NewTextDeltaEvent("ran:" + model)
		ch <- protocol.NewFinishEvent(protocol.FinishReasonStop)
	}()
	return ch, nil
}

func TestRegisterDefaultTools_SpawnResolvesProfilesAddedAfterStartup(t *testing.T) {
	const providerName = "wiring_live_spawn_profile_provider"
	var mu sync.Mutex
	var models []string
	providers.Register(providerName, func(cfg config.ProfileConfig) (providers.Provider, error) {
		mu.Lock()
		models = append(models, cfg.Model)
		mu.Unlock()
		return &spawnLiveProfileProvider{model: cfg.Model}, nil
	})

	dir := t.TempDir()
	initialYAML := fmt.Sprintf("default_profile: main\nprofiles:\n  main:\n    provider: %s\n    model: main-model\n", providerName)
	if err := os.WriteFile(filepath.Join(dir, "zotigo.yaml"), []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	initialCfg, err := config.NewManager().LoadForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, mainProfile, err := initialCfg.ResolveProfile("main")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := executor.NewLocalExecutor(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	ag, err := agent.New(mainProfile, exec)
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterDefaultTools(ag, ToolSetConfig{
		Config:  initialCfg,
		Profile: mainProfile,
		Spawn:   true,
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate adding a new profile to zotigo.yaml while the worker stays alive.
	updatedYAML := initialYAML + fmt.Sprintf("  gemini-neon:\n    provider: %s\n    model: gemini-neon-live\n", providerName)
	if err := os.WriteFile(filepath.Join(dir, "zotigo.yaml"), []byte(updatedYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	ch, err := ag.Run(context.Background(), "run spawn with newly added profile")
	if err != nil {
		t.Fatal(err)
	}
	var toolOutput string
	for evt := range ch {
		if evt.Type == protocol.EventTypeError && evt.Error != nil {
			t.Fatalf("turn error: %v", evt.Error)
		}
		if evt.Type == protocol.EventTypeToolResultDone && evt.ToolResult != nil && evt.ToolResult.ToolCallID == "call_spawn_live" {
			if evt.ToolResult.IsError {
				t.Fatalf("spawn tool failed: %s", evt.ToolResult.Text)
			}
			toolOutput = evt.ToolResult.Text
		}
	}
	if !strings.Contains(toolOutput, "ran:gemini-neon-live") {
		t.Fatalf("expected child output from newly added profile, got %q", toolOutput)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(models) != 2 || models[0] != "main-model" || models[1] != "gemini-neon-live" {
		t.Fatalf("provider models = %v, want [main-model gemini-neon-live]", models)
	}
}
