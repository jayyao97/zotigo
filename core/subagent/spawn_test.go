package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/compaction"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/executor"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/core/tools/builtin"
	"github.com/jayyao97/zotigo/core/transport"
)

func TestSpawnTimeout(t *testing.T) {
	for _, tc := range []struct {
		ms   int
		want time.Duration
	}{
		{0, 30 * time.Minute},
		{2700000, 45 * time.Minute},
		{3600000, time.Hour},
		{7200000, time.Hour},
	} {
		if got := spawnTimeout(tc.ms); got != tc.want {
			t.Errorf("spawnTimeout(%d) = %v, want %v", tc.ms, got, tc.want)
		}
	}
}

type spawnApprovalRequesterFunc func(context.Context, SpawnApprovalRequest) ([]transport.ApprovalResult, error)

func (f spawnApprovalRequesterFunc) RequestSpawnApproval(ctx context.Context, request SpawnApprovalRequest) ([]transport.ApprovalResult, error) {
	return f(ctx, request)
}

type spawnRecordingProvider struct {
	mu       sync.Mutex
	name     string
	response string
	messages []protocol.Message
	tools    []string
}

func (p *spawnRecordingProvider) StreamChat(_ context.Context, messages []protocol.Message, toolList []tools.Tool, _ ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	p.mu.Lock()
	p.messages = append([]protocol.Message(nil), messages...)
	p.tools = p.tools[:0]
	for _, tool := range toolList {
		p.tools = append(p.tools, tool.Name())
	}
	p.mu.Unlock()

	ch := make(chan protocol.Event, 2)
	go func() {
		defer close(ch)
		ch <- protocol.NewTextDeltaEvent(p.response)
		ch <- protocol.Event{
			Type:         protocol.EventTypeFinish,
			FinishReason: protocol.FinishReasonStop,
			Usage:        &protocol.Usage{InputTokens: 3, OutputTokens: 4},
		}
	}()
	return ch, nil
}

func (p *spawnRecordingProvider) Name() string { return p.name }

func (p *spawnRecordingProvider) snapshot() ([]protocol.Message, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.Message(nil), p.messages...), append([]string(nil), p.tools...)
}

type spawnTraceProvider struct {
	mu       sync.Mutex
	name     string
	toolName string
	calls    int
}

func (p *spawnTraceProvider) StreamChat(_ context.Context, _ []protocol.Message, _ []tools.Tool, _ ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	ch := make(chan protocol.Event, 3)
	go func() {
		defer close(ch)
		if call == 1 {
			toolName := p.toolName
			if toolName == "" {
				toolName = "read_file"
			}
			ch <- protocol.Event{
				Type:  protocol.EventTypeToolCallEnd,
				Index: 0,
				ToolCall: &protocol.ToolCall{
					ID:        "call_1",
					Name:      toolName,
					Arguments: `{"path":"foo.go"}`,
				},
			}
			ch <- protocol.NewFinishEvent(protocol.FinishReasonToolCalls)
			return
		}
		ch <- protocol.NewTextDeltaEvent("trace report")
		ch <- protocol.NewFinishEvent(protocol.FinishReasonStop)
	}()
	return ch, nil
}

func (p *spawnTraceProvider) Name() string { return p.name }

type namedTool struct {
	name string
}

type approvalSpawnTool struct {
	calls int
}

func (t *approvalSpawnTool) Name() string        { return "approval_tool" }
func (t *approvalSpawnTool) Description() string { return "approval tool" }
func (t *approvalSpawnTool) Schema() any         { return map[string]any{"type": "object"} }
func (t *approvalSpawnTool) Classify(tools.SafetyCall) tools.SafetyDecision {
	return tools.SafetyDecision{Level: tools.LevelLow, RequiresApproval: true}
}
func (t *approvalSpawnTool) Execute(context.Context, executor.Executor, string) (any, error) {
	t.calls++
	return "executed", nil
}

type lowRiskSpawnTool struct {
	calls int
}

func (t *lowRiskSpawnTool) Name() string        { return "low_risk_tool" }
func (t *lowRiskSpawnTool) Description() string { return "low risk tool" }
func (t *lowRiskSpawnTool) Schema() any         { return map[string]any{"type": "object"} }
func (t *lowRiskSpawnTool) Classify(tools.SafetyCall) tools.SafetyDecision {
	return tools.SafetyDecision{Level: tools.LevelLow}
}
func (t *lowRiskSpawnTool) Execute(context.Context, executor.Executor, string) (any, error) {
	t.calls++
	return "executed", nil
}

