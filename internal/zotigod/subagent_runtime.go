package zotigod

import (
	"context"
	"errors"
	"fmt"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/executor"
	"github.com/jayyao97/zotigo/core/lsp"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/subagent"
	"github.com/jayyao97/zotigo/core/tools/builtin"
	"github.com/jayyao97/zotigo/core/transport"
	"github.com/jayyao97/zotigo/internal/wiring"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type nativeChild struct {
	agent *agent.Agent
	lsp   *lsp.Manager
	exec  *executor.LocalExecutor
}

func (m *childManager) open(ctx context.Context, cfg Session, prompt session.PromptConfig, mode, workDir string) (childRuntime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Agent == "codex" {
		child, err := codexworker.NewChild(ctx, m.codex, codexworker.Config{
			WorkingDirectory: workDir, Model: cfg.Model, ReasoningEffort: cfg.ReasoningEffort, ApprovalPolicy: string(cfg.ApprovalPolicy),
		}, prompt, mode == "read_only")
		if err != nil {
			return nil, err
		}
		return child, nil
	}
	if cfg.Agent != "zotigo" {
		return nil, errors.New("unsupported subagent runtime")
	}
	app, err := config.NewManager().LoadForDir(cfg.WorkingDirectory)
	if err != nil {
		return nil, err
	}
	name, profile, err := app.ResolveProfile(cfg.ProfileName)
	if err != nil {
		return nil, err
	}
	exec, err := executor.NewLocalExecutor(workDir)
	if err != nil {
		return nil, err
	}
	child, err := wiring.NewAgent(wiring.AgentConfig{
		Config: app, ProfileName: name, Profile: profile, Executor: exec,
		ApprovalPolicy: cfg.ApprovalPolicy, ConfigureClassifier: true,
		ApprovalInstructions: prompt.ApprovalInstructions, ReviewAllTools: prompt.ReviewAllTools,
		PromptBuilder:      wiring.NewSystemPromptBuilder(wiring.PromptConfig{AgentInstructions: prompt.AgentInstructions + "\n" + subagent.ChildInstructions(mode == "read_only")}),
		UserContextBuilder: wiring.NewUserContextBuilder(wiring.PromptConfig{WorkDir: workDir, IncludeProjectInstructions: true}),
	})
	var manager *lsp.Manager
	if err == nil {
		if mode == "read_only" {
			child.RegisterTool(&builtin.ReadFileTool{})
			child.RegisterTool(&builtin.GrepTool{})
			child.RegisterTool(&builtin.GlobTool{})
			web, webErr := wiring.WebTools(app)
			err = webErr
			for _, tool := range web {
				child.RegisterTool(tool)
			}
		} else {
			// Child agents never receive daemon delegation tools.
			manager = lsp.NewManager(workDir)
			err = wiring.RegisterDefaultTools(child, wiring.ToolSetConfig{LSPManager: manager, Config: app, ShellPolicy: builtin.DefaultShellPolicy()})
		}
	}
	if err != nil {
		if manager != nil {
			_ = manager.StopAll()
		}
		_ = exec.Close()
		return nil, err
	}
	return &nativeChild{agent: child, exec: exec, lsp: manager}, nil
}

func (c *nativeChild) Close() {
	if c.lsp != nil {
		_ = c.lsp.StopAll()
	}
	_ = c.exec.Close()
}

func (c *nativeChild) Usage() protocol.Usage { return c.agent.CumulativeUsage() }

func (c *nativeChild) Run(ctx context.Context, message string, origin *protocol.RequestContext, approve workerbase.ChildApprover, emit func(...session.DisplayContentPart)) (string, error) {
	input := protocol.NewUserMessage(message)
	if origin != nil {
		request := origin.Clone()
		request.OmitChannelHistoryGuidance = true
		input.Metadata = &protocol.MessageMetadata{RequestContext: request}
	}
	events, err := c.agent.RunMessage(ctx, input)
	if err != nil {
		return "", err
	}
	var finish protocol.FinishReason
	for {
		finish = ""
		for event := range events {
			if event.Type == protocol.EventTypeUsageUpdated && event.Usage != nil {
				emit()
			}
			if call := event.ToolCall; event.Type == protocol.EventTypeToolCallEnd && call != nil {
				emit(session.DisplayContentPart{Type: string(protocol.ContentTypeToolCall), ToolCall: &session.DisplayToolCall{ID: call.ID, Name: call.Name, Arguments: call.Arguments}})
			}
			if event.Type == protocol.EventTypeToolResultDone && event.ToolResult != nil {
				emit(session.DisplayContentPart{Type: string(protocol.ContentTypeToolResult), ToolResult: sessionlog.DisplayToolResultFromProtocol(event.ToolResult)})
			}
			if event.Type == protocol.EventTypeError {
				err = event.Error
			}
			if event.Type == protocol.EventTypeFinish {
				finish = event.FinishReason
			}
		}
		if err != nil {
			return "", err
		}
		if finish != "need_approval" {
			break
		}
		pending := c.agent.Snapshot().PendingActions
		requests := make([]session.DisplayPendingApproval, 0, len(pending))
		for _, action := range pending {
			requests = append(requests, session.DisplayPendingApproval{ToolCallID: action.ToolCallID, ToolName: action.Name, Arguments: action.Arguments, Reason: action.Decision.Reason, RiskLevel: action.Decision.RiskLevel, RequiresSnapshot: action.Decision.RequiresSnapshot})
		}
		decisions, approvalErr := approve(ctx, requests)
		if approvalErr != nil {
			return "", approvalErr
		}
		results := make([]transport.ApprovalResult, 0, len(decisions))
		for _, d := range decisions {
			results = append(results, transport.ApprovalResult{ToolCallID: d.ToolCallID, Approved: d.Approved, Reason: d.Reason})
		}
		events, err = c.agent.ResolvePendingActions(ctx, subagent.DeniedToolResults(results, pending))
		if err != nil {
			return "", err
		}
	}
	if finish != protocol.FinishReasonStop {
		return "", fmt.Errorf("subagent stopped without a complete report (%s)", finish)
	}
	report := subagent.LatestReport(c.agent.Snapshot().History)
	if report == "" {
		return "", errors.New("subagent returned no report")
	}
	return report, nil
}
