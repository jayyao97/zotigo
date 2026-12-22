package codexworker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/jayyao97/zotigo/core/protocol"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/hooks"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func (r *Runtime) HandleNotification(ctx context.Context, message codexapp.Message) error {
	switch message.Method {
	case "serverRequest/resolved":
		var resolved struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if err := sonic.Unmarshal(message.Params, &resolved); err != nil {
			return err
		}
		for id, pending := range r.interactions {
			if string(pending.rpcID) != string(resolved.RequestID) {
				continue
			}
			req := pending.request
			if err := r.expireInteraction(req); err != nil {
				return err
			}
			now := time.Now().UTC()
			req.Status = sessionlog.InteractionStatusExpired
			req.ResolvedAt = &now
			delete(r.interactions, id)
			if r.writer != nil {
				r.writer.SendInteractionResult(ctx, wire.InteractionResult{Interaction: &req})
			}
			return nil
		}
		for id, pending := range r.approvals {
			if string(pending.rpcID) != string(resolved.RequestID) {
				continue
			}
			if err := r.expireApproval(pending.request, "Codex request was resolved elsewhere"); err != nil {
				return err
			}
			delete(r.approvals, id)
			if r.writer != nil {
				response := sessionlog.PublicApprovalRequest(sessionlog.ResolvedApprovalFromDecision(pending.request, []zotigosession.DisplayApprovalDecision{{
					ToolCallID: pending.request.Pending[0].ToolCallID, Approved: false, Reason: "Codex request was resolved elsewhere",
				}}, time.Now().UTC()))
				r.writer.SendApprovalResult(ctx, wire.ApprovalResult{Approval: &response})
			}
			return nil
		}
		return nil
	case "thread/tokenUsage/updated":
		var updated struct {
			ThreadID   string `json:"threadId"`
			TurnID     string `json:"turnId"`
			TokenUsage struct {
				Total              codexTokenUsage `json:"total"`
				Last               codexTokenUsage `json:"last"`
				ModelContextWindow int             `json:"modelContextWindow"`
			} `json:"tokenUsage"`
		}
		if err := sonic.Unmarshal(message.Params, &updated); err != nil {
			return err
		}
		if updated.ThreadID != r.threadID {
			return nil
		}
		totalUsage := updated.TokenUsage.Total.protocolUsage()
		if r.activeTurnID != "" && updated.TurnID == r.activeTurnID {
			usage := updated.TokenUsage.Last.protocolUsage()
			if r.hasTotalUsage {
				usage = workerbase.TurnUsageDelta(r.totalUsage, totalUsage)
			}
			r.turnUsage = r.turnUsage.Add(usage)
		}
		r.totalUsage = totalUsage
		r.hasTotalUsage = true
		if updated.TokenUsage.ModelContextWindow <= 0 || updated.TokenUsage.Last.InputTokens <= 0 {
			return nil
		}
		now := time.Now().UTC()
		return r.Append(zotigosession.DisplayItem{
			Type: zotigosession.DisplayItemContextUsageUpdated,
			ContextUsage: &zotigosession.DisplayContextUsage{
				Tokens: updated.TokenUsage.Last.InputTokens,
				Window: updated.TokenUsage.ModelContextWindow,
				Status: "available", Source: "provider", UpdatedAt: now,
			},
		})
	case "item/agentMessage/delta":
		var delta struct {
			TurnID string `json:"turnId"`
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if err := sonic.Unmarshal(message.Params, &delta); err != nil {
			return err
		}
		if delta.TurnID != r.activeTurnID || delta.ItemID == "" {
			return nil
		}
		if _, exists := r.messages[delta.ItemID]; !exists {
			r.messageOrder = append(r.messageOrder, delta.ItemID)
		}
		r.trackDisplayItem(delta.ItemID, "text")
		if delta.Delta != "" && r.firstTextMS == nil && !r.turnStarted.IsZero() {
			elapsed := time.Since(r.turnStarted).Milliseconds()
			r.firstTextMS = &elapsed
		}
		r.messages[delta.ItemID] += delta.Delta
		r.writer.SendDelta(wire.DisplayDelta{ItemID: delta.ItemID, Role: string(protocol.RoleAssistant), PartType: string(protocol.ContentTypeText), Delta: delta.Delta, BeforeInputID: r.displayItems[delta.ItemID].beforeInputID})
	case "item/started":
		var started codexItemNotification
		if err := sonic.Unmarshal(message.Params, &started); err != nil {
			return err
		}
		if !r.matchesActiveItem(started.ThreadID, started.TurnID, started.Item.ID) {
			return nil
		}
		if displayActivity(started.Item.Type) {
			return r.recordActivity(ctx, started.Item, false)
		}
		switch started.Item.Type {
		case "subAgentActivity":
			// Each activity is a point event delivered via item/completed.
			return nil
		case "agentMessage":
			r.trackDisplayItem(started.Item.ID, "text")
		case "reasoning":
			r.trackDisplayItem(started.Item.ID, "reasoning")
		}
		return r.startTool(ctx, started.Item)
	case "item/commandExecution/outputDelta":
		var delta struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
			Delta    string `json:"delta"`
		}
		if err := sonic.Unmarshal(message.Params, &delta); err != nil {
			return err
		}
		if !r.matchesActiveItem(delta.ThreadID, delta.TurnID, delta.ItemID) || r.writer == nil {
			return nil
		}
		r.writer.SendDelta(wire.DisplayDelta{
			ItemID: delta.ItemID, Role: string(protocol.RoleAssistant), PartType: "tool_progress", Delta: delta.Delta,
			BeforeInputID: r.displayItems[delta.ItemID].beforeInputID,
			ToolCallID:    delta.ItemID, ToolName: r.toolNames[delta.ItemID],
		})
	case "item/completed":
		var completed codexItemNotification
		if err := sonic.Unmarshal(message.Params, &completed); err != nil {
			return err
		}
		// Late completion for a commandExecution that outlived its turn.
		if command, tracked := r.background[completed.Item.ID]; tracked && completed.ThreadID == r.threadID && !r.matchesActiveItem(completed.ThreadID, completed.TurnID, completed.Item.ID) {
			return r.completeBackgroundCommand(ctx, completed.Item, command)
		}
		if !r.matchesActiveItem(completed.ThreadID, completed.TurnID, completed.Item.ID) {
			if completed.ThreadID == r.threadID && completed.Item.Type == "subAgentActivity" {
				return r.completeLateSubagent(ctx, completed)
			}
			return nil
		}
		if completed.Item.Type == "subAgentActivity" {
			item, ok := r.subagentCalls.observe(completed.Item)
			if !ok {
				return nil
			}
			if completed.Item.Kind == "started" || completed.Item.Kind == "interacted" {
				if err := r.startTool(ctx, item); err != nil || item.Status == "inProgress" {
					return err
				}
			}
			defer delete(r.displayItems, item.ID)
			defer r.forgetTool(item.ID)
			return r.finishSubagent(ctx, completed.TurnID, item)
		}
		defer delete(r.displayItems, completed.Item.ID)
		if displayActivity(completed.Item.Type) {
			return r.recordActivity(ctx, completed.Item, true)
		}
		switch completed.Item.Type {
		case "agentMessage":
			text := completed.Item.Text
			if text == "" {
				text = r.messages[completed.Item.ID]
			}
			completed.Item.Text = text
			return r.persistAgentMessage(completed.TurnID, completed.Item)
		case "reasoning":
			text := codexReasoningText(completed.Item)
			if text == "" {
				return nil
			}
			return r.Append(zotigosession.DisplayItem{
				ID: completed.Item.ID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
				Content: []zotigosession.DisplayContentPart{{Type: string(protocol.ContentTypeReasoning), Text: text}},
			})
		case "contextCompaction":
			r.mainState = nil
			return r.Append(zotigosession.DisplayItem{
				ID: completed.Item.ID, Type: zotigosession.DisplayItemContextCompacted,
				Turn: &zotigosession.DisplayTurn{ID: completed.TurnID},
			})
		case "imageGeneration":
			if !codexImageGenerationCompleted(completed.Item) {
				return nil
			}
			item, cleanup, err := codexGeneratedImageDisplayItem(context.Background(), r.store, r.cfg.SessionStoreRoot, r.cfg.SessionID, completed.TurnID, completed.Item, time.Now().UTC())
			if err != nil {
				if errors.Is(err, errCodexImageUnavailable) {
					return r.Append(codexUnavailableImageDisplayItem(completed.Item.ID, completed.TurnID, time.Now().UTC()))
				}
				return err
			}
			if err := r.Append(item); err != nil {
				cleanup()
				return err
			}
			return nil
		default:
			result, ok, err := codexToolResult(completed.Item, r.toolNames[completed.Item.ID])
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			cleanup, err := persistCodexToolResultMedia(context.Background(), r.store, r.cfg.SessionStoreRoot, r.cfg.SessionID, result)
			if err != nil {
				return err
			}
			if err := r.Append(zotigosession.DisplayItem{
				Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
				Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: result}},
			}); err != nil {
				cleanup()
				return err
			}
			r.dispatchPostToolUse(ctx, completed.Item.ID, result, codexToolResultStatus(completed.Item.Status, result))
			r.forgetTool(completed.Item.ID)
			// A poll during the turn may already track this command.
			if _, tracked := r.background[completed.Item.ID]; tracked {
				delete(r.background, completed.Item.ID)
				r.reportBackground(ctx)
			}
			return nil
		}
	case "turn/completed":
		var completed struct {
			Turn struct {
				ID       string       `json:"id"`
				Status   string       `json:"status"`
				Duration int64        `json:"durationMs"`
				Items    []ThreadItem `json:"items"`
				Error    *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"turn"`
		}
		if err := sonic.Unmarshal(message.Params, &completed); err != nil {
			return err
		}
		if completed.Turn.ID != r.activeTurnID {
			return nil
		}
		for _, item := range completed.Turn.Items {
			if displayActivity(item.Type) {
				if err := r.recordActivity(ctx, snapshotActivity(item, completed.Turn.Status), true); err != nil {
					return err
				}
			}
		}
		for _, itemID := range r.messageOrder {
			if err := r.Append(zotigosession.DisplayItem{
				ID: itemID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
				Content: []zotigosession.DisplayContentPart{{Type: string(protocol.ContentTypeText), Text: r.messages[itemID]}},
			}); err != nil {
				return err
			}
		}
		status := strings.ToLower(completed.Turn.Status)
		itemType := zotigosession.DisplayItemTurnCompleted
		switch status {
		case "failed":
			itemType = zotigosession.DisplayItemTurnFailed
		case "interrupted":
			itemType = zotigosession.DisplayItemTurnInterrupted
		}
		errorText := ""
		if completed.Turn.Error != nil {
			errorText = completed.Turn.Error.Message
		}
		duration := completed.Turn.Duration
		if duration == 0 && !r.turnStarted.IsZero() {
			duration = time.Since(r.turnStarted).Milliseconds()
		}
		if err := r.finishActivities(ctx); err != nil {
			return err
		}
		if err := r.finishPendingTools(ctx); err != nil {
			return err
		}
		parts := r.addChildUsage()
		usage := r.turnUsage.Normalized()
		var usagePointer *protocol.Usage
		if usage != (protocol.Usage{}) {
			usagePointer = &usage
		}
		runtime := r.turnRuntime
		if err := r.Append(zotigosession.DisplayItem{
			Type: itemType, Error: errorText,
			Turn: &zotigosession.DisplayTurn{ID: r.activeTurnID, Status: status, Runtime: &runtime, FirstTextMS: r.firstTextMS, DurationMS: duration, Usage: usagePointer},
		}); err != nil {
			return err
		}
		if itemType == zotigosession.DisplayItemTurnCompleted {
			r.saveMainContext()
		} else {
			r.mainState = nil
		}
		workerbase.DispatchTurnEndHook(r.hooks, r.cfg.SessionID, "codex", r.cfg.WorkingDirectory, r.activeTurnID, status, r.turnModel, r.turnUsage)
		workerbase.RecordTurnUsage(r.store, r.cfg.SessionID, "codex", r.activeTurnID, status, r.turnModel, "", r.activeRequestContext, r.turnUsage, parts...)
		if len(r.subagentCalls.active) != 0 {
			if r.lateSubagents == nil {
				r.lateSubagents = make(map[string]subagentCalls)
			}
			r.lateSubagents[r.activeTurnID] = r.subagentCalls
		}
		r.activeTurnID = ""
		r.activeRequestContext = nil
		commandSequence := r.commandSequence
		r.turnStarted = time.Time{}
		r.turnModel = ""
		r.turnUsage = protocol.Usage{}
		r.messages = make(map[string]string)
		r.messageOrder = nil
		r.displayItems = nil
		r.subagentCalls = subagentCalls{}
		r.toolNames = make(map[string]string)
		r.toolArguments = make(map[string]string)
		r.toolNativeNames = make(map[string]string)
		r.toolOrder = nil
		if err := r.sendIdle(ctx, commandSequence); err != nil {
			return err
		}
	}
	return nil
}

type codexTokenUsage struct {
	ReasoningOutputTokens *int `json:"reasoningOutputTokens"`
	TotalTokens           int  `json:"totalTokens"`
	InputTokens           int  `json:"inputTokens"`
	CachedInputTokens     int  `json:"cachedInputTokens"`
	CacheWriteInputTokens int  `json:"cacheWriteInputTokens"`
	OutputTokens          int  `json:"outputTokens"`
}

func (u codexTokenUsage) protocolUsage() protocol.Usage {
	inputTokens := u.InputTokens - u.CachedInputTokens - u.CacheWriteInputTokens
	if inputTokens < 0 {
		inputTokens = 0
	}
	return protocol.Usage{
		ReasoningTokens:          u.ReasoningOutputTokens,
		InputTokens:              inputTokens,
		OutputTokens:             u.OutputTokens,
		TotalTokens:              u.TotalTokens,
		CacheCreationInputTokens: u.CacheWriteInputTokens,
		CacheReadInputTokens:     u.CachedInputTokens,
	}
}

func codexReasoningText(item ThreadItem) string {
	parts := append([]string(nil), item.Summary...)
	if content, ok := item.Content.([]any); ok {
		for _, part := range content {
			if text, ok := part.(string); ok {
				parts = append(parts, text)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

func (r *Runtime) matchesActiveItem(threadID, turnID, itemID string) bool {
	return threadID == r.threadID && turnID == r.activeTurnID && itemID != ""
}

func (r *Runtime) persistAgentMessage(turnID string, message ThreadItem) error {
	itemID := message.ID
	delete(r.messages, itemID)
	for index, id := range r.messageOrder {
		if id == itemID {
			r.messageOrder = append(r.messageOrder[:index], r.messageOrder[index+1:]...)
			break
		}
	}
	text := message.questionText()
	if text == "" {
		return nil
	}
	prose := zotigosession.DisplayItem{
		ID: itemID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
		Content: []zotigosession.DisplayContentPart{{Type: string(protocol.ContentTypeText), Text: text}},
	}
	card := message.questionCard(turnID)
	if card == nil {
		return r.Append(prose)
	}
	prose.Turn = card.Turn
	prose.FollowupQuestionID = card.Interaction.ID
	prose.BeforeInputID = r.displayItems[itemID].beforeInputID
	card.BeforeInputID = prose.BeforeInputID
	source := sessionlog.StoredItemSource{Store: r.store}
	items, err := source.AppendItems(context.Background(), r.cfg.SessionID, []zotigosession.DisplayItem{prose, *card})
	if err != nil {
		return err
	}
	if r.writer != nil {
		for _, item := range items {
			r.writer.SendDisplayItem(item)
		}
	}
	return nil
}

func (r *Runtime) forgetTool(itemID string) {
	delete(r.toolNames, itemID)
	delete(r.toolArguments, itemID)
	delete(r.toolNativeNames, itemID)
	for index, id := range r.toolOrder {
		if id == itemID {
			r.toolOrder = append(r.toolOrder[:index], r.toolOrder[index+1:]...)
			return
		}
	}
}

func (r *Runtime) finishPendingToolsWithReason(reason string) error {
	for _, itemID := range r.toolOrder {
		name := r.toolNames[itemID]
		if name == "" {
			continue
		}
		if r.toolNativeNames[itemID] == "subAgentActivity" {
			if err := r.recordPendingSubagent(context.Background(), itemID, name); err != nil {
				return err
			}
			continue
		}
		if err := r.Append(zotigosession.DisplayItem{
			Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: &zotigosession.DisplayToolResult{
				ToolCallID: itemID, ToolName: name, ResultType: "text", Text: reason, Reason: reason, IsError: true,
			}}},
		}); err != nil {
			return err
		}
		r.dispatchPostToolUse(context.Background(), itemID, &zotigosession.DisplayToolResult{
			ToolCallID: itemID, ToolName: name, Text: reason, Reason: reason, IsError: true,
		}, "interrupted")
	}
	r.toolNames = make(map[string]string)
	r.toolArguments = make(map[string]string)
	r.toolNativeNames = make(map[string]string)
	r.toolOrder = nil
	return nil
}

// finishPendingTools records every tool still open at turn/completed. A
// command that Codex still lists is shown as running in the background; a
// command whose liveness cannot be queried is tracked as unverified; anything
// else is "exit status not received". turn/completed never implies failure.
func (r *Runtime) finishPendingTools(ctx context.Context) error {
	var list []codexBackgroundTerminal
	var listErr error
	queried := r.app != nil && r.threadID != "" && (len(r.toolOrder) > 0 || len(r.background) > 0)
	if queried {
		list, listErr = r.listBackgroundTerminals(ctx)
	}
	live := make(map[string]string, len(list))
	for _, terminal := range list {
		live[terminal.ItemID] = terminal.ProcessID
	}
	for _, itemID := range r.toolOrder {
		name := r.toolNames[itemID]
		if name == "" {
			continue
		}
		tool := codexBackgroundToolContext{
			TurnID:     r.activeTurnID,
			ToolName:   name,
			NativeName: r.toolNativeNames[itemID],
			Arguments:  r.toolArguments[itemID],
		}
		if tool.NativeName == "subAgentActivity" {
			if err := r.recordPendingSubagent(ctx, itemID, name); err != nil {
				return err
			}
			continue
		}
		if processID, alive := live[itemID]; alive {
			r.trackBackground(itemID, &backgroundCommand{state: backgroundRunning, processID: processID, tool: tool})
			if err := r.appendBackgroundRunning(itemID, name, processID); err != nil {
				return err
			}
			continue
		}
		result := exitStatusUnknownResult(itemID, name)
		if err := r.Append(zotigosession.DisplayItem{
			Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: result}},
		}); err != nil {
			return err
		}
		if listErr != nil && tool.NativeName == "commandExecution" {
			// Provisional until a later query confirms or rules it out.
			r.trackBackground(itemID, &backgroundCommand{state: backgroundUnverified, tool: tool})
			continue
		}
		r.dispatchPostToolUseWithContext(context.Background(), itemID, result, "unknown", tool)
	}
	r.toolNames = make(map[string]string)
	r.toolArguments = make(map[string]string)
	r.toolNativeNames = make(map[string]string)
	r.toolOrder = nil
	if !queried {
		return nil
	}
	// A successful snapshot also covers commands no tool call here tracked.
	return r.reconcileBackground(ctx, list, listErr)
}

// completeBackgroundCommand records the real result of a command that
// outlived its turn, using the context of the original tool call.
func (r *Runtime) completeBackgroundCommand(ctx context.Context, item ThreadItem, command *backgroundCommand) error {
	delete(r.background, item.ID)
	toolName := command.tool.ToolName
	if toolName == "" {
		toolName = "shell"
	}
	result, ok, err := codexToolResult(item, toolName)
	if err != nil {
		return err
	}
	if ok {
		cleanup, err := persistCodexToolResultMedia(context.Background(), r.store, r.cfg.SessionStoreRoot, r.cfg.SessionID, result)
		if err != nil {
			return err
		}
		if err := r.Append(zotigosession.DisplayItem{
			Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: result}},
		}); err != nil {
			cleanup()
			return err
		}
		r.dispatchPostToolUseWithContext(ctx, item.ID, result, codexToolResultStatus(item.Status, result), command.tool)
	}
	r.reportBackground(ctx)
	return nil
}

func (r *Runtime) dispatchPostToolUse(ctx context.Context, itemID string, result *zotigosession.DisplayToolResult, status string) {
	r.dispatchPostToolUseWithContext(ctx, itemID, result, status, codexBackgroundToolContext{
		TurnID:     r.activeTurnID,
		ToolName:   r.toolNames[itemID],
		NativeName: r.toolNativeNames[itemID],
		Arguments:  r.toolArguments[itemID],
	})
}

func (r *Runtime) dispatchPostToolUseWithContext(ctx context.Context, itemID string, result *zotigosession.DisplayToolResult, status string, toolCtx codexBackgroundToolContext) {
	if r == nil || r.hooks == nil || result == nil {
		return
	}
	name := result.ToolName
	if name == "" {
		name = toolCtx.ToolName
	}
	nativeName := toolCtx.NativeName
	if nativeName == "" {
		nativeName = name
	}
	event := hooks.NewEvent(hooks.PostToolUse, r.cfg.SessionID, "codex", r.cfg.WorkingDirectory)
	event.TurnID = toolCtx.TurnID
	event.Tool = &hooks.ToolPayload{
		CallID: itemID, Name: name, NativeName: nativeName,
		Input:  hooks.DecodeToolInput(toolCtx.Arguments),
		Result: hooks.NewToolResult(status, result.Text),
	}
	r.hooks.Dispatch(ctx, event)
}

func codexToolResultStatus(itemStatus string, result *zotigosession.DisplayToolResult) string {
	switch strings.ToLower(strings.TrimSpace(itemStatus)) {
	case "declined", "denied":
		return "denied"
	case "interrupted", "cancelled", "canceled":
		return "interrupted"
	case "failed":
		return "failed"
	}
	if result == nil {
		return "failed"
	}
	if result.ResultType == string(protocol.ToolResultTypeExecutionDenied) || strings.EqualFold(result.Text, "declined") {
		return "denied"
	}
	if result.IsError {
		return "failed"
	}
	return "succeeded"
}

func (r *Runtime) startTool(ctx context.Context, item ThreadItem) error {
	name, arguments, ok, err := codexToolCall(item)
	if err != nil || !ok {
		return err
	}
	r.trackDisplayItem(item.ID, "tool_progress")
	if r.toolNames == nil {
		r.toolNames = make(map[string]string)
	}
	r.toolNames[item.ID] = name
	if r.toolArguments == nil {
		r.toolArguments = make(map[string]string)
	}
	if r.toolNativeNames == nil {
		r.toolNativeNames = make(map[string]string)
	}
	r.toolArguments[item.ID] = arguments
	r.toolNativeNames[item.ID] = item.Type
	r.toolOrder = append(r.toolOrder, item.ID)
	display := zotigosession.DisplayItem{
		ID: item.ID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
		Content: []zotigosession.DisplayContentPart{{Type: "tool_call", ToolCall: &zotigosession.DisplayToolCall{
			ID: item.ID, Name: name, Arguments: arguments,
		}}},
	}
	if item.Type == "subAgentActivity" {
		appended, err := r.appendUniqueToolItem(ctx, display)
		if err != nil || !appended {
			return err
		}
	} else if err := r.Append(display); err != nil {
		return err
	}
	return r.Append(zotigosession.DisplayItem{
		Type: zotigosession.DisplayItemToolExecutionStarted,
		ToolExecution: &zotigosession.DisplayToolExecution{
			TurnID: r.activeTurnID, ToolCallID: item.ID, ToolName: name,
		},
	})
}

func codexToolCall(item ThreadItem) (string, string, bool, error) {
	name := ""
	arguments := any(nil)
	switch item.Type {
	case "commandExecution":
		name, arguments = codexCommandTool(item)
	case "fileChange":
		name, arguments = "apply_patch", map[string]any{"changes": item.Changes}
	case "mcpToolCall", "dynamicToolCall":
		name, arguments = item.Tool, item.Arguments
	case "subAgentActivity":
		if item.Tool == "" {
			return "", "", false, nil
		}
		name = item.Tool
		arguments = map[string]any{
			"description": item.AgentPath, "agent_path": item.AgentPath, "agent_thread_id": item.AgentThreadID,
			"model": item.Model, "reasoning_effort": item.ReasoningEffort,
		}
	case "collabAgentToolCall":
		name = codexCollabToolName(item.Tool)
		arguments = map[string]any{
			"description": item.Prompt, "prompt": item.Prompt, "model": item.Model,
			"reasoning_effort": item.ReasoningEffort, "receiver_thread_ids": item.ReceiverThreadIDs,
		}
	default:
		if displayActivity(item.Type) {
			call := item.activityCall()
			return call.Name, call.Arguments, true, nil
		}
		return "", "", false, nil
	}
	encoded, err := sonic.Marshal(arguments)
	return name, string(encoded), true, err
}

func codexCollabToolName(tool string) string {
	switch tool {
	case "spawnAgent":
		return "spawn_agent"
	case "sendInput":
		return "send_message"
	case "resumeAgent":
		return "resume_agent"
	case "closeAgent":
		return "close_agent"
	default:
		return tool
	}
}

func codexCommandTool(item ThreadItem) (string, any) {
	arguments := map[string]any{"command": item.Command, "cwd": item.CWD}
	if len(item.CommandActions) != 1 {
		return "shell", arguments
	}
	action := item.CommandActions[0]
	switch action.Type {
	case "read":
		arguments["path"] = action.Path
		return "read_file", arguments
	case "listFiles":
		arguments["path"] = action.Path
		return "glob", arguments
	case "search":
		arguments["path"] = action.Path
		arguments["query"] = action.Query
		return "grep", arguments
	default:
		return "shell", arguments
	}
}

func codexToolResult(item ThreadItem, name string) (*zotigosession.DisplayToolResult, bool, error) {
	if name == "" {
		name, _, _, _ = codexToolCall(item)
	}
	if name == "" {
		return nil, false, nil
	}
	result := &zotigosession.DisplayToolResult{ToolCallID: item.ID, ToolName: name, ResultType: "text"}
	switch item.Type {
	case "commandExecution":
		if item.AggregatedOutput != nil {
			result.Text = *item.AggregatedOutput
		}
		result.JSON = map[string]any{"exit_code": item.ExitCode, "duration_ms": item.DurationMS, "status": item.Status}
		result.IsError = codexFailedStatus(item.Status) || item.ExitCode != nil && *item.ExitCode != 0
	case "fileChange":
		result.JSON = map[string]any{"changes": item.Changes, "status": item.Status}
		result.Text = item.Status
		result.IsError = strings.EqualFold(item.Status, "failed") || strings.EqualFold(item.Status, "declined")
	case "mcpToolCall":
		content, err := codexMCPToolResultContent(item.Result)
		result.Content = content
		if len(result.Content) > 0 {
			result.JSON = codexMCPResultWithoutContent(item.Result)
		} else {
			result.JSON = item.Result
		}
		if err != nil {
			result.Reason = err.Error()
		}
		result.IsError = codexFailedStatus(item.Status)
		if item.Error != nil {
			result.Text = item.Error.Message
			result.Reason = item.Error.Message
			result.IsError = true
		}
	case "dynamicToolCall":
		result.Content = codexDynamicToolResultContent(item.ContentItems)
		if len(result.Content) == 0 {
			result.JSON = item.ContentItems
		}
		result.IsError = codexFailedStatus(item.Status) || item.Success != nil && !*item.Success
	case "subAgentActivity":
		if item.Status == "inProgress" {
			return nil, false, nil
		}
		result.JSON = map[string]any{"agent_thread_id": item.AgentThreadID, "agent_path": item.AgentPath, "status": item.Status}
		result.IsError = item.Status == "interrupted"
	case "collabAgentToolCall":
		result.JSON = map[string]any{"receiver_thread_ids": item.ReceiverThreadIDs, "agents_states": item.AgentsStates, "status": item.Status}
		result.IsError = codexFailedStatus(item.Status)
	default:
		if displayActivity(item.Type) {
			return item.activityResult(), true, nil
		}
		return nil, false, nil
	}
	return result, true, nil
}

func codexFailedStatus(status string) bool {
	return strings.EqualFold(status, "failed") || strings.EqualFold(status, "declined")
}