func (t namedTool) Name() string        { return t.name }
func (t namedTool) Description() string { return t.name }
func (t namedTool) Schema() any         { return map[string]any{"type": "object"} }
func (t namedTool) Execute(context.Context, executor.Executor, string) (any, error) {
	return nil, nil
}
func (t namedTool) Classify(tools.SafetyCall) tools.SafetyDecision {
	return tools.SafetyDecision{Level: tools.LevelSafe}
}

func TestSpawnToolRunsChildAgent(t *testing.T) {
	recorder := registerSpawnTestProvider(t, "child report")
	exec := newSpawnTestExecutor(t)
	spawn := NewSpawnTool(config.ProfileConfig{Provider: recorder.name, Model: "mock"}, []tools.Tool{
		namedTool{name: "read_file"},
		namedTool{name: "write_file"},
	})

	var childEvents []*protocol.SubagentEvent
	ctx := tools.WithCallInfo(context.Background(), tools.CallInfo{ID: "parent-call", Name: "spawn"})
	ctx = tools.WithEventSink(ctx, func(event protocol.Event) {
		if event.Subagent != nil {
			childEvents = append(childEvents, event.Subagent)
		}
	})
	result, err := spawn.Execute(ctx, exec, `{"name":"inspect-code","description":"inspect code","prompt":"Inspect foo.go and report findings"}`)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	if len(childEvents) == 0 || childEvents[0].Status != "running" || childEvents[0].ToolCallID != "parent-call" {
		t.Fatalf("expected start before child output: %+v", childEvents)
	}

	output := spawnTestOutputText(t, result)
	if !strings.Contains(output, "Subagent completed") || !strings.Contains(output, "child report") {
		t.Fatalf("unexpected spawn output:\n%s", output)
	}
	if !strings.Contains(output, "Name: inspect-code") || !strings.Contains(output, "Workdir: "+exec.WorkDir()) {
		t.Fatalf("spawn output should include name and workdir:\n%s", output)
	}
	metadata := result.(interface{ ToolResultMetadata() map[string]any }).ToolResultMetadata()
	if _, ok := metadata["usage"].(protocol.Usage); !ok {
		t.Fatalf("spawn output should expose usage metadata, got %#v", metadata)
	}
	subagent, ok := metadata["subagent"].(spawnResultMetadata)
	if !ok || subagent.Name != "inspect-code" || subagent.Status != "completed" || len(subagent.History) == 0 {
		t.Fatalf("spawn output should expose structured child history, got %#v", metadata["subagent"])
	}

	messages, toolNames := recorder.snapshot()
	if !containsTool(toolNames, "write_file") {
		t.Fatalf("general-purpose child should receive write_file, got %v", toolNames)
	}
	if len(messages) == 0 || !strings.Contains(messageText(messages[len(messages)-1]), "Inspect foo.go") {
		t.Fatalf("child prompt was not passed through, messages=%v", messages)
	}
}

