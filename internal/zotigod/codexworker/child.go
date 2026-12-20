package codexworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/subagent"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// Child keeps one ephemeral app-server thread and a dedicated notification
// connection. It never binds a resumable Codex thread to the session catalog.
type Child struct {
	client         *codexapp.Client
	lease          *codexapp.Lease
	thread, effort string
	readOnly       bool
	textOnly       bool
	reader         workerbase.ReviewReader
	usage          protocol.Usage
}

func NewChild(ctx context.Context, host codexapp.HostProvider, cfg Config, prompt session.PromptConfig, readOnly bool) (*Child, error) {
	return newEphemeralThread(ctx, host, cfg.ReasoningEffort, readOnly, childThreadParams(cfg, prompt, readOnly))
}

// ProbeRuntimeThread checks that the app-server accepts the session role and tool
// schema before retiring a native worker. Never submit a turn or keep a rollout.
func ProbeRuntimeThread(ctx context.Context, host codexapp.HostProvider, cfg Config) error {
	params := codexThreadParams(cfg, true)
	params["ephemeral"] = true
	params["allowProviderModelFallback"] = false
	params["config"] = map[string]any{"model_reasoning_effort": cfg.ReasoningEffort}
	probe, err := newEphemeralThread(ctx, host, cfg.ReasoningEffort, true, params)
	if err != nil {
		return err
	}
	probe.Close()
	return nil
}

// NewTextThread is for bounded, isolated Main Agent inference. It has no
// parent session, workspace tools, approval callback or persistent rollout.
func NewTextThread(ctx context.Context, host codexapp.HostProvider, dir, model, effort, instructions string, reader workerbase.ReviewReader) (*Child, error) {
	params := textThreadParams(dir, model, instructions)
	if reader != nil {
		spec := workerbase.ReviewReadSpec()
		params["baseInstructions"] = instructions + "\nUse only the supplied evidence and its read_session references."
		params["dynamicTools"] = []any{map[string]any{
			"type": "namespace", "name": spec.Namespace, "description": "Read this review's evidence only.",
			"tools": []any{map[string]any{"type": "function", "name": spec.Name, "description": spec.Description, "inputSchema": spec.Schema}},
		}}
	}
	child, err := newEphemeralThread(ctx, host, effort, true, params)
	if err != nil {
		return nil, err
	}
	child.textOnly = true
	child.reader = reader
	return child, nil
}

func textThreadParams(dir, model, instructions string) map[string]any {
	return map[string]any{
		"model": model, "cwd": dir, "ephemeral": true, "sandbox": "read-only", "approvalPolicy": "never",
		"baseInstructions": instructions + "\nUse only the supplied data. No tools or actions.",
		"dynamicTools":     []any{}, "allowProviderModelFallback": false,
		"environments": []any{}, "selectedCapabilityRoots": []any{},
		"config": map[string]any{"agents": map[string]any{"max_depth": 0, "max_threads": 1},
			"features":    map[string]any{"shell_tool": false, "multi_agent": false, "multi_agent_v2": false, "apps": false, "js_repl": false, "code_mode": false},
			"mcp_servers": map[string]any{}, "web_search": "disabled"},
	}
}

func newEphemeralThread(ctx context.Context, host codexapp.HostProvider, effort string, readOnly bool, params map[string]any) (*Child, error) {
	if host == nil {
		return nil, errors.New("the Codex runtime is unavailable")
	}
	lease, err := host.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	client, err := codexapp.Dial(ctx, lease.SocketPath)
	if err != nil {
		_ = lease.Release()
		return nil, err
	}
	child := &Child{client: client, lease: lease, effort: effort, readOnly: readOnly}
	if err = child.start(ctx, params); err != nil {
		child.Close()
		return nil, err
	}
	return child, nil
}

func (c *Child) Close() {
	_ = c.client.Close()
	_ = c.lease.Release()
}

