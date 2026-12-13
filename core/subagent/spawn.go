// Package subagent provides the spawn tool: a tool whose execution runs a
// child agent. It sits above core/agent, which is why it is not one of the
// leaf tools in core/tools/builtin.
package subagent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/executor"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/core/transport"
)

const (
	defaultSpawnTimeout = 30 * time.Minute
	maxSpawnTimeout     = 60 * time.Minute

	spawnAgentGeneral = "general-purpose"
	spawnAgentExplore = "explore"
)

// SpawnTool runs a short-lived child agent for focused research or implementation work.
type SpawnTool struct {
	mu                   sync.RWMutex
	cfg                  config.ProfileConfig
	childTools           []tools.Tool
	reportDir            string
	approvalPolicySource func() agent.ApprovalPolicy
	approvalRequester    SpawnApprovalRequester
	profileResolver      func(workDir, name string) (config.ProfileConfig, error)
}

// SpawnOption configures optional SpawnTool behavior.
type SpawnOption func(*SpawnTool)

// SpawnApprovalRequest identifies approval-gated actions from a child agent.
type SpawnApprovalRequest struct {
	AgentName string
	Actions   []*agent.PendingAction
}

// SpawnApprovalRequester routes child approvals to the parent host.
type SpawnApprovalRequester interface {
	RequestSpawnApproval(context.Context, SpawnApprovalRequest) ([]transport.ApprovalResult, error)
}

// ReportDirectory returns the location of complete reports under a workspace root.
func ReportDirectory(root string) string { return filepath.Join(root, "artifacts", "subagent-reports") }

// WithReportDirectory sets the report location when the session runs below
// the root of its owning workspace.
func WithReportDirectory(path string) SpawnOption {
	return func(tool *SpawnTool) { tool.reportDir = path }
}

// WithApprovalPolicySource supplies the parent Agent's current policy. Bypass
// always propagates; other policies propagate when the parent host can route
// child approval requests.
func WithApprovalPolicySource(source func() agent.ApprovalPolicy) SpawnOption {
	return func(tool *SpawnTool) {
		if source != nil {
			tool.approvalPolicySource = source
		}
	}
}

// WithSpawnApprovalRequester lets a parent host approve or deny child actions.
func WithSpawnApprovalRequester(requester SpawnApprovalRequester) SpawnOption {
	return func(tool *SpawnTool) {
		tool.approvalRequester = requester
	}
}

// WithProfileResolver resolves an explicit per-call profile override against
// the parent session's live project/workspace profile configuration.
func WithProfileResolver(resolver func(workDir, name string) (config.ProfileConfig, error)) SpawnOption {
	return func(tool *SpawnTool) {
		tool.profileResolver = resolver
	}
}

// SetProfile changes the profile used by subsequently created subagents.
func (t *SpawnTool) SetProfile(cfg config.ProfileConfig) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cfg = cfg
}

// NewSpawnTool constructs a spawn tool. childTools is the tool pool the child
// may receive; spawn is intentionally not added to child agents.
func NewSpawnTool(
	cfg config.ProfileConfig,
	childTools []tools.Tool,
	opts ...SpawnOption,
) *SpawnTool {
	copied := make([]tools.Tool, 0, len(childTools))
	for _, tool := range childTools {
		if tool == nil || tool.Name() == "spawn" {
			continue
		}
		copied = append(copied, tool)
	}
	tool := &SpawnTool{cfg: cfg, childTools: copied}
	for _, opt := range opts {
		if opt != nil {
			opt(tool)
		}
	}
	return tool
}

func (t *SpawnTool) Name() string { return "spawn" }