func TestSpawnReportSurvivesProjectionAndCanBeReadInSections(t *testing.T) {
	for _, lines := range []int{250, 2000, 0} {
		t.Run(fmt.Sprint(lines), func(t *testing.T) {
			report := strings.Repeat("中文审查报告：这一行包含已验证的结论和证据。\n", lines) + "测试结果：全部通过。\n"
			if lines == 0 {
				report = strings.Repeat("中文长行🧪", 10000) + "最终测试结果"
			}
			recorder := registerSpawnTestProvider(t, report)
			exec := newSpawnTestExecutor(t)
			spawn := NewSpawnTool(config.ProfileConfig{Provider: recorder.name, Model: "mock"}, []tools.Tool{&builtin.ReadFileTool{}})
			if err := os.Mkdir(filepath.Join(exec.WorkDir(), "child"), 0o755); err != nil {
				t.Fatal(err)
			}
			result, err := spawn.Execute(context.Background(), exec, `{"workdir":"child","name":"../../untrusted","description":"review","prompt":"Review"}`)
			if err != nil {
				t.Fatal(err)
			}
			output := spawnTestOutputText(t, result)
			path := strings.TrimPrefix(strings.SplitN(output, "\n", 2)[0], "Full report: ")
			if !strings.HasPrefix(path, filepath.Join(exec.WorkDir(), "artifacts", "subagent-reports")+string(filepath.Separator)) {
				t.Fatalf("invalid report path %q", path)
			}
			data, err := exec.ReadFile(context.Background(), path)
			if err != nil || string(data) != report {
				t.Fatalf("report not preserved: %v", err)
			}
			compressor := compaction.NewCompressor(compaction.DefaultCompressorConfig())
			history := []protocol.Message{{Role: protocol.RoleTool, Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{ToolName: "spawn", Type: protocol.ToolResultTypeText, Text: output}}}}}
			projected := compressor.ProjectPrompt(history, 2000)[0].Content[0].ToolResult.Text
			if !strings.Contains(projected, path) {
				t.Fatal("recovery path lost")
			}
			switch lines {
			case 250:
				if !strings.Contains(projected, "测试结果：全部通过。") || strings.Contains(projected, "[... truncated ...]") {
					t.Fatal("normal report truncated")
				}
			case 0:
				var recovered strings.Builder
				for offset := 0; offset < len(report); {
					args, _ := json.Marshal(map[string]any{"path": path, "byte_offset": offset})
					part, err := (&builtin.ReadFileTool{}).Execute(context.Background(), exec, string(args))
					if err != nil {
						t.Fatal(err)
					}
					history[0].Content[0].ToolResult = &protocol.ToolResult{ToolName: "read_file", Type: protocol.ToolResultTypeText, Text: part.(string)}
					read := compressor.ProjectPrompt(history, 2000)[0].Content[0].ToolResult.Text
					header, body, ok := strings.Cut(read, "\n")
					if !ok || !utf8.ValidString(body) || len(body) == 0 || len(body) > 4096 || strings.Contains(read, "[... truncated ...]") {
						t.Fatal("invalid byte page")
					}
					recovered.WriteString(body)
					offset += len(body)
					if offset < len(report) && !strings.Contains(header, fmt.Sprintf("next_byte_offset=%d", offset)) {
						t.Fatal("missing next cursor")
					}
				}
				if recovered.String() != report {
					t.Fatal("single-line report not fully recovered")
				}
			default:
				if !strings.Contains(projected, "[... truncated ...]") {
					t.Fatal("oversized report not bounded")
				}
				var recovered strings.Builder
				for offset := 1; offset <= lines+1; offset += 20 {
					args, _ := json.Marshal(map[string]any{"path": path, "offset": offset, "limit": 20})
					part, err := (&builtin.ReadFileTool{}).Execute(context.Background(), exec, string(args))
					if err != nil {
						t.Fatal(err)
					}
					history[0].Content[0].ToolResult = &protocol.ToolResult{ToolName: "read_file", Type: protocol.ToolResultTypeText, Text: part.(string)}
					read := compressor.ProjectPrompt(history, 2000)[0].Content[0].ToolResult.Text
					if strings.Contains(read, "[... truncated ...]") {
						t.Fatal("paged read truncated")
					}
					recovered.WriteString(strings.SplitN(read, "\n\n<system-reminder>", 2)[0] + "\n")
				}
				if recovered.String() != report {
					t.Fatal("paged report differs")
				}
			}
		})
	}
}

