package anthropic_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/executor"
	"github.com/jayyao97/zotigo/core/protocol"
	_ "github.com/jayyao97/zotigo/core/providers/anthropic"
	"github.com/jayyao97/zotigo/core/tools"
)

type recordedAnthropicRequest struct {
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id,omitempty"`
			Name      string          `json:"name,omitempty"`
			Input     json.RawMessage `json:"input,omitempty"`
			ToolUseID string          `json:"tool_use_id,omitempty"`
			Text      string          `json:"text,omitempty"`
			Content   json.RawMessage `json:"content,omitempty"`
		} `json:"content"`
	} `json:"messages"`
}

type optionalArgsTool struct {
	name      string
	schema    map[string]any
	mu        sync.Mutex
	calls     []string
	failError error
}

func (t *optionalArgsTool) Name() string        { return t.name }
func (t *optionalArgsTool) Description() string { return "test tool" }
func (t *optionalArgsTool) Schema() any         { return t.schema }
func (t *optionalArgsTool) Classify(tools.SafetyCall) tools.SafetyDecision {
	return tools.SafetyDecision{Level: tools.LevelSafe}
}
func (t *optionalArgsTool) Execute(_ context.Context, _ executor.Executor, argsJSON string) (any, error) {
	t.mu.Lock()
	t.calls = append(t.calls, argsJSON)
	t.mu.Unlock()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return nil, err
	}
	if t.failError != nil {
		return nil, t.failError
	}
	return map[string]any{"ok": true, "args": parsed}, nil
}

func (t *optionalArgsTool) CallArgs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.calls...)
}

func writeSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, ev := range events {
		_, _ = io.WriteString(w, ev)
	}
}

func sseToolUseNoDelta(callID, name string) string {
	return strings.Join([]string{
		"event: message_start\n",
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-test","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n",
		"event: content_block_start\n",
		fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, callID, name) + "\n\n",
		"event: content_block_stop\n",
		`data: {"type":"content_block_stop","index":0}` + "\n\n",
		"event: message_delta\n",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}` + "\n\n",
		"event: message_stop\n",
		`data: {"type":"message_stop"}` + "\n\n",
	}, "")
}

func sseToolUseWithDelta(callID, name string, deltas ...string) string {
	parts := []string{
		"event: message_start\n",
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-test","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n",
		"event: content_block_start\n",
		fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, callID, name) + "\n\n",
	}
	for _, delta := range deltas {
		encoded, _ := json.Marshal(delta)
		parts = append(parts,
			"event: content_block_delta\n",
			fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, encoded)+"\n\n",
		)
	}
	parts = append(parts,
		"event: content_block_stop\n",
		`data: {"type":"content_block_stop","index":0}`+"\n\n",
		"event: message_delta\n",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}`+"\n\n",
		"event: message_stop\n",
		`data: {"type":"message_stop"}`+"\n\n",
	)
	return strings.Join(parts, "")
}

func sseTextResponse(text string) string {
	encoded, _ := json.Marshal(text)
	return strings.Join([]string{
		"event: message_start\n",
		`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"model":"claude-test","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}` + "\n\n",
		"event: content_block_start\n",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n",
		"event: content_block_delta\n",
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}`, encoded) + "\n\n",
		"event: content_block_stop\n",
		`data: {"type":"content_block_stop","index":0}` + "\n\n",
		"event: message_delta\n",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":8}}` + "\n\n",
		"event: message_stop\n",
		`data: {"type":"message_stop"}` + "\n\n",
	}, "")
}

func newTestAgent(t *testing.T, baseURL string, toolList ...tools.Tool) *agent.Agent {
	t.Helper()
	exec, err := executor.NewLocalExecutor(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalExecutor: %v", err)
	}
	t.Cleanup(func() { _ = exec.Close() })
	ag, err := agent.New(config.ProfileConfig{
		Provider: "anthropic",
		Model:    "claude-test",
		APIKey:   "test-key",
		BaseURL:  baseURL,
	}, exec, agent.WithTools(toolList...))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	return ag
}