func (t *SpawnTool) Description() string {
	return `Run a single task to completion and return its final report. This one-shot subagent cannot receive follow-ups.

Use this for complex searches, multi-file analysis, independent review, or scoped implementation work whose intermediate tool output does not need to stay in your main context.

Subagents start fresh: include the goal, relevant context, file paths, constraints, what you have already learned, and the output format you want. Do not delegate vague synthesis like "based on your findings, fix it"; give a concrete task.

Completed reports are saved under artifacts/subagent-reports in the owning workspace (or the parent working directory for standalone sessions). If a returned report is truncated, read the provided full-report path with read_file byte_offset=0 and the returned next-byte cursor instead of running the task again.

Set workdir when the subagent should operate in a specific directory. If workdir is outside the parent agent's current safe scope, Zotigo will ask the user to approve that scoped access before launching the subagent.

Agent types:
- general-purpose: can use the normal child tool pool, including write/edit/shell when available.
- explore: read-only codebase exploration using read_file, grep, glob, web_search, and web_fetch. It cannot edit files or run shell commands.

All subagent types run serially by default. For independent tasks, issue the spawn calls together in one tool batch and set allow_parallel=true on each. Use false when tasks depend on one another or may edit the same files.`
}

func spawnTimeout(milliseconds int) time.Duration {
	if milliseconds <= 0 {
		return defaultSpawnTimeout
	}
	return time.Duration(min(int64(milliseconds), maxSpawnTimeout.Milliseconds())) * time.Millisecond
}

func (t *SpawnTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "Optional short stable name for the subagent, such as session-code-map",
			},
			"description": map[string]any{
				"type":        "string",
				"description": "A short 3-7 word description of the subtask",
			},
			"prompt": map[string]any{
				"type":        "string",
				"description": "The complete task briefing for the subagent. Include all context it needs; it does not inherit the conversation.",
			},
			"agent_type": map[string]any{
				"type":        "string",
				"enum":        []string{spawnAgentGeneral, spawnAgentExplore},
				"description": "Subagent type to run (default: general-purpose)",
			},
			"profile": map[string]any{
				"type":        "string",
				"description": "Optional Zotigo profile name to run this subagent with, resolved from the parent session's configured profiles. Defaults to the parent session's current profile.",
			},
			"allow_parallel": map[string]any{
				"default":     false,
				"type":        "boolean",
				"description": "Defaults to false: run this call serially. Set true only for independent tasks to allow overlap with adjacent eligible calls in the same tool batch.",
			},
			"workdir": map[string]any{
				"type":        "string",
				"description": "Optional working directory for the subagent. Relative paths resolve against the parent agent's working directory.",
			},
			"timeout_ms": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("Optional timeout in milliseconds. Defaults to %.0f minutes; request up to %.0f minutes for longer tasks (%d ms).", defaultSpawnTimeout.Minutes(), maxSpawnTimeout.Minutes(), maxSpawnTimeout.Milliseconds()),
				"default":     defaultSpawnTimeout.Milliseconds(),
				"minimum":     1,
			},
		},
		"required": []string{"description", "prompt"},
	}
}

func (t *SpawnTool) Classify(call tools.SafetyCall) tools.SafetyDecision {
	var args struct {
		AgentType string `json:"agent_type"`
		WorkDir   string `json:"workdir"`
	}
	_ = json.Unmarshal([]byte(call.Arguments), &args)
	if strings.TrimSpace(args.WorkDir) != "" {
		// The child's working directory is where it may write. Extra safe
		// directories (for example skill roots) are safe to read only, so
		// they must not let a subagent be rooted there without approval.
		if !tools.IsInWorkDir(call, []string{"workdir"}) || tools.IsSensitivePath(call, []string{"workdir"}) {
			return tools.SafetyDecision{
				Level:            tools.LevelLow,
				Reason:           "subagent workdir expands safe scope",
				RequiresApproval: true,
			}
		}
	}
	if args.AgentType == spawnAgentExplore {
		return tools.SafetyDecision{
			Level:  tools.LevelSafe,
			Reason: "read-only subagent delegation",
		}
	}
	return tools.SafetyDecision{
		Level:  tools.LevelLow,
		Reason: "subagent delegation may execute child tool calls",
	}
}