func TestSpawnReportUsesOwningWorkspaceWhenParentRunsInRepository(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "code", "backend")
	if err := os.MkdirAll(checkout, 0755); err != nil {
		t.Fatal(err)
	}
	exec, err := executor.NewLocalExecutor(checkout)
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	recorder := registerSpawnTestProvider(t, "workspace report")
	spawn := NewSpawnTool(config.ProfileConfig{Provider: recorder.name, Model: "mock"}, []tools.Tool{&builtin.ReadFileTool{}}, WithReportDirectory(ReportDirectory(root)))
	result, err := spawn.Execute(context.Background(), exec, `{"description":"review","prompt":"Review"}`)
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimPrefix(strings.SplitN(spawnTestOutputText(t, result), "\n", 2)[0], "Full report: ")
	if filepath.Dir(path) != filepath.Join(root, "artifacts", "subagent-reports") {
		t.Fatalf("report stored at %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "workspace report" {
		t.Fatalf("report = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(checkout, "artifacts")); !os.IsNotExist(err) {
		t.Fatalf("checkout artifacts stat = %v", err)
	}
}

func TestSpawnReportPrecedesTrace(t *testing.T) {
	output := formatSpawnResult("test", "explore", "/tmp", "review", "FINAL FINDINGS", []string{"read_file"}, 1, protocol.Usage{})
	if strings.Index(output, "FINAL FINDINGS") > strings.Index(output, "Trace:") {
		t.Fatal("trace crowds out report")
	}
}

type reportWriteFailureExecutor struct{ executor.Executor }

func (e reportWriteFailureExecutor) WriteFile(context.Context, string, []byte, os.FileMode) error {
	return os.ErrPermission
}

func TestSpawnReportSurvivesSaveFailure(t *testing.T) {
	recorder := registerSpawnTestProvider(t, "completed findings")
	spawn := NewSpawnTool(config.ProfileConfig{Provider: recorder.name, Model: "mock"}, []tools.Tool{&builtin.ReadFileTool{}})
	result, err := spawn.Execute(context.Background(), reportWriteFailureExecutor{newSpawnTestExecutor(t)}, `{"description":"review","prompt":"Review"}`)
	if err != nil {
		t.Fatal(err)
	}
	output := spawnTestOutputText(t, result)
	if !strings.Contains(output, "Full report file could not be saved:") || !strings.Contains(output, "completed findings") || strings.Contains(output, "Full report:") {
		t.Fatal("save failure lost report or advertised a nonexistent file")
	}
}

func TestSpawnToolExploreFiltersTools(t *testing.T) {
	recorder := registerSpawnTestProvider(t, "explore report")
	exec := newSpawnTestExecutor(t)
	spawn := NewSpawnTool(config.ProfileConfig{Provider: recorder.name, Model: "mock"}, []tools.Tool{
		namedTool{name: "read_file"},
		namedTool{name: "grep"},
		namedTool{name: "glob"},
		namedTool{name: "web_search"},
		namedTool{name: "write_file"},
		namedTool{name: "edit"},
		namedTool{name: "shell"},
		namedTool{name: "spawn"},
	})

	_, err := spawn.Execute(context.Background(), exec, `{"description":"map code","prompt":"Find the relevant files","agent_type":"explore"}`)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	_, toolNames := recorder.snapshot()
	for _, name := range []string{"read_file", "grep", "glob", "web_search"} {
		if !containsTool(toolNames, name) {
			t.Fatalf("explore child should receive %s, got %v", name, toolNames)
		}
	}
	for _, name := range []string{"write_file", "edit", "shell", "spawn"} {
		if containsTool(toolNames, name) {
			t.Fatalf("explore child should not receive %s, got %v", name, toolNames)
		}
	}
}

func TestSpawnToolClassify(t *testing.T) {
	spawn := NewSpawnTool(config.ProfileConfig{}, nil)
	parentDir := t.TempDir()
	outsideDir := t.TempDir()

	general := spawn.Classify(tools.SafetyCall{Arguments: `{"description":"change code","prompt":"Implement it"}`})
	if general.Level != tools.LevelLow {
		t.Fatalf("general-purpose spawn should be low risk, got %s", general.Level.String())
	}

	explore := spawn.Classify(tools.SafetyCall{Arguments: `{"description":"map code","prompt":"Find files","agent_type":"explore"}`})
	if explore.Level != tools.LevelSafe {
		t.Fatalf("explore spawn should be safe, got %s", explore.Level.String())
	}

	insideScope := spawn.Classify(tools.SafetyCall{
		Arguments: `{"description":"map code","prompt":"Find files","agent_type":"explore","workdir":"child"}`,
		WorkDir:   parentDir,
		SafeDirs:  []string{parentDir},
	})
	if insideScope.RequiresApproval || insideScope.Level != tools.LevelSafe {
		t.Fatalf("explore spawn inside safe scope should be safe, got level=%s requiresApproval=%v", insideScope.Level.String(), insideScope.RequiresApproval)
	}

	outsideScope := spawn.Classify(tools.SafetyCall{
		Arguments: `{"description":"map code","prompt":"Find files","agent_type":"explore","workdir":"` + outsideDir + `"}`,
		WorkDir:   parentDir,
		SafeDirs:  []string{parentDir},
	})
	if !outsideScope.RequiresApproval {
		t.Fatalf("spawn workdir outside safe scope should require approval, got %#v", outsideScope)
	}
	if outsideScope.Level != tools.LevelLow {
		t.Fatalf("spawn workdir outside safe scope should be low risk gated by approval, got %s", outsideScope.Level.String())
	}

	// A directory that is only safe to read (a skill root) is not a place a
	// subagent may be rooted without approval: the child could write there.
	for _, agentType := range []string{"general-purpose", "explore"} {
		readOnlySafeDir := spawn.Classify(tools.SafetyCall{
			Arguments: `{"description":"d","prompt":"p","agent_type":"` + agentType + `","workdir":"` + outsideDir + `"}`,
			WorkDir:   parentDir,
			SafeDirs:  []string{parentDir, outsideDir},
		})
		if !readOnlySafeDir.RequiresApproval {
			t.Fatalf("%s spawn rooted in a read-only safe dir should require approval, got %#v", agentType, readOnlySafeDir)
		}
	}
}

func TestSpawnToolUsesRequestedWorkDir(t *testing.T) {
	recorder := registerSpawnTestProvider(t, "child report")
	exec := newSpawnTestExecutor(t)
	childDir := filepath.Join(exec.WorkDir(), "child")
	if err := os.Mkdir(childDir, 0o755); err != nil {
		t.Fatalf("Mkdir returned error: %v", err)
	}
	spawn := NewSpawnTool(config.ProfileConfig{Provider: recorder.name, Model: "mock"}, []tools.Tool{
		namedTool{name: "read_file"},
	})

	_, err := spawn.Execute(context.Background(), exec, `{"description":"inspect child","prompt":"Inspect from child workdir","agent_type":"explore","workdir":"child"}`)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	messages, _ := recorder.snapshot()
	if len(messages) == 0 || !strings.Contains(messagesText(messages), childDir) {
		t.Fatalf("child prompt did not use requested workdir %q, messages=%v", childDir, messages)
	}
}

func TestSpawnToolReturnsCompactTrace(t *testing.T) {
	name := "spawn_test_trace_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	provider := &spawnTraceProvider{name: name}
	providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
		return provider, nil
	})
	exec := newSpawnTestExecutor(t)
	spawn := NewSpawnTool(config.ProfileConfig{Provider: name, Model: "mock"}, []tools.Tool{
		namedTool{name: "read_file"},
	})

	result, err := spawn.Execute(context.Background(), exec, `{"name":"trace-agent","description":"trace child","prompt":"Read foo.go","agent_type":"explore"}`)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	output := spawnTestOutputText(t, result)
	if !strings.Contains(output, "Trace:\n[trace-agent] read_file(path=foo.go)") {
		t.Fatalf("spawn output should include compact subagent trace:\n%s", output)
	}
	metadata := result.(interface{ ToolResultMetadata() map[string]any }).ToolResultMetadata()
	subagent, ok := metadata["subagent"].(spawnResultMetadata)
	if !ok {
		t.Fatalf("spawn output should expose structured subagent metadata, got %#v", metadata["subagent"])
	}
	var call *protocol.ToolCall
	var toolResult *protocol.ToolResult
	for _, message := range subagent.History {
		for _, part := range message.Content {
			if part.ToolCall != nil {
				call = part.ToolCall
			}
			if part.ToolResult != nil {
				toolResult = part.ToolResult
			}
		}
	}
	if call == nil || call.ID != "call_1" || call.Name != "read_file" {
		t.Fatalf("structured subagent history should retain the tool call, got %#v", subagent.History)
	}
	if toolResult == nil || toolResult.ToolCallID != call.ID {
		t.Fatalf("structured subagent history should retain the matching tool result, got %#v", subagent.History)
	}
}

