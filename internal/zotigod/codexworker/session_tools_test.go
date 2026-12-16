package codexworker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestCodexSessionToolsStartResumeAndCallback(t *testing.T) {
	cfg := Config{WorkspaceID: "workspace", SessionToolsVersion: 1, ChannelToolsVersion: 1}
	specs := codexThreadParams(cfg, true)["dynamicTools"].([]any)
	if !strings.Contains(fmt.Sprint(specs), "spawn_subagent") {
		t.Fatal("channel missing subagents")
	}
	if len(specs) != 1 {
		t.Fatalf("namespaces=%v", specs)
	}
	if _, ok := codexThreadParams(cfg, false)["dynamicTools"]; ok {
		t.Fatal("resume reinjected tools")
	}
	if _, ok := codexThreadParams(Config{}, true)["dynamicTools"]; ok {
		t.Fatal("legacy session upgraded without binding")
	}
	rpc := &codexWorkerRPC{}
	results := make(chan wire.RuntimeToolResult, 1)
	runtime := &Runtime{cfg: cfg, app: rpc, threadID: "thread", activeTurnID: "turn", writer: workerbase.NewUnstartedWriter(nil, 1), runtimeToolResults: results}
	done := make(chan error, 1)
	go func() {
		done <- runtime.executeCodexRuntimeTool(context.Background(), codexapp.Message{ID: json.RawMessage(`1`), Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","callId":"call","namespace":"zotigo","tool":"list_sessions","arguments":{}}`)})
	}()
	message := <-runtime.writer.Queue()
	if message.RuntimeToolRequest.Namespace != "zotigo" || message.RuntimeToolRequest.TurnID != "turn" || message.RuntimeToolRequest.CallID != "call" {
		t.Fatalf("request=%+v", message)
	}
	results <- wire.RuntimeToolResult{RequestID: "call", Text: `{"sessions":[]}`}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rpc.response.(map[string]any)["success"] != true {
		t.Fatalf("response=%v", rpc.response)
	}
}

func TestDelegationToolsAndLegacyResume(t *testing.T) {
	cfg := Config{WorkspaceID: "workspace", SessionToolsVersion: workerbase.SessionToolsVersion}
	for _, start := range []bool{true, false} {
		params := codexThreadParams(cfg, start)
		if !strings.Contains(params["developerInstructions"].(string), workerbase.DelegationGuidance) {
			t.Fatal("missing delegation guidance")
		}
	}
	specs := workerbase.SessionToolSpecs()
	seen := map[string]bool{}
	for _, spec := range specs {
		seen[spec.Name] = true
	}
	for _, name := range []string{"send_session_message", "spawn_subagent", "send_subagent_message", "wait_subagent", "list_subagents", "close_subagent"} {
		if !seen[name] {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"send_message", "spawn_agent", "send_agent_message", "wait_agent", "list_agents", "close_agent"} {
		if seen[name] {
			t.Fatalf("ambiguous name advertised: %s", name)
		}
	}
	standalone := fmt.Sprint(codexThreadParams(Config{SessionToolsVersion: workerbase.SessionToolsVersion}, true)["dynamicTools"])
	if !strings.Contains(standalone, "spawn_subagent") || strings.Contains(standalone, "create_session") {
		t.Fatal(standalone)
	}
	for _, old := range []Config{{WorkspaceID: "workspace", SessionToolsVersion: 1}, {SessionToolsVersion: 1, ChannelToolsVersion: 1}, {}} {
		if strings.Contains(fmt.Sprint(codexThreadParams(old, false)["developerInstructions"]), "spawn_subagent") {
			t.Fatal("unavailable tools recommended")
		}
	}
}

func TestLegacyCodexSessionMessage(t *testing.T) {
	results := make(chan wire.RuntimeToolResult, 1)
	results <- wire.RuntimeToolResult{RequestID: "old-call", Text: "accepted"}
	runtime := &Runtime{cfg: Config{SessionToolsVersion: 1}, app: &codexWorkerRPC{}, threadID: "thread", activeTurnID: "turn", writer: workerbase.NewUnstartedWriter(nil, 1), runtimeToolResults: results}
	err := runtime.executeCodexRuntimeTool(t.Context(), codexapp.Message{ID: json.RawMessage("1"), Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","callId":"old-call","namespace":"zotigo","tool":"send_message","arguments":{"session_id":"sess_other","text":"hello"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if req := (<-runtime.writer.Queue()).RuntimeToolRequest; req.Name != "send_message" || req.CallID != "old-call" {
		t.Fatalf("legacy call lost: %+v", req)
	}
}

func TestChildThreadChannelPolicy(t *testing.T) {
	prompt := session.PromptConfig{Revision: 1, ReviewAllTools: true, ApprovalInstructions: "Require owner for writes"}
	params := childThreadParams(Config{}, prompt, false)
	if instructions := fmt.Sprint(params["developerInstructions"]); strings.Contains(instructions, "channel.read_messages") || !strings.Contains(instructions, prompt.ApprovalInstructions) {
		t.Fatal(instructions)
	}
	config := params["config"].(map[string]any)
	if params["approvalsReviewer"] != "auto_review" || config["auto_review"].(map[string]any)["policy"] != codexAutoReviewPolicy(prompt) || config["features"] == nil || params["dynamicTools"] != nil {
		t.Fatal(params)
	}
	read := childThreadParams(Config{ApprovalPolicy: "manual"}, prompt, true)
	if read["sandbox"] != "read-only" || read["approvalPolicy"] != "untrusted" || read["approvalsReviewer"] != "user" {
		t.Fatal(read)
	}
}