func drainEvents(t *testing.T, ch <-chan protocol.Event) (string, error) {
	t.Helper()
	var text strings.Builder
	var lastErr error
	for evt := range ch {
		if evt.Type == protocol.EventTypeContentDelta && evt.ContentPartDelta != nil {
			text.WriteString(evt.ContentPartDelta.Text)
		}
		if evt.Type == protocol.EventTypeError && evt.Error != nil {
			lastErr = evt.Error
		}
	}
	return text.String(), lastErr
}

func TestAnthropicEmptyArgsToolCall_NewCallAndNextRequest(t *testing.T) {
	var mu sync.Mutex
	var requests []recordedAnthropicRequest
	requestNum := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req recordedAnthropicRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, req)
		requestNum++
		n := requestNum
		mu.Unlock()

		if n == 1 {
			writeSSE(w, sseToolUseNoDelta("toolu_empty_01", "inspect_env"))
			return
		}
		writeSSE(w, sseTextResponse("done"))
	}))
	defer srv.Close()

	tool := &optionalArgsTool{
		name: "inspect_env",
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"scope": map[string]any{"type": "string"}},
		},
	}
	ag := newTestAgent(t, srv.URL, tool)

	ch, err := ag.Run(context.Background(), "check env")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	gotText, runErr := drainEvents(t, ch)
	if runErr != nil {
		t.Fatalf("turn error: %v", runErr)
	}
	if gotText != "done" {
		t.Fatalf("gotText = %q, want %q", gotText, "done")
	}

	calls := tool.CallArgs()
	if len(calls) != 1 || calls[0] != "{}" {
		t.Fatalf("tool calls = %#v, want [\"{}\"]", calls)
	}

	snap := ag.Snapshot()
	var persistedArgs string
	for _, msg := range snap.History {
		for _, part := range msg.Content {
			if part.Type == protocol.ContentTypeToolCall && part.ToolCall != nil && part.ToolCall.ID == "toolu_empty_01" {
				persistedArgs = part.ToolCall.Arguments
			}
		}
	}
	if persistedArgs != "{}" {
		t.Fatalf("persisted tool arguments = %q, want \"{}\"", persistedArgs)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("got %d upstream requests, want 2", len(requests))
	}
	var foundToolUseInput string
	for _, msg := range requests[1].Messages {
		for _, block := range msg.Content {
			if block.Type == "tool_use" && block.ID == "toolu_empty_01" {
				foundToolUseInput = string(block.Input)
			}
		}
	}
	if foundToolUseInput != "{}" {
		t.Fatalf("second request tool_use.input = %s, want {}", foundToolUseInput)
	}
}

func TestAnthropicEmptyArgsToolCall_PreservesExplicitArgs(t *testing.T) {
	var mu sync.Mutex
	var requests []recordedAnthropicRequest
	requestNum := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req recordedAnthropicRequest
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		requests = append(requests, req)
		requestNum++
		n := requestNum
		mu.Unlock()

		if n == 1 {
			writeSSE(w, sseToolUseWithDelta("toolu_args_01", "inspect_env", `{"scope":`, `"workspace"}`))
			return
		}
		writeSSE(w, sseTextResponse("checked workspace"))
	}))
	defer srv.Close()

	tool := &optionalArgsTool{
		name: "inspect_env",
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"scope": map[string]any{"type": "string"}},
		},
	}
	ag := newTestAgent(t, srv.URL, tool)

	ch, err := ag.Run(context.Background(), "check workspace")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, runErr := drainEvents(t, ch); runErr != nil {
		t.Fatalf("turn error: %v", runErr)
	}

	calls := tool.CallArgs()
	if len(calls) != 1 || calls[0] != `{"scope":"workspace"}` {
		t.Fatalf("tool calls = %#v, want explicit arguments preserved", calls)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("got %d upstream requests, want 2", len(requests))
	}
	var foundToolUseInput string
	for _, msg := range requests[1].Messages {
		for _, block := range msg.Content {
			if block.Type == "tool_use" && block.ID == "toolu_args_01" {
				foundToolUseInput = string(block.Input)
			}
		}
	}
	if foundToolUseInput != `{"scope":"workspace"}` {
		t.Fatalf("second request tool_use.input = %s, want {\"scope\":\"workspace\"}", foundToolUseInput)
	}
}