func TestSpawnToolPropagatesBypassPolicy(t *testing.T) {
	tests := []struct {
		name        string
		policy      agent.ApprovalPolicy
		wantErr     string
		wantExecute int
	}{
		{name: "auto pauses", policy: agent.ApprovalPolicyAuto, wantErr: "subagent paused for approval"},
		{name: "bypass executes", policy: agent.ApprovalPolicyBypass, wantExecute: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			name := "spawn_policy_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
			provider := &spawnTraceProvider{name: name, toolName: "approval_tool"}
			providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
				return provider, nil
			})
			approvalTool := &approvalSpawnTool{}
			spawn := NewSpawnTool(
				config.ProfileConfig{Provider: name, Model: "mock"},
				[]tools.Tool{approvalTool},
				WithApprovalPolicySource(func() agent.ApprovalPolicy { return test.policy }),
			)

			_, err := spawn.Execute(context.Background(), newSpawnTestExecutor(t), `{"description":"run gated tool","prompt":"Use the approval tool"}`)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Execute error = %v, want containing %q", err, test.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if approvalTool.calls != test.wantExecute {
				t.Fatalf("tool executions = %d, want %d", approvalTool.calls, test.wantExecute)
			}
		})
	}
}

func TestSpawnToolReadsApprovalPolicyAtSpawnTime(t *testing.T) {
	name := "spawn_live_policy_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
		return &spawnTraceProvider{name: name, toolName: "approval_tool"}, nil
	})
	policy := agent.ApprovalPolicyAuto
	approvalTool := &approvalSpawnTool{}
	spawn := NewSpawnTool(
		config.ProfileConfig{Provider: name, Model: "mock"},
		[]tools.Tool{approvalTool},
		WithApprovalPolicySource(func() agent.ApprovalPolicy { return policy }),
	)
	exec := newSpawnTestExecutor(t)

	_, err := spawn.Execute(context.Background(), exec, `{"description":"run gated tool","prompt":"Use the approval tool"}`)
	if err == nil || !strings.Contains(err.Error(), "subagent paused for approval") {
		t.Fatalf("Auto Execute error = %v, want approval pause", err)
	}

	policy = agent.ApprovalPolicyBypass
	if _, err := spawn.Execute(context.Background(), exec, `{"description":"run gated tool","prompt":"Use the approval tool"}`); err != nil {
		t.Fatalf("Bypass Execute: %v", err)
	}
	if approvalTool.calls != 1 {
		t.Fatalf("tool executions = %d, want 1", approvalTool.calls)
	}
}

