package codexworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

func TestSubAgentActivityDuringRun(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	for _, event := range []string{
		`"kind":"started","id":"spawn"`,
		`"kind":"interacted","id":"message"`,
		`"kind":"interacted","id":"message"`,
		`"kind":"interrupted","id":"end"`,
	} {
		h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"type":"subAgentActivity","agentThreadId":"a",`+event+`}}`)
	}
	if got := h.toolStatuses("message"); strings.Join(got, ",") != "completed" {
		t.Fatalf("message statuses=%v", got)
	}
	if got := h.toolStatuses("spawn"); strings.Join(got, ",") != "interrupted" {
		t.Fatalf("spawn statuses=%v", got)
	}
}

func syncCompletedSpawn(t *testing.T, h *bgHarness) {
	t.Helper()
	turns := []Turn{{ID: "turn_1", Status: "completed", Items: []ThreadItem{
		{ID: "spawn", Type: "subAgentActivity", Kind: "started", AgentThreadID: "a"},
		{ID: "end", Type: "subAgentActivity", Kind: "completed", AgentThreadID: "a"},
	}}}
	if err := SyncCompletedTurns(t.Context(), sessionlog.StoredItemSource{Store: h.store}, "sess_bg", time.Now(), turns); err != nil {
		t.Fatal(err)
	}
}

func TestSubAgentActivitySyncAtTurnBoundary(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"history-first", "completed"},
		{"history-before-start", "completed"},
		{"history-before-live-result", "completed"},
		{"disconnect", "exit_status_unknown,completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBGHarness(t, &fakeBGApp{})
			if tc.name == "history-before-start" {
				syncCompletedSpawn(t, h)
			}
			h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"type":"subAgentActivity","agentThreadId":"a","kind":"started","id":"spawn"}}`)
			if tc.name == "disconnect" {
				if err := h.rt.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				syncCompletedSpawn(t, h)
				if tc.name == "history-before-live-result" {
					h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"type":"subAgentActivity","agentThreadId":"a","kind":"completed","id":"end"}}`)
				}
				h.notify("turn/completed", `{"turn":{"id":"turn_1","status":"completed"}}`)
			}
			syncCompletedSpawn(t, h)
			items, _, err := h.store.ListDisplayItems(t.Context(), "sess_bg")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			for _, item := range items {
				if item.ID == "spawn" {
					calls++
				}
			}
			if calls != 1 {
				t.Fatalf("got %d spawn calls", calls)
			}
			if got := strings.Join(h.toolStatuses("spawn"), ","); got != tc.want {
				t.Fatalf("statuses=%s want %s", got, tc.want)
			}
		})
	}
}

func TestSubAgentActivityAfterTurn(t *testing.T) {
	for _, syncFirst := range []bool{false, true} {
		h := newBGHarness(t, &fakeBGApp{})
		h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"type":"subAgentActivity","agentThreadId":"a","kind":"started","id":"spawn"}}`)
		h.notify("turn/completed", `{"turn":{"id":"turn_1","status":"completed"}}`)
		h.rt.activeTurnID = "turn_2"
		h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_2","item":{"type":"subAgentActivity","agentThreadId":"a","kind":"interacted","id":"next"}}`)
		if syncFirst {
			syncCompletedSpawn(t, h)
		}
		h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"type":"subAgentActivity","agentThreadId":"a","kind":"completed","id":"end"}}`)
		if got := h.toolStatuses("spawn"); strings.Join(got, ",") != "exit_status_unknown,completed" || len(h.toolStatuses("next")) != 0 {
			t.Fatalf("syncFirst=%v statuses=%v next=%v", syncFirst, got, h.toolStatuses("next"))
		}
		if hooks := h.hooks.postToolUse("spawn"); len(hooks) != 1 || hooks[0].TurnID != "turn_1" || hooks[0].Tool.Result.Status != "succeeded" {
			t.Fatalf("hooks=%+v", hooks)
		}
	}
}

func TestSubAgentActivityIncompleteHistory(t *testing.T) {
	source := &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}
	turns := []Turn{{ID: "turn", Status: "completed", Items: []ThreadItem{
		{ID: "spawn", Type: "subAgentActivity", Kind: "started", AgentThreadID: "a"},
		{ID: "message", Type: "subAgentActivity", Kind: "interacted", AgentThreadID: "a"},
	}}}
	syncHistory := func() {
		t.Helper()
		for range 2 {
			if err := SyncCompletedTurns(t.Context(), source, "session", time.Unix(100, 0), turns); err != nil {
				t.Fatal(err)
			}
		}
	}
	syncHistory()
	items := source.Items["session"]
	if len(items) != 6 || items[2].Content[0].ToolCall.Name != "send_message" || items[4].Content[0].ToolResult.ToolCallID != "spawn" {
		t.Fatalf("incomplete history=%+v", items)
	}
	turns[0].Items = append(turns[0].Items, ThreadItem{ID: "end", Type: "subAgentActivity", Kind: "interrupted", AgentThreadID: "a"})
	syncHistory()
	items = source.Items["session"]
	if len(items) != 7 || !items[6].Content[0].ToolResult.IsError || items[6].ID == items[4].ID {
		t.Fatalf("reconciled history=%+v", items)
	}
}

func TestSubAgentActivity(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	notify := func(method, item string) {
		h.notify(method, `{"threadId":"thr_1","turnId":"turn_1","item":`+item+`}`)
	}
	const start = `{"type":"subAgentActivity","kind":"started","id":"call-a","agentThreadId":"a","agentPath":"/root/review","model":"gpt-test","reasoningEffort":"high"}`
	notify("item/started", start)
	notify("item/completed", start)
	notify("item/completed", `{"type":"subAgentActivity","kind":"started","id":"call-b","agentThreadId":"b","agentPath":"/root/other"}`)
	notify("item/completed", `{"type":"subAgentActivity","kind":"completed","id":"end-b","agentThreadId":"b"}`)
	if len(h.toolStatuses("call-a")) != 0 || h.rt.toolNames["call-a"] != "spawn_agent" {
		t.Fatal("review should still be running")
	}
	notify("item/completed", `{"type":"subAgentActivity","kind":"interrupted","id":"end-a","agentThreadId":"a"}`)
	notify("item/completed", `{"type":"subAgentActivity","kind":"completed","id":"duplicate","agentThreadId":"a"}`)
	items, _, err := h.store.ListDisplayItems(context.Background(), "sess_bg")
	if err != nil || len(items) != 6 || len(h.rt.toolOrder) != 0 {
		t.Fatalf("items=%d pending=%v err=%v", len(items), h.rt.toolOrder, err)
	}
	call := items[0].Content[0].ToolCall
	if call == nil || call.Name != "spawn_agent" || call.ID != "call-a" || !strings.Contains(call.Arguments, "/root/review") || !strings.Contains(call.Arguments, "gpt-test") || !strings.Contains(call.Arguments, "high") {
		t.Fatalf("call=%+v", call)
	}
	if got := h.toolStatuses("call-b"); len(got) != 1 || got[0] != "completed" {
		t.Fatalf("other statuses=%v", got)
	}
	if got := h.toolStatuses("call-a"); len(got) != 1 || got[0] != "interrupted" || !items[5].Content[0].ToolResult.IsError {
		t.Fatalf("review statuses=%v", got)
	}
}

func TestSubAgentActivityHistory(t *testing.T) {
	var events []ThreadItem
	if err := sonic.UnmarshalString(`[
 {"type":"subAgentActivity","kind":"started","id":"spawn","agentThreadId":"a","agentPath":"/root/review"},
 {"type":"subAgentActivity","kind":"completed","id":"end","agentThreadId":"a"},
 {"type":"subAgentActivity","kind":"interacted","id":"followup","agentThreadId":"a"},
 {"type":"subAgentActivity","kind":"completed","id":"end2","agentThreadId":"a"}
 ]`, &events); err != nil {
		t.Fatal(err)
	}
	source := &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}
	turns := []Turn{{ID: "turn", Status: "completed", Items: events}}
	for range 2 {
		if err := SyncCompletedTurns(context.Background(), source, "session", time.Unix(100, 0), turns); err != nil {
			t.Fatal(err)
		}
	}
	items := source.Items["session"]
	if len(items) != 6 || items[1].Content[0].ToolCall.Name != "spawn_agent" || items[2].Content[0].ToolResult.ToolCallID != "spawn" || items[3].Content[0].ToolCall.Name != "send_message" || items[4].Content[0].ToolResult.ToolCallID != "followup" {
		t.Fatalf("history=%+v", items)
	}
}
