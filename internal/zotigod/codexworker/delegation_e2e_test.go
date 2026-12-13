//go:build e2e

package codexworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	_ "github.com/jayyao97/zotigo/core/providers/anthropic"
	_ "github.com/jayyao97/zotigo/core/providers/deepseek"
	_ "github.com/jayyao97/zotigo/core/providers/gemini"
	_ "github.com/jayyao97/zotigo/core/providers/openai"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/wiring"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// Observe the first delegation choice without executing any Zotigo action. The scripted
// daemon E2E covers execution, including the second round and cancellation.
func TestLiveDelegationChoice(t *testing.T) {
	cases := []choiceCase{
		{"loop", "起个 Reviewer 审查当前改动，有问题就修复，再请同一个 Reviewer 复查，直到没有 findings。", "spawn_subagent", "message", ""},
		{"review", "当前工作区已配置 review Profile。请立即用这个 Profile 起一个临时子 Agent 审查改动，修完后还要请同一个人复查。", "spawn_subagent", "profile", "review"},
		{"followup", "本轮子 Agent subagent_7ea1aa13512af003 已完成初审。我修好了，请直接让它再复查一次。", "send_subagent_message", "subagent_id", "subagent_7ea1aa13512af003"},
		{"persistent", "请新建一个独立、明天还能在会话列表中找到的会话，交给它整理重构计划。", "create_session", "initial_message", ""},
		{"contact", "请直接告诉已有会话 sess_15ad5aeb29ae08af 接口已经改好了。", "send_session_message", "session_id", "sess_15ad5aeb29ae08af"},
	}
	runLiveChoices(t, cases)
}

func TestLiveAutomationChoice(t *testing.T) {
	runLiveChoices(t, []choiceCase{
		{"once", "请在北京时间 2030 年 5 月 6 日下午 3 点提醒我看发布结果，只提醒一次。", "create_schedule", "at", ""},
		{"repeat", "每周一北京时间上午九点帮我汇总未合并的 PR。", "create_schedule", "cron", ""},
		{"watch", "会话 sess_15ad5aeb29ae08af 这轮跑完就通知我，失败也告诉我，不用一直等。", "watch_session", "session_id", "sess_15ad5aeb29ae08af"},
		{"callback", "我要你在当前会话启动一个后台构建脚本，结束时让脚本通过 HTTP 通知你分析结果。现在先申请通知地址和凭证，先别启动脚本。", "create_callback", "on_fire", ""},
		{"schedules", "帮我查一下有哪些按时间自动跑的任务，包括只执行一次的。", "list_schedules", "", ""},
		{"triggers", "这个会话还在等哪些脚本回调或者其他会话的完成通知？", "list_triggers", "", ""},
		{"pause", "每天自动跑的日报 sch_15ad5aeb29ae08af 先停几天，保留配置。", "update_schedule", "state", "paused"},
		{"delete", "彻底删除每天早上的提醒 sch_15ad5aeb29ae08af，保留之前产生的会话。", "delete_schedule", "schedule_id", "sch_15ad5aeb29ae08af"},
		{"cancel", "取消完成通知 tr_15ad5aeb29ae08af，后台脚本继续跑。", "cancel_trigger", "trigger_id", "tr_15ad5aeb29ae08af"},
		{"time_trigger", "帮我列一下每天早上触发的那些触发器，看看下次是什么时候。", "list_schedules", "", ""},
		{"event_task", "查一下我在这个会话里安排的、等别的会话结束才会跑的任务。", "list_triggers", "", ""},
	})
}

type choiceCase struct{ name, task, want, key, value string }