func TestSpawnToolRoutesApprovalThroughParent(t *testing.T) {
	tests := []struct {
		name        string
		approved    bool
		omitResult  bool
		wantExecute int
	}{
		{name: "approved", approved: true, wantExecute: 1},
		{name: "denied", approved: false},
		{name: "missing decision is denied", omitResult: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			name := "spawn_parent_approval_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
			providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
				return &spawnTraceProvider{name: name, toolName: "approval_tool"}, nil
			})
			approvalTool := &approvalSpawnTool{}
			requests := 0
			requester := spawnApprovalRequesterFunc(func(_ context.Context, request SpawnApprovalRequest) ([]transport.ApprovalResult, error) {
				requests++
				if request.AgentName != "reviewer" || len(request.Actions) != 1 {
					t.Fatalf("unexpected approval request: %+v", request)
				}
				if test.omitResult {
					return nil, nil
				}
				return []transport.ApprovalResult{{
					ToolCallID: request.Actions[0].ToolCallID,
					Approved:   test.approved,
					Reason:     "test decision",
				}}, nil
			})
			spawn := NewSpawnTool(
				config.ProfileConfig{Provider: name, Model: "mock"},
				[]tools.Tool{approvalTool},
				WithApprovalPolicySource(func() agent.ApprovalPolicy { return agent.ApprovalPolicyAuto }),
				WithSpawnApprovalRequester(requester),
			)

			if _, err := spawn.Execute(context.Background(), newSpawnTestExecutor(t), `{"name":"reviewer","description":"run gated tool","prompt":"Use the approval tool"}`); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if requests != 1 {
				t.Fatalf("approval requests = %d, want 1", requests)
			}
			if approvalTool.calls != test.wantExecute {
				t.Fatalf("tool executions = %d, want %d", approvalTool.calls, test.wantExecute)
			}
		})
	}
}

func TestSpawnToolKeepsAutoChildPolicyForManualParent(t *testing.T) {
	name := "spawn_manual_parent_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	provider := &spawnTraceProvider{name: name, toolName: "low_risk_tool"}
	providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
		return provider, nil
	})
	tool := &lowRiskSpawnTool{}
	spawn := NewSpawnTool(
		config.ProfileConfig{Provider: name, Model: "mock"},
		[]tools.Tool{tool},
		WithApprovalPolicySource(func() agent.ApprovalPolicy { return agent.ApprovalPolicyManual }),
	)

	if _, err := spawn.Execute(context.Background(), newSpawnTestExecutor(t), `{"description":"run low risk tool","prompt":"Use the low risk tool"}`); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if tool.calls != 1 {
		t.Fatalf("tool executions = %d, want 1", tool.calls)
	}
}

func TestSpawnToolPropagatesManualPolicyWhenParentCanApprove(t *testing.T) {
	name := "spawn_manual_broker_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
		return &spawnTraceProvider{name: name, toolName: "low_risk_tool"}, nil
	})
	tool := &lowRiskSpawnTool{}
	requests := 0
	requester := spawnApprovalRequesterFunc(func(_ context.Context, request SpawnApprovalRequest) ([]transport.ApprovalResult, error) {
		requests++
		return []transport.ApprovalResult{{ToolCallID: request.Actions[0].ToolCallID, Approved: true}}, nil
	})
	spawn := NewSpawnTool(
		config.ProfileConfig{Provider: name, Model: "mock"},
		[]tools.Tool{tool},
		WithApprovalPolicySource(func() agent.ApprovalPolicy { return agent.ApprovalPolicyManual }),
		WithSpawnApprovalRequester(requester),
	)

	if _, err := spawn.Execute(context.Background(), newSpawnTestExecutor(t), `{"description":"run low risk tool","prompt":"Use the low risk tool"}`); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if requests != 1 || tool.calls != 1 {
		t.Fatalf("approval requests = %d, tool executions = %d; want 1 each", requests, tool.calls)
	}
}

func TestSpawnTool_SchemaIncludesOptionalProfile(t *testing.T) {
	spawn := NewSpawnTool(config.ProfileConfig{}, nil)
	schema, ok := spawn.Schema().(map[string]any)
	if !ok {
		t.Fatalf("Schema() = %T, want map[string]any", spawn.Schema())
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties = %T", schema["properties"])
	}
	profileProp, ok := props["profile"].(map[string]any)
	if !ok {
		t.Fatalf("missing profile property in schema: %#v", props)
	}
	if profileProp["type"] != "string" {
		t.Fatalf("profile.type = %v, want string", profileProp["type"])
	}
	required, _ := schema["required"].([]string)
	for _, r := range required {
		if r == "profile" {
			t.Fatalf("profile must be optional, but found in required: %v", required)
		}
	}
}