func childThreadParams(cfg Config, prompt session.PromptConfig, readOnly bool) map[string]any {
	cfg.DeveloperInstructions = codexDeveloperInstructions(prompt) + "\n" + subagent.ChildInstructions(false)
	params := codexThreadParams(cfg, false)
	params["ephemeral"] = true
	params["approvalsReviewer"] = "user"
	params["sandbox"] = "workspace-write"
	if readOnly {
		params["sandbox"] = "read-only"
		params["developerInstructions"] = cfg.DeveloperInstructions + "\nInspect only. Do not edit files or request elevated permissions."
	}
	// Child threads get neither dynamic Zotigo tools nor a persistent rollout.
	// Ask the app-server to restrict its native agent and connector features too.
	params["config"] = map[string]any{
		"agents":      map[string]any{"max_depth": 0, "max_threads": 1},
		"features":    map[string]any{"multi_agent": false, "apps": false, "multi_agent_v2": false},
		"mcp_servers": map[string]any{},
	}

	// Keep the parent's approval threshold. Read-only children deny
	// approval requests in handleChildRequest, including any escalation.
	if !readOnly {
		applyCodexAutoReview(params, prompt.ReviewAllTools, codexAutoReviewPolicy(prompt))
	}
	return params
}

func (c *Child) start(ctx context.Context, params map[string]any) error {
	if err := initializeWorkerClient(ctx, c.client); err != nil {
		return err
	}

	var response struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := c.client.Call(ctx, "thread/start", params, &response); err != nil {
		return err
	}
	c.thread = response.Thread.ID
	if c.thread == "" {
		return errors.New("missing Codex child thread ID")
	}
	return nil
}

func (c *Child) Usage() protocol.Usage { return c.usage }

func (c *Child) Run(ctx context.Context, message string, origin *protocol.RequestContext, approve workerbase.ChildApprover, emit func(...session.DisplayContentPart)) (string, error) {
	params := map[string]any{"threadId": c.thread, "input": []any{map[string]any{"type": "text", "text": message}}}
	if origin != nil {
		data, err := codexAdditionalContext(origin)
		if err != nil {
			return "", err
		}
		// Only the parent should fetch additional Channel history.
		params["additionalContext"] = map[string]any{"zotigo.request_context": data["zotigo.request_context"]}
	}
	if c.effort != "" {
		params["effort"] = c.effort
	}
	var response struct {
		Turn Turn `json:"turn"`
	}
	if err := c.client.Call(ctx, "turn/start", params, &response); err != nil {
		return "", err
	}
	id := response.Turn.ID
	if id == "" {
		return "", errors.New("missing Codex child turn ID")
	}
	var report string
	activities := make(activityTracker)
	defer func() {
		for _, part := range activities.pending() {
			emit(part)
		}
	}()
	interrupt := func() {
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.client.Call(stop, "turn/interrupt", map[string]any{"threadId": c.thread, "turnId": id}, nil)
	}
	for {
		select {
		case <-ctx.Done():
			interrupt()
			return "", ctx.Err()
		case msg, ok := <-c.client.Notifications():
			if !ok {
				return "", fmt.Errorf("lost connection to Codex subagent: %w", io.ErrUnexpectedEOF)
			}
			if len(msg.ID) > 0 {
				if err := c.handleChildRequest(ctx, id, msg, approve); err != nil {
					if ctx.Err() != nil {
						continue
					}
					return "", err
				}
				continue
			}
			if msg.Method != "thread/tokenUsage/updated" && msg.Method != "item/started" && msg.Method != "item/completed" && msg.Method != "turn/completed" {
				continue
			}
			var event struct {
				Thread     string                          `json:"threadId"`
				ID         string                          `json:"turnId"`
				TokenUsage struct{ Total codexTokenUsage } `json:"tokenUsage"`
				Item       ThreadItem                      `json:"item"`
				Turn       Turn                            `json:"turn"`
			}
			if err := json.Unmarshal(msg.Params, &event); err != nil {
				return "", err
			}
			if event.Thread != c.thread {
				continue
			}
			if event.ID == id {
				if c.textOnly && (msg.Method == "item/started" || msg.Method == "item/completed") && !c.allowedTextItem(event.Item) {
					interrupt()
					return "", errors.New("unexpected activity during text inference")
				}
				if (msg.Method == "item/started" || msg.Method == "item/completed") && displayActivity(event.Item.Type) {
					for _, part := range activities.observe(event.Item, msg.Method == "item/completed") {
						emit(part)
					}
					continue
				}
				switch msg.Method {
				case "thread/tokenUsage/updated":
					c.usage = event.TokenUsage.Total.protocolUsage()
					emit()
				case "item/started":
					if name, args, ok, err := codexToolCall(event.Item); ok && err == nil {
						emit(session.DisplayContentPart{Type: string(protocol.ContentTypeToolCall), ToolCall: &session.DisplayToolCall{ID: event.Item.ID, Name: name, Arguments: args}})
					}
				case "item/completed":
					if event.Item.Type == "agentMessage" {
						report = event.Item.Text
					}
					if result, ok, err := codexToolResult(event.Item, ""); ok && err == nil {
						emit(session.DisplayContentPart{Type: string(protocol.ContentTypeToolResult), ToolResult: result})
					}
				}
			}
			if msg.Method != "turn/completed" || event.Turn.ID != id {
				continue
			}
			for _, part := range activities.snapshot(event.Turn) {
				emit(part)
			}
			if event.Turn.Status != "completed" {
				return "", fmt.Errorf("subagent turn ended with Codex status %s", event.Turn.Status)
			}
			for _, item := range event.Turn.Items {
				if c.textOnly && !c.allowedTextItem(item) {
					return "", errors.New("unexpected activity during text inference")
				}
				if item.Type == "agentMessage" {
					report = item.Text
				}
			}
			if strings.TrimSpace(report) == "" {
				return "", errors.New("empty report from Codex child")
			}
			return report, nil
		}
	}
}