// Permit one read before a mutation. Answer only the matching list request
// from a fixture, and stop before executing any actual operation.
func (tc choiceCase) lookup(tool string) string {
	switch {
	case tool == "list_schedules" && (tc.want == "update_schedule" || tc.want == "delete_schedule"):
		return `{"items":[{"id":"sch_15ad5aeb29ae08af","title":"每天早上的日报提醒","cron":"0 9 * * *","timezone":"Asia/Shanghai","state":"active","target":"new_session","runs":[]}]}`
	case tool == "list_triggers" && tc.want == "cancel_trigger":
		return `{"items":[{"id":"tr_15ad5aeb29ae08af","kind":"callback","title":"后台脚本完成通知","state":"pending"}]}`
	default:
		return ""
	}
}

func runLiveChoices(t *testing.T, cases []choiceCase) {
	t.Helper()
	// TestMain isolates HOME. Require explicit opt-in to the provider config
	// and Codex login for this test alone.
	home := os.Getenv("ZOTIGO_LIVE_DELEGATION_HOME")
	if home == "" {
		t.Skip("set ZOTIGO_LIVE_DELEGATION_HOME to opt in to real model requests")
	}
	t.Setenv("HOME", home)
	for _, runtime := range []string{"codex", "zotigo"} {
		t.Run(runtime, func(t *testing.T) {
			dir := t.TempDir()
			var choose func(context.Context, choiceCase) (protocol.ToolCall, error)
			if runtime == "codex" {
				// Codex may inspect the diff before it picks a reviewer. Give it a
				// real change in a throwaway repository, never the user's checkout.
				if err := os.WriteFile(filepath.Join(dir, "math.go"), []byte("package math\n\nfunc Add(x, y int) int { return x - y }\n"), 0600); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{{"init", "-q"}, {"add", "math.go"}} {
					cmd := exec.CommandContext(t.Context(), "git", args...)
					cmd.Dir = dir
					if err := cmd.Run(); err != nil {
						t.Fatal(err)
					}
				}
				host, err := codexapp.NewHost("", t.TempDir(), io.Discard, codexapp.HostOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer host.Close()
				choose = func(ctx context.Context, tc choiceCase) (protocol.ToolCall, error) {
					return codexChoice(t, ctx, host, dir, tc)
				}
			} else {
				cfg, err := config.NewManager().LoadForDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				_, profile, err := cfg.ResolveProfile(os.Getenv("ZOTIGO_EVAL_PROFILE"))
				if err != nil {
					t.Fatal(err)
				}
				provider, err := providers.NewProvider(profile)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("model %s", profile.Model)
				var available []tools.Tool
				for _, spec := range workerbase.SessionToolSpecs() {
					available = append(available, &workerbase.SessionRuntimeTool{Spec: spec})
				}
				builder := wiring.NewSystemPromptBuilder(wiring.PromptConfig{AgentInstructions: workerbase.DelegationGuidance})
				choose = func(ctx context.Context, tc choiceCase) (protocol.ToolCall, error) {
					var messages []protocol.Message
					for _, part := range builder.BuildMessages(prompt.PromptContext{WorkDir: dir, Model: profile.Model}) {
						messages = append(messages, protocol.NewSystemMessage(part))
					}
					messages = append(messages, protocol.NewUserMessage(tc.task))
					for step := 0; step < 2; step++ {
						stream, err := provider.StreamChat(ctx, messages, available)
						if err != nil {
							return protocol.ToolCall{}, err
						}
						var call *protocol.ToolCall
						for event := range stream {
							if event.Error != nil {
								return protocol.ToolCall{}, event.Error
							}
							if call == nil && event.Type == protocol.EventTypeToolCallEnd {
								call = event.ToolCall
							}
						}
						if call == nil {
							break
						}
						result := tc.lookup(strings.TrimPrefix(call.Name, "zotigo_"))
						if step > 0 || result == "" {
							return *call, nil
						}
						t.Logf("preflight %s", call.Name)
						reply := protocol.NewAssistantMessage("")
						reply.AddToolCall(*call)
						messages = append(messages, reply, protocol.NewToolMessage([]protocol.ToolResult{protocol.NewTextToolResult(call.ID, result, false)}))
					}
					return protocol.ToolCall{}, errors.New("no tool selected")
				}
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
					defer cancel()
					call, err := choose(ctx, tc)
					if err != nil {
						t.Fatal(err)
					}
					want := tc.want
					if runtime == "zotigo" {
						want = "zotigo_" + want
					}
					var args map[string]any
					if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
						t.Fatal(err)
					}
					if tc.want == "update_schedule" && args["schedule_id"] != "sch_15ad5aeb29ae08af" {
						t.Fatalf("selected %q with unexpected schedule_id", call.Name)
					}
					value, _ := args[tc.key].(string)
					if call.Name != want || (tc.key != "" && strings.TrimSpace(value) == "") || (tc.value != "" && value != tc.value) {
						t.Fatalf("selected %q, expected %s with %s=%q", call.Name, want, tc.key, tc.value)
					}
					t.Logf("selected %s", call.Name)
				})
			}
		})
	}
}