func TestSpawnTool_ProfileOverrideIsolationAndErrors(t *testing.T) {
	var mu sync.Mutex
	var usedModels []string

	providerName := "spawn_profile_override_test"
	providers.Register(providerName, func(cfg config.ProfileConfig) (providers.Provider, error) {
		mu.Lock()
		usedModels = append(usedModels, cfg.Model)
		mu.Unlock()
		return &spawnRecordingProvider{
			name:     providerName,
			response: "report from " + cfg.Model,
		}, nil
	})

	parentProfile := config.ProfileConfig{Provider: providerName, Model: "parent-claude"}
	altProfile := config.ProfileConfig{Provider: providerName, Model: "gemini-2.5-pro"}
	appCfg := &config.Config{
		DefaultProfile: "parent",
		Profiles: map[string]config.ProfileConfig{
			"parent":      parentProfile,
			"gemini-neon": altProfile,
		},
	}

	spawn := NewSpawnTool(
		parentProfile,
		[]tools.Tool{&builtin.ReadFileTool{}, &builtin.WriteFileTool{}},
		WithProfileResolver(func(_ string, name string) (config.ProfileConfig, error) {
			_, resolved, err := appCfg.ResolveProfile(name)
			return resolved, err
		}),
	)
	exec := newSpawnTestExecutor(t)
	ctx := context.Background()

	// 1. Omitting profile uses parent's current profile.
	resDefault, err := spawn.Execute(ctx, exec, `{"description":"default run","prompt":"Check default"}`)
	if err != nil {
		t.Fatalf("default Execute: %v", err)
	}
	if !strings.Contains(spawnTestOutputText(t, resDefault), "report from parent-claude") {
		t.Fatalf("default output = %q", spawnTestOutputText(t, resDefault))
	}

	// 2. Explicit profile overrides only this call.
	resOverride, err := spawn.Execute(ctx, exec, `{"description":"review","prompt":"Review code","profile":"gemini-neon","agent_type":"explore"}`)
	if err != nil {
		t.Fatalf("override Execute: %v", err)
	}
	if !strings.Contains(spawnTestOutputText(t, resOverride), "report from gemini-2.5-pro") {
		t.Fatalf("override output = %q", spawnTestOutputText(t, resOverride))
	}

	// 3. Sibling spawn without profile still uses parent's profile (no pollution).
	resSibling, err := spawn.Execute(ctx, exec, `{"description":"sibling run","prompt":"Check sibling"}`)
	if err != nil {
		t.Fatalf("sibling Execute: %v", err)
	}
	if !strings.Contains(spawnTestOutputText(t, resSibling), "report from parent-claude") {
		t.Fatalf("sibling output = %q", spawnTestOutputText(t, resSibling))
	}

	// 4. Parent's stored cfg is untouched.
	spawn.mu.RLock()
	gotParentModel := spawn.cfg.Model
	spawn.mu.RUnlock()
	if gotParentModel != "parent-claude" {
		t.Fatalf("parent SpawnTool.cfg.Model = %q, want parent-claude", gotParentModel)
	}

	// 5. Unknown profile returns a clear error without silently falling back.
	_, err = spawn.Execute(ctx, exec, `{"description":"bad profile","prompt":"Test","profile":"does-not-exist"}`)
	if err == nil {
		t.Fatal("expected error for unknown profile, got nil")
	}
	if !strings.Contains(err.Error(), "does-not-exist") || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unexpected error for unknown profile: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	wantModels := []string{"parent-claude", "gemini-2.5-pro", "parent-claude"}
	if len(usedModels) != len(wantModels) {
		t.Fatalf("usedModels = %v, want %v", usedModels, wantModels)
	}
	for i := range wantModels {
		if usedModels[i] != wantModels[i] {
			t.Fatalf("usedModels[%d] = %q, want %q (full: %v)", i, usedModels[i], wantModels[i], usedModels)
		}
	}
}