func textInferenceItem(kind string) bool {
	switch kind {
	case "userMessage", "agentMessage", "reasoning", "contextCompaction":
		return true
	default:
		return false
	}
}

func (c *Child) allowedTextItem(item ThreadItem) bool {
	return textInferenceItem(item.Type) || c.reader != nil && item.Type == "dynamicToolCall" &&
		item.Namespace != nil && *item.Namespace == "zotigo" && item.Tool == "read_session"
}

func (c *Child) handleChildRequest(ctx context.Context, turn string, msg codexapp.Message, approve workerbase.ChildApprover) error {
	switch msg.Method {
	case "item/tool/call":
		var req struct {
			ThreadID, TurnID, CallID, Namespace, Tool string
			Arguments                                 json.RawMessage
		}
		if c.reader == nil || json.Unmarshal(msg.Params, &req) != nil || req.ThreadID != c.thread || req.TurnID != turn ||
			req.CallID == "" || req.Namespace != "zotigo" || req.Tool != "read_session" {
			return c.client.RespondError(msg.ID, -32602, "Tool unavailable for this turn")
		}
		text, err := c.reader(ctx, req.Arguments)
		if err != nil {
			text = err.Error()
		}
		return c.client.RespondResult(msg.ID, map[string]any{
			"success":      err == nil,
			"contentItems": []map[string]any{{"type": "inputText", "text": text}},
		})
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
	default:
		return c.client.RespondError(msg.ID, -32601, "Subagent cannot request user input")
	}
	var ids struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	if err := json.Unmarshal(msg.Params, &ids); err != nil || ids.ThreadID != c.thread || ids.TurnID != turn {
		return c.client.RespondError(msg.ID, -32602, "Approval outside active subagent turn")
	}
	pending, err := decodeCodexApproval(msg, "", c.thread)
	if err != nil {
		return c.client.RespondError(msg.ID, -32602, err.Error())
	}
	// A read-only reviewer must never escalate its sandbox through approval.
	approved := false
	if !c.readOnly && (pending.kind == codexApprovalPermissions || pending.approve != "") {
		decisions, err := approve(ctx, pending.request.Pending)
		if err != nil {
			return err
		}
		approved = len(decisions) == 1 && decisions[0].Approved
	}
	answer, err := pending.answer(approved)
	if err != nil {
		return c.client.RespondError(msg.ID, -32602, err.Error())
	}
	return c.client.RespondResult(msg.ID, answer)
}