func TestAnthropicEmptyArgsToolCall_LegacySnapshotRecovery(t *testing.T) {
	var mu sync.Mutex
	var captured recordedAnthropicRequest
	requestCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requestCount++
		_ = json.Unmarshal(body, &captured)
		mu.Unlock()
		writeSSE(w, sseTextResponse("continued successfully"))
	}))
	defer srv.Close()

	tool := &optionalArgsTool{
		name: "zotigo_list_runtimes",
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"workspace_id": map[string]any{"type": "string"}},
		},
	}
	ag := newTestAgent(t, srv.URL, tool)

	legacyAsst := protocol.NewAssistantMessage("Checking runtimes.")
	legacyAsst.AddToolCall(protocol.ToolCall{
		ID:        "toolu_legacy_01",
		Name:      "zotigo_list_runtimes",
		Arguments: "",
	})
	legacyErrResult := protocol.NewTextToolResult("toolu_legacy_01", "Error: unexpected end of JSON input", true)
	legacyErrResult.ToolName = "zotigo_list_runtimes"

	ag.Restore(agent.Snapshot{
		State: agent.StateIdle,
		History: []protocol.Message{
			protocol.NewUserMessage("list runtimes"),
			legacyAsst,
			protocol.NewToolMessage([]protocol.ToolResult{legacyErrResult}),
		},
	})

	ch, err := ag.Run(context.Background(), "继续")
	if err != nil {
		t.Fatalf("Run continue: %v", err)
	}
	gotText, runErr := drainEvents(t, ch)
	if runErr != nil {
		t.Fatalf("continue turn error: %v", runErr)
	}
	if gotText != "continued successfully" {
		t.Fatalf("gotText = %q, want %q", gotText, "continued successfully")
	}

	// Legacy tool must NOT be replayed automatically.
	if calls := tool.CallArgs(); len(calls) != 0 {
		t.Fatalf("legacy tool was replayed unexpectedly: %#v", calls)
	}

	mu.Lock()
	defer mu.Unlock()
	if requestCount != 1 {
		t.Fatalf("requestCount = %d, want 1", requestCount)
	}

	var toolUseInput string
	var toolResultID, toolResultBody string
	for _, msg := range captured.Messages {
		for _, block := range msg.Content {
			if block.Type == "tool_use" && block.ID == "toolu_legacy_01" {
				toolUseInput = string(block.Input)
			}
			if block.Type == "tool_result" && block.ToolUseID == "toolu_legacy_01" {
				toolResultID = block.ToolUseID
				toolResultBody = string(block.Content)
			}
		}
	}
	if toolUseInput != "{}" {
		t.Fatalf("legacy tool_use.input = %s, want {}", toolUseInput)
	}
	if toolResultID != "toolu_legacy_01" || !strings.Contains(toolResultBody, "unexpected end of JSON input") {
		t.Fatalf("legacy tool_result not preserved: id=%q body=%s", toolResultID, toolResultBody)
	}
	wireSample, _ := json.MarshalIndent(captured.Messages, "", "  ")
	t.Logf("legacy recovery outbound messages:\n%s", wireSample)
}

