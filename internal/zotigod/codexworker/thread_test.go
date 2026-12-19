package codexworker

import (
	"context"
	"strings"
	"testing"

	"github.com/jayyao97/zotigo/internal/channels"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestResumeUnboundCodexClearsChannelOverrides(t *testing.T) {
	rpc := &codexWorkerRPC{}
	err := resumeCodexThread(context.Background(), rpc, Config{
		ThreadID: "thread", WorkingDirectory: t.TempDir(), Model: "model", ChannelToolsVersion: channels.RuntimeToolsVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := rpc.requests["thread/resume"]
	if value, present := request["developerInstructions"]; !present || value != "" {
		t.Fatalf("developer instructions not explicitly cleared: %#v", request)
	}
	if request["approvalsReviewer"] != "user" {
		t.Fatalf("reviewer not cleared: %#v", request)
	}
}

func TestCodexThreadIdentityOnStartAndResume(t *testing.T) {
	for _, dynamic := range []bool{false, true} {
		params := codexThreadParams(Config{
			Config:      workerbase.Config{SessionID: "sess_child"},
			WorkspaceID: "workspace_current", DeveloperInstructions: "Existing instructions.",
		}, dynamic)
		text, _ := params["developerInstructions"].(string)
		for _, want := range []string{"Existing instructions.", "artifacts/", "sandbox:", "session_id: sess_child", "workspace_id: workspace_current"} {
			if !strings.Contains(text, want) {
				t.Fatalf("instructions missing %q: %s", want, text)
			}
		}
	}
}

func TestCodexMainThreadAndBackgroundSeparation(t *testing.T) {
	cfg := Config{Config: workerbase.Config{SessionID: workerbase.MainSessionID}, WorkspaceID: "workspace_main", SessionToolsVersion: workerbase.SessionToolsVersion}
	for _, fresh := range []bool{true, false} {
		params := codexThreadParams(cfg, fresh)
		if !strings.Contains(params["developerInstructions"].(string), workerbase.MainSystemPrompt) {
			t.Fatal("missing main role")
		}
		_, tools := params["dynamicTools"]
		if tools != fresh {
			t.Fatal("unexpected dynamic tool registration")
		}
	}
	params := textThreadParams(t.TempDir(), "model", "review")
	if params["ephemeral"] != true || params["sandbox"] != "read-only" || params["approvalPolicy"] != "never" || len(params["dynamicTools"].([]any)) != 0 || len(params["environments"].([]any)) != 0 {
		t.Fatal(params)
	}
	for _, kind := range []string{"fileChange", "commandExecution", "dynamicToolCall", "mcpToolCall", "subAgentActivity", "unknown"} {
		if textInferenceItem(kind) {
			t.Fatal(kind)
		}
	}
}