func (t *SpawnTool) Execute(ctx context.Context, exec executor.Executor, argsJSON string) (any, error) {
	var args struct {
		Name          string `json:"name"`
		Description   string `json:"description"`
		Prompt        string `json:"prompt"`
		AgentType     string `json:"agent_type"`
		Profile       string `json:"profile"`
		WorkDir       string `json:"workdir"`
		TimeoutMs     int    `json:"timeout_ms"`
		AllowParallel bool   `json:"allow_parallel"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	args.Name = strings.TrimSpace(args.Name)
	args.Description = strings.TrimSpace(args.Description)
	args.Prompt = strings.TrimSpace(args.Prompt)
	args.Profile = strings.TrimSpace(args.Profile)
	if args.Description == "" {
		return nil, fmt.Errorf("description is required")
	}
	if args.Prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}
	if args.AgentType == "" {
		args.AgentType = spawnAgentGeneral
	}
	if args.AgentType != spawnAgentGeneral && args.AgentType != spawnAgentExplore {
		return nil, fmt.Errorf("unknown agent_type %q", args.AgentType)
	}
	if args.Name == "" {
		args.Name = slugifySpawnName(args.Description)
	}

	ctx, cancel := context.WithTimeout(ctx, spawnTimeout(args.TimeoutMs))
	defer cancel()

	childWorkDir := resolveSpawnWorkDir(exec.WorkDir(), args.WorkDir)
	info, err := exec.Stat(ctx, childWorkDir)
	if err != nil {
		return nil, fmt.Errorf("invalid subagent workdir: %w", err)
	}
	if !info.IsDir {
		return nil, fmt.Errorf("invalid subagent workdir: not a directory: %s", childWorkDir)
	}

	childTools := t.resolveTools(args.AgentType)
	if len(childTools) == 0 {
		return nil, fmt.Errorf("no tools available for subagent type %q", args.AgentType)
	}
	childExec := executor.Executor(exec)
	if filepath.Clean(childWorkDir) != filepath.Clean(exec.WorkDir()) {
		childExec = &spawnWorkDirExecutor{base: exec, workDir: childWorkDir}
	}

	profile, err := t.resolveProfile(exec.WorkDir(), args.Profile)
	if err != nil {
		return nil, err
	}
	policy := agent.ApprovalPolicyAuto
	if t.approvalPolicySource != nil {
		parentPolicy := t.approvalPolicySource()
		if parentPolicy == agent.ApprovalPolicyBypass || t.approvalRequester != nil {
			policy = parentPolicy
		}
	}
	child, err := agent.New(profile, childExec,
		agent.WithSystemPromptBuilder(spawnPromptBuilder(args.AgentType)),
		agent.WithTools(childTools...),
		agent.WithApprovalPolicy(policy),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create subagent: %w", err)
	}

	events, err := child.RunMessage(ctx, protocol.NewUserMessage(args.Prompt))
	if err != nil {
		return nil, fmt.Errorf("failed to run subagent: %w", err)
	}
	var trace []string
	eventSink, hasEventSink := tools.EventSinkFromContext(ctx)
	parentCall, hasParentCall := tools.CallInfoFromContext(ctx)
	forwardChildEvent := func(event protocol.Event) {
		if !hasEventSink || !hasParentCall {
			return
		}
		eventSink(protocol.Event{
			Type: protocol.EventTypeSubagent,
			Subagent: &protocol.SubagentEvent{
				ToolCallID: parentCall.ID, Name: args.Name, AgentType: args.AgentType,
				WorkDir: childWorkDir, Description: args.Description, Event: &event,
			},
		})
	}
	forwardChildStatus := func(status string) {
		if !hasEventSink || !hasParentCall {
			return
		}
		eventSink(protocol.Event{
			Type: protocol.EventTypeSubagent,
			Subagent: &protocol.SubagentEvent{
				ToolCallID: parentCall.ID, Name: args.Name, AgentType: args.AgentType,
				WorkDir: childWorkDir, Description: args.Description, Status: status,
			},
		})
	}
	forwardChildStatus("running")
	for {
		var finish protocol.FinishReason
		for event := range events {
			forwardChildEvent(event)
			if event.Type == protocol.EventTypeFinish {
				finish = event.FinishReason
			}
			if event.Type == protocol.EventTypeToolCallEnd && event.ToolCall != nil {
				line := "[" + args.Name + "] " + formatSpawnTraceToolCall(event.ToolCall)
				trace = append(trace, line)
				if hasEventSink {
					eventSink(protocol.Event{
						Type: protocol.EventTypeToolProgress,
						ToolResult: &protocol.ToolResult{
							ToolCallID: "subagent-progress:" + args.Name,
							ToolName:   "spawn",
							Type:       protocol.ToolResultTypeText,
							Text:       line,
						},
					})
				}
			}
			if event.Type == protocol.EventTypeError && event.Error != nil {
				return nil, fmt.Errorf("subagent error: %w", event.Error)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("subagent timed out or was cancelled: %w", err)
		}
		if finish != "need_approval" {
			break
		}
		if t.approvalRequester == nil {
			return nil, fmt.Errorf("subagent paused for approval; parent host does not support child approvals")
		}

		pending := child.Snapshot().PendingActions
		if len(pending) == 0 {
			return nil, fmt.Errorf("subagent requested approval without pending actions")
		}
		results, err := t.approvalRequester.RequestSpawnApproval(ctx, SpawnApprovalRequest{
			AgentName: args.Name,
			Actions:   pending,
		})
		if err != nil {
			return nil, fmt.Errorf("request subagent approval: %w", err)
		}
		events, err = child.ResolvePendingActions(ctx, DeniedSpawnToolResults(results, pending))
		if err != nil {
			return nil, fmt.Errorf("resolve subagent approval: %w", err)
		}
		forwardChildStatus("running")
	}

	snap := child.Snapshot()
	report := LatestReport(snap.History)
	if strings.TrimSpace(report) == "" {
		report = "(subagent completed without a text report)"
	}
	usage := protocol.SessionUsage(snap.History).Normalized()
	// Use the parent's executor/scope so the parent can recover the full report
	// even when the child ran in another directory. Content addressing avoids
	// collisions between parallel children and does not trust their names as paths.
	reportDir := t.reportDir
	if reportDir == "" {
		reportDir = ReportDirectory(exec.WorkDir())
	}
	reportPath := filepath.Join(reportDir, fmt.Sprintf("%x.md", sha256.Sum256([]byte(report))))
	reportLocation := fmt.Sprintf("Full report: %s\nIf the report below is truncated, use read_file with path=%q and byte_offset=0, then follow next_byte_offset. Do not rerun the subagent just to recover its report.\n\n", reportPath, reportPath)
	if err := exec.WriteFile(ctx, reportPath, []byte(report), 0600); err != nil {
		// The completed report is still valuable when the workspace is read-only.
		// Surface the failure without discarding it or claiming a file exists.
		reportLocation = fmt.Sprintf("Full report file could not be saved: %v\n\n", err)
	}

	return spawnOutput{
		text:  reportLocation + formatSpawnResult(args.Name, args.AgentType, childWorkDir, args.Description, report, trace, countSubagentToolCalls(snap.History), usage),
		usage: usage,
		subagent: spawnResultMetadata{
			Name: args.Name, AgentType: args.AgentType, WorkDir: childWorkDir,
			Description: args.Description, Status: "completed", History: snap.History, Usage: usage,
		},
	}, nil
}

// DeniedSpawnToolResults fails closed for any action without a matching approval.
func DeniedSpawnToolResults(results []transport.ApprovalResult, pending []*agent.PendingAction) map[string]protocol.ToolResult {
	byID := make(map[string]transport.ApprovalResult, len(results))
	for _, result := range results {
		byID[result.ToolCallID] = result
	}
	denied := make(map[string]protocol.ToolResult)
	for _, action := range pending {
		result, decided := byID[action.ToolCallID]
		if decided && result.Approved {
			continue
		}
		reason := result.Reason
		if reason == "" {
			if decided {
				reason = "User denied permission"
			} else {
				reason = "No approval decision received"
			}
		}
		denied[action.ToolCallID] = protocol.ToolResult{
			ToolCallID: action.ToolCallID,
			ToolName:   action.Name,
			Type:       protocol.ToolResultTypeExecutionDenied,
			Reason:     reason,
			IsError:    true,
		}
	}
	return denied
}

type spawnOutput struct {
	text     string
	usage    protocol.Usage
	subagent spawnResultMetadata
}

type spawnResultMetadata struct {
	Name        string             `json:"name"`
	AgentType   string             `json:"agent_type"`
	WorkDir     string             `json:"workdir"`
	Description string             `json:"description"`
	Status      string             `json:"status"`
	History     []protocol.Message `json:"history"`
	Usage       protocol.Usage     `json:"usage"`
}

func (o spawnOutput) ToolOutputText() string {
	return o.text
}

func (o spawnOutput) ToolResultMetadata() map[string]any {
	return map[string]any{"usage": o.usage, "subagent": o.subagent}
}

func (t *SpawnTool) resolveProfile(parentWorkDir, requested string) (config.ProfileConfig, error) {
	if requested == "" {
		t.mu.RLock()
		cfg := t.cfg
		t.mu.RUnlock()
		return cfg, nil
	}
	if t.profileResolver != nil {
		cfg, err := t.profileResolver(parentWorkDir, requested)
		if err != nil {
			return config.ProfileConfig{}, fmt.Errorf("invalid subagent profile %q: %w", requested, err)
		}
		return cfg, nil
	}
	appCfg, err := config.NewManager().LoadForDir(parentWorkDir)
	if err != nil {
		return config.ProfileConfig{}, fmt.Errorf("load profiles for subagent profile %q: %w", requested, err)
	}
	_, cfg, err := appCfg.ResolveProfile(requested)
	if err != nil {
		return config.ProfileConfig{}, fmt.Errorf("invalid subagent profile %q: %w", requested, err)
	}
	return cfg, nil
}

func resolveSpawnWorkDir(parentWorkDir, requested string) string {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return filepath.Clean(parentWorkDir)
	}
	if filepath.IsAbs(requested) {
		return filepath.Clean(requested)
	}
	return filepath.Clean(filepath.Join(parentWorkDir, requested))
}

type spawnWorkDirExecutor struct {
	base    executor.Executor
	workDir string
}

func (e *spawnWorkDirExecutor) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return e.base.ReadFile(ctx, e.resolve(path))
}

func (e *spawnWorkDirExecutor) WriteFile(ctx context.Context, path string, content []byte, perm fs.FileMode) error {
	return e.base.WriteFile(ctx, e.resolve(path), content, perm)
}

func (e *spawnWorkDirExecutor) Stat(ctx context.Context, path string) (*executor.FileInfo, error) {
	return e.base.Stat(ctx, e.resolve(path))
}

func (e *spawnWorkDirExecutor) Exec(ctx context.Context, cmd string, opts executor.ExecOptions) (*executor.ExecResult, error) {
	if opts.WorkDir == "" {
		opts.WorkDir = e.workDir
	} else {
		opts.WorkDir = e.resolve(opts.WorkDir)
	}
	return e.base.Exec(ctx, cmd, opts)
}

func (e *spawnWorkDirExecutor) WorkDir() string {
	return e.workDir
}

func (e *spawnWorkDirExecutor) Platform() string {
	return e.base.Platform()
}

func (e *spawnWorkDirExecutor) Init(context.Context) error {
	return nil
}

func (e *spawnWorkDirExecutor) Close() error {
	return nil
}

func (e *spawnWorkDirExecutor) resolve(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(e.workDir, path))
}

func (t *SpawnTool) resolveTools(agentType string) []tools.Tool {
	allowed := map[string]bool{}
	if agentType == spawnAgentExplore {
		for _, name := range []string{"read_file", "grep", "glob", "web_search", "web_fetch"} {
			allowed[name] = true
		}
	}

	resolved := make([]tools.Tool, 0, len(t.childTools))
	for _, tool := range t.childTools {
		if tool == nil || tool.Name() == "spawn" {
			continue
		}
		if len(allowed) > 0 && !allowed[tool.Name()] {
			continue
		}
		resolved = append(resolved, tool)
	}
	return resolved
}

// ChildInstructions is shared by one-shot and daemon-managed children.
func ChildInstructions(readOnly bool) string {
	base := `You are a Zotigo subagent. Complete the assigned task fully and return only a concise report for the parent agent to use.

You start with no parent conversation history. Trust only the task briefing and what you inspect with tools.
Do not ask the user questions. Do not spawn other agents. Stay inside the requested scope.
Report concrete findings, relevant file paths, and any errors or uncertainty.`

	if readOnly {
		base += `

You are in read-only exploration mode. Do not create, edit, delete, move, copy, install, commit, or run shell commands. Use read_file, grep, glob, web_search, and web_fetch when available.`
	}

	return base
}

func spawnPromptBuilder(agentType string) *prompt.SystemPromptBuilder {
	base := ChildInstructions(agentType == spawnAgentExplore)
	return prompt.NewSystemPromptBuilder(
		prompt.WithStaticPrompt(base),
		prompt.WithDynamicSection("environment", func(ctx prompt.PromptContext) string {
			return fmt.Sprintf("Working directory: %s\nPlatform: %s", ctx.WorkDir, ctx.Platform)
		}),
	)
}

// LatestReport never reuses a previous round’s report for an empty reply.
func LatestReport(history []protocol.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == protocol.RoleUser {
			break
		}
		if history[i].Role != protocol.RoleAssistant {
			continue
		}
		var parts []string
		for _, part := range history[i].Content {
			if part.Type == protocol.ContentTypeText && strings.TrimSpace(part.Text) != "" {
				parts = append(parts, part.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func formatSpawnResult(name, agentType, workDir, description, report string, trace []string, toolCalls int, usage protocol.Usage) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Subagent completed\nName: %s\nAgent type: %s\nWorkdir: %s\nDescription: %s\nTool calls: %d\nTokens: %d",
		name,
		agentType,
		workDir,
		description,
		toolCalls,
		usage.TotalTokens)
	sb.WriteString("\n\nReport:\n")
	sb.WriteString(strings.TrimSpace(report))
	if len(trace) > 0 {
		sb.WriteString("\n\nTrace:\n")
		sb.WriteString(strings.Join(trace, "\n"))
	}
	return sb.String()
}

func countSubagentToolCalls(history []protocol.Message) int {
	var count int
	for _, msg := range history {
		if msg.Role != protocol.RoleAssistant {
			continue
		}
		for _, part := range msg.Content {
			if part.Type == protocol.ContentTypeToolCall && part.ToolCall != nil {
				count++
			}
		}
	}
	return count
}

func slugifySpawnName(description string) string {
	description = strings.ToLower(strings.TrimSpace(description))
	var out strings.Builder
	lastDash := false
	for _, r := range description {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			out.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && out.Len() > 0 {
			out.WriteByte('-')
			lastDash = true
		}
	}
	name := strings.Trim(out.String(), "-")
	if name == "" {
		return "subagent"
	}
	if len(name) > 40 {
		name = strings.TrimRight(name[:40], "-")
	}
	return name
}

func formatSpawnTraceToolCall(tc *protocol.ToolCall) string {
	name := tc.Name
	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || len(args) == 0 {
		return name + "()"
	}
	switch tc.Name {
	case "read_file", "write_file", "edit", "grep", "glob":
		if v, ok := args["path"]; ok {
			return fmt.Sprintf("%s(path=%s)", name, truncateSpawnTraceArg(fmt.Sprintf("%v", v)))
		}
	case "web_search":
		if v, ok := args["query"]; ok {
			return fmt.Sprintf("%s(query=%s)", name, truncateSpawnTraceArg(fmt.Sprintf("%v", v)))
		}
	case "shell":
		if v, ok := args["command"]; ok {
			return fmt.Sprintf("%s(command=%s)", name, truncateSpawnTraceArg(fmt.Sprintf("%v", v)))
		}
	}
	for k, v := range args {
		s := fmt.Sprintf("%v", v)
		if len(s) > 120 {
			continue
		}
		return fmt.Sprintf("%s(%s=%s)", name, k, truncateSpawnTraceArg(s))
	}
	return name + "(...)"
}

func truncateSpawnTraceArg(s string) string {
	if len(s) > 80 {
		return s[:77] + "..."
	}
	return s
}
