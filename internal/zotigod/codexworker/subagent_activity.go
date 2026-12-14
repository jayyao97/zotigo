package codexworker

import (
	"context"

	"github.com/jayyao97/zotigo/core/protocol"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

// Codex gives each activity its own ID. Keep the initiating call ID and
// metadata until the corresponding child thread finishes this round.
type subagentCalls struct {
	active map[string]ThreadItem
	seen   map[string]bool
}

func (calls *subagentCalls) observe(event ThreadItem) (ThreadItem, bool) {
	thread := event.AgentThreadID
	if thread == "" || event.ID == "" || calls.seen[event.ID] {
		return ThreadItem{}, false
	}
	if calls.seen == nil {
		calls.seen = make(map[string]bool)
		calls.active = make(map[string]ThreadItem)
	}
	calls.seen[event.ID] = true
	call, active := calls.active[thread]
	switch event.Kind {
	case "started", "interacted":
		event.Tool = "spawn_agent"
		if event.Kind == "interacted" {
			event.Tool = "send_message"
			if active {
				// Delivery is complete. The next terminal event still belongs
				// to the round that was running when the message arrived.
				event.Status = "completed"
				return event, true
			}
		} else if active {
			return ThreadItem{}, false
		}
		event.Status = "inProgress"
		calls.active[thread] = event
		return event, true
	case "completed", "interrupted":
		if !active {
			return ThreadItem{}, false
		}
		delete(calls.active, thread)
		call.Status = event.Kind
		return call, true
	default:
		return ThreadItem{}, false
	}
}

// The parent may already be running another turn on the same child thread.
// Resolve only calls retained for this specific parent turn.
func (r *Runtime) completeLateSubagent(ctx context.Context, event codexItemNotification) error {
	calls, ok := r.lateSubagents[event.TurnID]
	if !ok || (event.Item.Kind != "completed" && event.Item.Kind != "interrupted") {
		return nil
	}
	call, ok := calls.observe(event.Item)
	if !ok {
		return nil
	}
	if len(calls.active) == 0 {
		delete(r.lateSubagents, event.TurnID)
	}
	return r.finishSubagent(ctx, event.TurnID, call)
}

func (r *Runtime) finishSubagent(ctx context.Context, turnID string, call ThreadItem) error {
	result, _, err := codexToolResult(call, call.Tool)
	if err != nil {
		return err
	}
	if err := r.appendSubagentResult(ctx, turnID, result); err != nil {
		return err
	}
	_, args, _, err := codexToolCall(call)
	if err != nil {
		return err
	}
	r.dispatchPostToolUseWithContext(ctx, call.ID, result, codexToolResultStatus(call.Status, result), codexBackgroundToolContext{
		TurnID: turnID, ToolName: call.Tool, NativeName: call.Type, Arguments: args,
	})
	return nil
}

func (r *Runtime) recordPendingSubagent(ctx context.Context, id, name string) error {
	return r.appendSubagentResult(ctx, r.activeTurnID, exitStatusUnknownResult(id, name))
}

// History refresh may have already recorded the result, even before we see
// turn/completed. Only a final result can supersede a provisional one.
func (r *Runtime) appendSubagentResult(ctx context.Context, turnID string, result *zotigosession.DisplayToolResult) error {
	_, err := r.appendSubagentItem(ctx, zotigosession.DisplayItem{
		Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
		Content:       []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: result}},
		Turn:          &zotigosession.DisplayTurn{ID: turnID},
		BeforeInputID: r.displayItems[result.ToolCallID].beforeInputID,
	})
	return err
}

func (r *Runtime) appendSubagentItem(ctx context.Context, item zotigosession.DisplayItem) (bool, error) {
	result := item.Content[0].ToolResult
	source := sessionlog.StoredItemSource{Store: r.store}
	stored, appended, err := source.AppendItemAtomically(ctx, r.cfg.SessionID, func(items []zotigosession.DisplayItem) (zotigosession.DisplayItem, bool, error) {
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].Subagent != nil {
				continue
			}
			if result == nil {
				if items[i].ID == item.ID {
					return zotigosession.DisplayItem{}, false, nil
				}
				continue
			}
			for _, part := range items[i].Content {
				prev := part.ToolResult
				if prev != nil && prev.ToolCallID == result.ToolCallID && (!provisionalSubagentResult(prev) || provisionalSubagentResult(result)) {
					return zotigosession.DisplayItem{}, false, nil
				}
			}
		}
		return item, true, nil
	})
	if err != nil {
		return false, err
	}
	if appended && r.writer != nil {
		r.writer.SendDisplayItem(stored)
	}
	return appended, nil
}

func provisionalSubagentResult(result *zotigosession.DisplayToolResult) bool {
	fields, _ := result.JSON.(map[string]any)
	return (result.ToolName == "spawn_agent" || result.ToolName == "send_message") && fields["status"] == "exit_status_unknown"
}