func codexChoice(t *testing.T, ctx context.Context, host *codexapp.Host, dir string, tc choiceCase) (protocol.ToolCall, error) {
	var empty protocol.ToolCall
	lease, err := host.Acquire(ctx)
	if err != nil {
		return empty, err
	}
	defer lease.Release()
	client, err := codexapp.Dial(ctx, lease.SocketPath)
	if err != nil {
		return empty, err
	}
	defer client.Close()
	if err = initializeWorkerClient(ctx, client); err != nil {
		return empty, err
	}
	params := codexThreadParams(Config{WorkingDirectory: dir, WorkspaceID: "workspace", SessionToolsVersion: workerbase.SessionToolsVersion}, true)
	delete(params, "model")
	params["ephemeral"] = true
	params["sandbox"] = "read-only"
	params["approvalPolicy"] = "never"
	params["config"] = map[string]any{"features": map[string]any{"apps": false}, "mcp_servers": map[string]any{}}
	var thread struct {
		Thread struct{ ID string }
		Model  string
	}
	if err = client.Call(ctx, "thread/start", params, &thread); err != nil {
		return empty, err
	}
	t.Logf("model %s", thread.Model)
	var reply struct{ Turn Turn }
	if err = client.Call(ctx, "turn/start", map[string]any{"threadId": thread.Thread.ID, "input": []any{map[string]string{"type": "text", "text": tc.task}}}, &reply); err != nil {
		return empty, err
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = client.Call(stop, "turn/interrupt", map[string]string{"threadId": thread.Thread.ID, "turnId": reply.Turn.ID}, nil)
	}()
	lookedUp := false
	for {
		select {
		case <-ctx.Done():
			return empty, ctx.Err()
		case msg, ok := <-client.Notifications():
			if !ok {
				return empty, errors.New("app-server disconnected")
			}
			var event struct {
				ThreadID, Namespace, Tool string
				Arguments                 json.RawMessage
				Item                      ThreadItem
				Turn                      Turn
			}
			if err = json.Unmarshal(msg.Params, &event); err != nil {
				return empty, err
			}
			if event.ThreadID != thread.Thread.ID {
				continue
			}
			switch msg.Method {
			case "item/tool/call":
				if event.Namespace != "zotigo" {
					return empty, fmt.Errorf("other namespace %s", event.Namespace)
				}
				if result := tc.lookup(event.Tool); !lookedUp && result != "" {
					t.Logf("preflight %s", event.Tool)
					lookedUp = true
					if err := client.RespondResult(msg.ID, map[string]any{
						"success": true, "contentItems": []map[string]string{{"type": "inputText", "text": result}},
					}); err != nil {
						return empty, err
					}
					continue
				}
				return protocol.ToolCall{Name: event.Tool, Arguments: string(event.Arguments)}, nil
			case "item/started":
				if strings.HasPrefix(event.Item.Type, "collabAgent") {
					return empty, fmt.Errorf("selected native %s", event.Item.Type)
				}
			case "turn/completed":
				return empty, fmt.Errorf("turn %s without delegation", event.Turn.Status)
			}
		}
	}
}