func TestAnthropicEmptyArgsToolCall_NewCallMissingRequiredNotNormalized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, sseToolUseNoDelta("toolu_req_01", "read_file"))
	}))
	defer srv.Close()

	requiredTool := &optionalArgsTool{
		name: "read_file",
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	}
	ag := newTestAgent(t, srv.URL, requiredTool)
	ch, err := ag.Run(context.Background(), "read something")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, runErr := drainEvents(t, ch)
	if runErr == nil {
		t.Fatal("expected error when converting invalid empty-arg required tool call on next turn, got nil")
	}
	calls := requiredTool.CallArgs()
	if len(calls) != 1 || calls[0] != "" {
		t.Fatalf("required tool should receive raw empty string without silent {} normalization, got %#v", calls)
	}
	if !strings.Contains(runErr.Error(), "toolu_req_01") || !strings.Contains(runErr.Error(), "read_file") {
		t.Fatalf("expected error to identify toolu_req_01/read_file, got %v", runErr)
	}
}

func sseToolUseWithStartInput(callID, name, rawInputJSON string, deltas ...string) string {
	parts := []string{
		"event: message_start\n",
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-test","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n",
		"event: content_block_start\n",
		fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":%s}}`, callID, name, rawInputJSON) + "\n\n",
	}
	for _, delta := range deltas {
		encoded, _ := json.Marshal(delta)
		parts = append(parts,
			"event: content_block_delta\n",
			fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, encoded)+"\n\n",
		)
	}
	parts = append(parts,
		"event: content_block_stop\n",
		`data: {"type":"content_block_stop","index":0}`+"\n\n",
		"event: message_delta\n",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}`+"\n\n",
		"event: message_stop\n",
		`data: {"type":"message_stop"}`+"\n\n",
	)
	return strings.Join(parts, "")
}

func TestAnthropicEmptyArgsToolCall_StartInputPreservedAndNoDuplicateMerge(t *testing.T) {
	t.Run("non-empty start.input without deltas is preserved instead of overwritten to {}", func(t *testing.T) {
		var mu sync.Mutex
		var requests []recordedAnthropicRequest
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req recordedAnthropicRequest
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			requests = append(requests, req)
			n++
			cur := n
			mu.Unlock()
			if cur == 1 {
				writeSSE(w, sseToolUseWithStartInput("toolu_start_obj", "inspect_env", `{"scope":"workspace"}`))
				return
			}
			writeSSE(w, sseTextResponse("ok"))
		}))
		defer srv.Close()

		tool := &optionalArgsTool{
			name:   "inspect_env",
			schema: map[string]any{"type": "object", "properties": map[string]any{"scope": map[string]any{"type": "string"}}},
		}
		ag := newTestAgent(t, srv.URL, tool)
		ch, err := ag.Run(context.Background(), "check")
		if err != nil {
			t.Fatal(err)
		}
		if _, runErr := drainEvents(t, ch); runErr != nil {
			t.Fatalf("turn error: %v", runErr)
		}
		if calls := tool.CallArgs(); len(calls) != 1 || calls[0] != `{"scope":"workspace"}` {
			t.Fatalf("executed args = %#v, want [{\"scope\":\"workspace\"}]", calls)
		}
		var persisted string
		for _, msg := range ag.Snapshot().History {
			for _, part := range msg.Content {
				if part.Type == protocol.ContentTypeToolCall && part.ToolCall != nil && part.ToolCall.ID == "toolu_start_obj" {
					persisted = part.ToolCall.Arguments
				}
			}
		}
		if persisted != `{"scope":"workspace"}` {
			t.Fatalf("persisted args = %q, want {\"scope\":\"workspace\"}", persisted)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 2 {
			t.Fatalf("requests = %d, want 2", len(requests))
		}
		var wireInput string
		for _, msg := range requests[1].Messages {
			for _, block := range msg.Content {
				if block.Type == "tool_use" && block.ID == "toolu_start_obj" {
					wireInput = string(block.Input)
				}
			}
		}
		if wireInput != `{"scope":"workspace"}` {
			t.Fatalf("wire tool_use.input = %s, want {\"scope\":\"workspace\"}", wireInput)
		}
	})

	t.Run("start.input plus input_json_delta does not duplicate arguments", func(t *testing.T) {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n++
			if n == 1 {
				writeSSE(w, sseToolUseWithStartInput("toolu_start_and_delta", "inspect_env", `{"scope":"stale"}`, `{"scope":"fresh"}`))
				return
			}
			writeSSE(w, sseTextResponse("ok"))
		}))
		defer srv.Close()

		tool := &optionalArgsTool{
			name:   "inspect_env",
			schema: map[string]any{"type": "object", "properties": map[string]any{"scope": map[string]any{"type": "string"}}},
		}
		ag := newTestAgent(t, srv.URL, tool)
		ch, err := ag.Run(context.Background(), "check")
		if err != nil {
			t.Fatal(err)
		}
		if _, runErr := drainEvents(t, ch); runErr != nil {
			t.Fatalf("turn error: %v", runErr)
		}
		if calls := tool.CallArgs(); len(calls) != 1 || calls[0] != `{"scope":"fresh"}` {
			t.Fatalf("executed args = %#v, want [{\"scope\":\"fresh\"}] without duplicate concatenation", calls)
		}
	})
}

func TestAnthropicEmptyArgsToolCall_ErrorBoundaries(t *testing.T) {
	requiredTool := &optionalArgsTool{
		name: "read_file",
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	}
	optionalTool := &optionalArgsTool{
		name: "inspect_env",
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"scope": map[string]any{"type": "string"}},
		},
	}

	tests := []struct {
		name         string
		tool         tools.Tool
		callID       string
		rawArguments string
		wantErrPart  string
	}{
		{
			name:         "missing required parameter stays rejected",
			tool:         requiredTool,
			callID:       "toolu_req_missing",
			rawArguments: "",
			wantErrPart:  "empty arguments are not allowed",
		},
		{
			name:         "truncated JSON rejected with call context",
			tool:         optionalTool,
			callID:       "toolu_truncated",
			rawArguments: `{"scope":"work`,
			wantErrPart:  "invalid JSON arguments",
		},
		{
			name:         "array input rejected as non-object",
			tool:         optionalTool,
			callID:       "toolu_array",
			rawArguments: `["workspace"]`,
			wantErrPart:  "must be a JSON object",
		},
		{
			name:         "null input rejected as non-object",
			tool:         optionalTool,
			callID:       "toolu_null",
			rawArguments: `null`,
			wantErrPart:  "must be a JSON object",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstreamCalled := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalled = true
				writeSSE(w, sseTextResponse("should not reach"))
			}))
			defer srv.Close()

			ag := newTestAgent(t, srv.URL, tc.tool)
			asst := protocol.NewAssistantMessage("")
			asst.AddToolCall(protocol.ToolCall{
				ID:        tc.callID,
				Name:      tc.tool.Name(),
				Arguments: tc.rawArguments,
			})
			tr := protocol.NewTextToolResult(tc.callID, "Error: bad args", true)
			tr.ToolName = tc.tool.Name()

			ag.Restore(agent.Snapshot{
				State: agent.StateIdle,
				History: []protocol.Message{
					protocol.NewUserMessage("hi"),
					asst,
					protocol.NewToolMessage([]protocol.ToolResult{tr}),
				},
			})

			ch, err := ag.Run(context.Background(), "继续")
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			_, runErr := drainEvents(t, ch)
			if runErr == nil {
				t.Fatal("expected error, got nil")
			}
			if upstreamCalled {
				t.Fatal("upstream should not be called when tool_use arguments are invalid")
			}
			if !strings.Contains(runErr.Error(), tc.callID) || !strings.Contains(runErr.Error(), tc.tool.Name()) || !strings.Contains(runErr.Error(), tc.wantErrPart) {
				t.Fatalf("error = %q, want callID %q, toolName %q, and %q", runErr.Error(), tc.callID, tc.tool.Name(), tc.wantErrPart)
			}
		})
	}
}