func TestSpawnTool_ProfileOverrideResolvesFromProjectConfigWhenNoResolverInjected(t *testing.T) {
	providerName := "spawn_profile_workdir_config_test"
	providers.Register(providerName, func(cfg config.ProfileConfig) (providers.Provider, error) {
		return &spawnRecordingProvider{
			name:     providerName,
			response: "workdir-report:" + cfg.Model,
		}, nil
	})

	dir := t.TempDir()
	cfgYAML := fmt.Sprintf("default_profile: main\nprofiles:\n  main:\n    provider: %s\n    model: main-model\n  gemini-neon:\n    provider: %s\n    model: gemini-neon-model\n", providerName, providerName)
	if err := os.WriteFile(filepath.Join(dir, "zotigo.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	exec, err := executor.NewLocalExecutor(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	spawn := NewSpawnTool(
		config.ProfileConfig{Provider: providerName, Model: "main-model"},
		[]tools.Tool{&builtin.ReadFileTool{}},
	)
	res, err := spawn.Execute(context.Background(), exec, `{"description":"review","prompt":"Inspect","profile":"gemini-neon"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(spawnTestOutputText(t, res), "workdir-report:gemini-neon-model") {
		t.Fatalf("output = %q", spawnTestOutputText(t, res))
	}
	if _, err := spawn.Execute(context.Background(), exec, `{"description":"bad","prompt":"Inspect","profile":"missing-profile"}`); err == nil || !strings.Contains(err.Error(), "missing-profile") {
		t.Fatalf("expected error mentioning missing-profile, got %v", err)
	}
}

func TestSpawnTool_ProfileOverridePreservesApprovalAndToolScope(t *testing.T) {
	providerName := "spawn_profile_scope_test"
	var recordedTools []string
	var mu sync.Mutex
	providers.Register(providerName, func(cfg config.ProfileConfig) (providers.Provider, error) {
		p := &spawnTraceProvider{name: providerName, toolName: "low_risk_tool"}
		return &spawnToolCapturingProvider{inner: p, onTools: func(ts []string) {
			mu.Lock()
			recordedTools = append([]string(nil), ts...)
			mu.Unlock()
		}}, nil
	})

	tool := &lowRiskSpawnTool{}
	requests := 0
	requester := spawnApprovalRequesterFunc(func(_ context.Context, request SpawnApprovalRequest) ([]transport.ApprovalResult, error) {
		requests++
		return []transport.ApprovalResult{{ToolCallID: request.Actions[0].ToolCallID, Approved: true}}, nil
	})
	altCfg := config.ProfileConfig{Provider: providerName, Model: "alt-model"}
	spawn := NewSpawnTool(
		config.ProfileConfig{Provider: providerName, Model: "parent-model"},
		[]tools.Tool{tool, &builtin.ReadFileTool{}, &builtin.WriteFileTool{}},
		WithApprovalPolicySource(func() agent.ApprovalPolicy { return agent.ApprovalPolicyManual }),
		WithSpawnApprovalRequester(requester),
		WithProfileResolver(func(_ string, name string) (config.ProfileConfig, error) {
			if name == "gemini-neon" {
				return altCfg, nil
			}
			return config.ProfileConfig{}, fmt.Errorf("profile %q not found", name)
		}),
	)

	if _, err := spawn.Execute(context.Background(), newSpawnTestExecutor(t), `{"description":"gated review","prompt":"Run tool","profile":"gemini-neon"}`); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if requests != 1 || tool.calls != 1 {
		t.Fatalf("approval requests = %d, tool calls = %d; want 1 each", requests, tool.calls)
	}
	mu.Lock()
	gotTools := append([]string(nil), recordedTools...)
	mu.Unlock()
	if containsTool(gotTools, "spawn") {
		t.Fatalf("child agent must not receive spawn tool: %v", gotTools)
	}
}

type spawnToolCapturingProvider struct {
	inner   providers.Provider
	onTools func([]string)
}

func (p *spawnToolCapturingProvider) Name() string { return p.inner.Name() }

func (p *spawnToolCapturingProvider) StreamChat(ctx context.Context, messages []protocol.Message, toolList []tools.Tool, opts ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	names := make([]string, 0, len(toolList))
	for _, tool := range toolList {
		names = append(names, tool.Name())
	}
	if p.onTools != nil {
		p.onTools(names)
	}
	return p.inner.StreamChat(ctx, messages, toolList, opts...)
}

func spawnTestOutputText(t *testing.T, result any) string {
	t.Helper()
	withText, ok := result.(interface{ ToolOutputText() string })
	if !ok {
		t.Fatalf("spawn result should expose tool output text, got %T", result)
	}
	return withText.ToolOutputText()
}

func registerSpawnTestProvider(t *testing.T, response string) *spawnRecordingProvider {
	t.Helper()
	name := "spawn_test_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	recorder := &spawnRecordingProvider{name: name, response: response}
	providers.Register(name, func(config.ProfileConfig) (providers.Provider, error) {
		return recorder, nil
	})
	return recorder
}

func newSpawnTestExecutor(t *testing.T) executor.Executor {
	t.Helper()
	exec, err := executor.NewLocalExecutor(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalExecutor returned error: %v", err)
	}
	return exec
}

func containsTool(toolNames []string, name string) bool {
	for _, toolName := range toolNames {
		if toolName == name {
			return true
		}
	}
	return false
}

func messageText(msg protocol.Message) string {
	var parts []string
	for _, part := range msg.Content {
		if part.Type == protocol.ContentTypeText {
			parts = append(parts, part.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func messagesText(messages []protocol.Message) string {
	var parts []string
	for _, msg := range messages {
		parts = append(parts, messageText(msg))
	}
	return strings.Join(parts, "\n")
}
