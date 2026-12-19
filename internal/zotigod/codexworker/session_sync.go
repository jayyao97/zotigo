package codexworker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/jayyao97/zotigo/core/protocol"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

var ErrHistoryAPIUnsupported = errors.New("codex history API is unsupported")

type ThreadSnapshot struct {
	Thread Thread `json:"thread"`
}

type Thread struct {
	ID        string `json:"id"`
	UpdatedAt int64  `json:"updatedAt"`
	Turns     []Turn `json:"turns"`
}

type TurnList struct {
	Data       []Turn  `json:"data"`
	NextCursor *string `json:"nextCursor"`
}

type ThreadItemEntry struct {
	TurnID string     `json:"turnId"`
	Item   ThreadItem `json:"item"`
}

type ThreadItemList struct {
	Data       []ThreadItemEntry `json:"data"`
	NextCursor *string           `json:"nextCursor"`
}

type ThreadList struct {
	Data       []Thread `json:"data"`
	NextCursor *string  `json:"nextCursor"`
}

type Turn struct {
	ID          string       `json:"id"`
	Status      string       `json:"status"`
	StartedAt   *int64       `json:"startedAt"`
	CompletedAt *int64       `json:"completedAt"`
	DurationMS  *int64       `json:"durationMs"`
	Error       *TurnError   `json:"error"`
	Items       []ThreadItem `json:"items"`
	ItemsView   string       `json:"itemsView,omitempty"`
}

type TurnError struct {
	Message string `json:"message"`
}

type codexUserInput struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
	Path string `json:"path,omitempty"`
}

func ReadThreadHistory(ctx context.Context, rpc codexapp.RPC, threadID string) ([]Turn, error) {
	turns, err := listCodexThreadTurns(ctx, rpc, threadID, "notLoaded")
	if err != nil {
		return nil, err
	}
	turnByID := make(map[string]*Turn, len(turns))
	for index := range turns {
		turnByID[turns[index].ID] = &turns[index]
		turns[index].Items = nil
	}
	var cursor string
	for {
		params := map[string]any{"threadId": threadID, "limit": 100, "sortDirection": "asc"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var response ThreadItemList
		if err := rpc.Call(ctx, "thread/items/list", params, &response); err != nil {
			if isCodexMethodUnsupported(err) {
				return listCodexThreadTurns(ctx, rpc, threadID, "full")
			}
			return nil, fmt.Errorf("list Codex thread items: %w", err)
		}
		for _, entry := range response.Data {
			turn := turnByID[entry.TurnID]
			if turn == nil {
				return nil, fmt.Errorf("codex item %q references unknown turn %q", entry.Item.ID, entry.TurnID)
			}
			turn.Items = append(turn.Items, entry.Item)
		}
		if response.NextCursor == nil || *response.NextCursor == "" {
			return turns, nil
		}
		cursor = *response.NextCursor
	}
}

func listCodexThreadTurns(ctx context.Context, rpc codexapp.RPC, threadID string, itemsView string) ([]Turn, error) {
	turns := make([]Turn, 0)
	var cursor string
	for {
		params := map[string]any{"threadId": threadID, "limit": 100, "sortDirection": "asc", "itemsView": itemsView}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var response TurnList
		if err := rpc.Call(ctx, "thread/turns/list", params, &response); err != nil {
			if isCodexMethodUnsupported(err) {
				return nil, fmt.Errorf("%w: thread/turns/list", ErrHistoryAPIUnsupported)
			}
			return nil, fmt.Errorf("list Codex thread turns: %w", err)
		}
		turns = append(turns, response.Data...)
		if response.NextCursor == nil || *response.NextCursor == "" {
			return turns, nil
		}
		cursor = *response.NextCursor
	}
}

func isCodexMethodUnsupported(err error) bool {
	var rpcErr *codexapp.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32601
}

func ListThreadActivity(ctx context.Context, rpc codexapp.RPC, candidates []zotigosession.Metadata) (map[string]time.Time, error) {
	wanted := make(map[string]bool, len(candidates))
	for _, meta := range candidates {
		wanted[meta.ConversationID] = true
	}
	activity := make(map[string]time.Time, len(candidates))
	for _, archived := range []bool{false, true} {
		var cursor string
		for {
			params := map[string]any{
				"limit": 100, "sortKey": "updated_at", "sortDirection": "desc", "archived": archived,
			}
			if cursor != "" {
				params["cursor"] = cursor
			}
			var response ThreadList
			if err := rpc.Call(ctx, "thread/list", params, &response); err != nil {
				return nil, fmt.Errorf("list Codex thread activity: %w", err)
			}
			for _, thread := range response.Data {
				if wanted[thread.ID] && thread.UpdatedAt > 0 {
					activity[thread.ID] = time.Unix(thread.UpdatedAt, 0).UTC()
				}
			}
			if len(activity) == len(wanted) {
				return activity, nil
			}
			if response.NextCursor == nil || *response.NextCursor == "" {
				break
			}
			cursor = *response.NextCursor
		}
	}
	return activity, nil
}

type codexDisplayIndex struct {
	itemIDs              map[string]bool
	toolResults          map[string]bool // false for provisional results, true for final results
	startedTurns         map[string]bool
	finishedTurns        map[string]codexTerminalState
	localUserKeysByTurn  map[string]map[string]bool
	pendingLocalUserKeys []string
}

type codexTerminalState struct {
	metering    *zotigosession.DisplayTurn
	itemType    zotigosession.DisplayItemType
	status      string
	durationMS  int64
	errorText   string
	completedAt time.Time
}

type codexSyncBuffer struct {
	source           sessionlog.ItemSource
	expectedSequence uint64
	pending          []zotigosession.DisplayItem
	cleanups         []func()
}

func (b *codexSyncBuffer) LoadItems(ctx context.Context, sessionID string) ([]zotigosession.DisplayItem, bool, error) {
	items, exists, err := b.source.LoadItems(ctx, sessionID)
	return append(items, b.pending...), exists, err
}

func (b *codexSyncBuffer) AppendItem(_ context.Context, _ string, item zotigosession.DisplayItem) (zotigosession.DisplayItem, error) {
	b.pending = append(b.pending, item)
	return item, nil
}

func (b *codexSyncBuffer) AppendItemIf(ctx context.Context, sessionID string, item zotigosession.DisplayItem, condition func([]zotigosession.DisplayItem) error) (zotigosession.DisplayItem, error) {
	items, _, err := b.LoadItems(ctx, sessionID)
	if err != nil {
		return zotigosession.DisplayItem{}, err
	}
	if condition != nil {
		if err := condition(items); err != nil {
			return zotigosession.DisplayItem{}, err
		}
	}
	return b.AppendItem(ctx, sessionID, item)
}

func (b *codexSyncBuffer) commit(ctx context.Context, sessionID string) error {
	batch, ok := b.source.(sessionlog.BatchItemSource)
	if !ok {
		b.cleanup()
		return errors.New("codex history sync requires atomic display append")
	}
	stored, err := batch.AppendItemsAfter(ctx, sessionID, b.expectedSequence, b.pending)
	if err != nil {
		b.cleanup()
		return fmt.Errorf("append complete Codex turn: %w", err)
	}
	if len(stored) > 0 {
		b.expectedSequence = stored[len(stored)-1].Sequence
	}
	b.cleanups = nil
	return nil
}

func (b *codexSyncBuffer) cleanup() {
	for index := len(b.cleanups) - 1; index >= 0; index-- {
		b.cleanups[index]()
	}
	b.cleanups = nil
}

func (s codexTerminalState) matches(desired codexTerminalState) bool {
	if s.itemType != desired.itemType || s.status != desired.status || s.durationMS != desired.durationMS || s.errorText != desired.errorText {
		return false
	}
	return desired.completedAt.IsZero() || s.completedAt.Unix() == desired.completedAt.Unix()
}

func SyncCompletedTurns(ctx context.Context, items sessionlog.ItemSource, sessionID string, historyUpdatedAt time.Time, turns []Turn) error {
	existing, _, err := items.LoadItems(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("load display items: %w", err)
	}
	seen := indexCodexDisplayItems(existing)
	associatePendingCodexUsers(&seen, turns)
	expectedSequence := uint64(0)
	if len(existing) > 0 {
		expectedSequence = existing[len(existing)-1].Sequence
	}
	for _, turn := range turns {
		if turn.Status == "inProgress" {
			continue
		}
		buffer := &codexSyncBuffer{source: items, expectedSequence: expectedSequence}
		createdAt := codexUnixTime(turn.StartedAt)
		completedAt := codexUnixTime(turn.CompletedAt)
		if createdAt.IsZero() {
			createdAt = completedAt
		}
		if createdAt.IsZero() {
			// Older threads can omit turn timestamps. Keep imported dialogue
			// anchored to the history rather than the local time of import.
			createdAt = historyUpdatedAt
		}
		if completedAt.IsZero() {
			completedAt = createdAt
		}
		if !seen.startedTurns[turn.ID] {
			if err := appendSyncedCodexItem(ctx, buffer, sessionID, zotigosession.DisplayItem{
				ID: "codex-turn-started-" + turn.ID, Type: zotigosession.DisplayItemTurnStarted,
				Turn: &zotigosession.DisplayTurn{ID: turn.ID, Status: "in_progress"}, CreatedAt: createdAt,
			}); err != nil {
				return err
			}
			seen.startedTurns[turn.ID] = true
		}
		var calls subagentCalls
		for _, item := range turn.Items {
			if item.Type == "subAgentActivity" {
				var ok bool
				item, ok = calls.observe(item)
				if !ok {
					continue
				}
			}
			if displayActivity(item.Type) {
				item = snapshotActivity(item, turn.Status)
			}
			if err := syncCompletedCodexItem(ctx, buffer, sessionID, turn.ID, createdAt, item, &seen); err != nil {
				buffer.cleanup()
				return err
			}
		}
		// Close incomplete child calls before the turn boundary, in call order.
		// The UI can then attach a later correction to the original call.
		if len(calls.active) > 0 {
			for _, event := range turn.Items {
				call, pending := calls.active[event.AgentThreadID]
				if !pending || call.ID != event.ID {
					continue
				}
				if _, recorded := seen.toolResults[call.ID]; recorded {
					continue
				}
				if err := appendSyncedCodexItem(ctx, buffer, sessionID, zotigosession.DisplayItem{
					ID: "codex-tool-pending-" + call.ID, Type: zotigosession.DisplayItemAssistantMessage,
					Role: string(protocol.RoleAssistant), Turn: &zotigosession.DisplayTurn{ID: turn.ID}, CreatedAt: completedAt,
					Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: exitStatusUnknownResult(call.ID, call.Tool)}},
				}); err != nil {
					buffer.cleanup()
					return err
				}
				seen.toolResults[call.ID] = false
			}
		}
		itemType := zotigosession.DisplayItemTurnCompleted
		switch strings.ToLower(turn.Status) {
		case "failed":
			itemType = zotigosession.DisplayItemTurnFailed
		case "interrupted":
			itemType = zotigosession.DisplayItemTurnInterrupted
		}
		duration := int64(0)
		if turn.DurationMS != nil {
			duration = *turn.DurationMS
		}
		errorText := ""
		if turn.Error != nil {
			errorText = turn.Error.Message
		}
		desiredTerminal := codexTerminalState{
			itemType: itemType, status: strings.ToLower(turn.Status), durationMS: duration,
			errorText: errorText,
		}
		previous := seen.finishedTurns[turn.ID]
		desiredTerminal.completedAt = codexUnixTime(turn.CompletedAt)
		// Daily usage queries filter by time before deduplicating turn IDs.
		// Keep corrections in the original billing window, even across midnight.
		if sessionID == workerbase.MainSessionID && !previous.completedAt.IsZero() && previous.metering != nil && (previous.metering.Runtime != nil || previous.metering.Usage != nil) {
			completedAt = previous.completedAt
			desiredTerminal.completedAt = completedAt
		}
		if !previous.matches(desiredTerminal) {
			terminalID := "codex-turn-finished-" + turn.ID
			if previous.itemType != "" {
				terminalID += "-" + strings.ToLower(turn.Status)
			}
			// Codex updates status and timing, but does not send the local
			// worker's usage, first-text latency or runtime selection.
			terminal := zotigosession.DisplayTurn{ID: turn.ID, Status: desiredTerminal.status, DurationMS: duration}
			if prior := previous.metering; prior != nil {
				terminal.Runtime, terminal.FirstTextMS, terminal.Usage = prior.Runtime, prior.FirstTextMS, prior.Usage
				terminal.ChildUsage, terminal.Generations = prior.ChildUsage, prior.Generations
			}
			desiredTerminal.metering = &terminal
			desiredTerminal.completedAt = completedAt
			if err := appendSyncedCodexItem(ctx, buffer, sessionID, zotigosession.DisplayItem{
				ID: terminalID, Type: itemType, Error: errorText,
				Turn:      &terminal,
				CreatedAt: completedAt,
			}); err != nil {
				buffer.cleanup()
				return err
			}
			seen.finishedTurns[turn.ID] = desiredTerminal
		}
		if err := buffer.commit(ctx, sessionID); err != nil {
			return err
		}
		expectedSequence = buffer.expectedSequence
	}
	return nil
}

func indexCodexDisplayItems(items []zotigosession.DisplayItem) codexDisplayIndex {
	index := codexDisplayIndex{
		itemIDs: make(map[string]bool), toolResults: make(map[string]bool),
		startedTurns: make(map[string]bool), finishedTurns: make(map[string]codexTerminalState),
		localUserKeysByTurn: make(map[string]map[string]bool),
	}
	pendingLocalUserKeys := make([]string, 0)
	for itemIndex, item := range items {
		index.itemIDs[item.ID] = true
		if item.Type == zotigosession.DisplayItemUserMessage && item.Turn == nil {
			if key := codexUserContentKey(item.Content); key != "" {
				pendingLocalUserKeys = append(pendingLocalUserKeys, key)
			}
		}
		if item.Turn != nil {
			if item.Type == zotigosession.DisplayItemUserMessage || item.Type == zotigosession.DisplayItemSteeringMessage {
				index.addLocalUserKey(item.Turn.ID, codexUserContentKey(item.Content))
			}
			switch item.Type {
			case zotigosession.DisplayItemTurnStarted:
				index.startedTurns[item.Turn.ID] = true
				if item.Turn.Runtime != nil {
					index.finishedTurns[item.Turn.ID] = codexTerminalState{metering: item.Turn}
				}
				if itemIndex > 0 && len(pendingLocalUserKeys) > 0 {
					index.addLocalUserKey(item.Turn.ID, pendingLocalUserKeys[0])
					pendingLocalUserKeys = pendingLocalUserKeys[1:]
				}
			case zotigosession.DisplayItemTurnCompleted, zotigosession.DisplayItemTurnFailed, zotigosession.DisplayItemTurnInterrupted:
				index.finishedTurns[item.Turn.ID] = codexTerminalState{metering: item.Turn,
					itemType: item.Type, status: item.Turn.Status, durationMS: item.Turn.DurationMS,
					errorText: item.Error, completedAt: item.CreatedAt,
				}
			}
		}
		// Child runtimes can issue the same tool call IDs as the parent.
		if item.Subagent != nil {
			continue
		}
		for _, part := range item.Content {
			if result := part.ToolResult; result != nil && !index.toolResults[result.ToolCallID] {
				index.toolResults[result.ToolCallID] = !provisionalToolResult(result)
			}
		}
	}
	index.pendingLocalUserKeys = pendingLocalUserKeys
	return index
}

func associatePendingCodexUsers(index *codexDisplayIndex, turns []Turn) {
	usedTurns := make(map[string]bool)
	for pendingIndex := len(index.pendingLocalUserKeys) - 1; pendingIndex >= 0; pendingIndex-- {
		key := index.pendingLocalUserKeys[pendingIndex]
		for turnIndex := len(turns) - 1; turnIndex >= 0; turnIndex-- {
			turn := turns[turnIndex]
			if usedTurns[turn.ID] {
				continue
			}
			matched := false
			for _, item := range turn.Items {
				if item.Type != "userMessage" {
					continue
				}
				content, err := codexUserMessageContent(item.Content)
				if err == nil && codexUserContentKey(content) == key {
					matched = true
					break
				}
			}
			if matched {
				index.addLocalUserKey(turn.ID, key)
				usedTurns[turn.ID] = true
				break
			}
		}
	}
}

func (i *codexDisplayIndex) addLocalUserKey(turnID string, key string) {
	if turnID == "" || key == "" {
		return
	}
	if i.localUserKeysByTurn[turnID] == nil {
		i.localUserKeysByTurn[turnID] = make(map[string]bool)
	}
	i.localUserKeysByTurn[turnID][key] = true
}

func syncCompletedCodexItem(ctx context.Context, items sessionlog.ItemSource, sessionID string, turnID string, createdAt time.Time, item ThreadItem, seen *codexDisplayIndex) error {
	if item.ID == "" {
		return nil
	}
	switch item.Type {
	case "userMessage":
		if seen.itemIDs[item.ID] {
			return nil
		}
		if item.ClientID != nil && *item.ClientID != "" && seen.itemIDs[*item.ClientID] {
			seen.itemIDs[item.ID] = true
			return nil
		}
		content, err := codexUserMessageContent(item.Content)
		if err != nil {
			return err
		}
		if key := codexUserContentKey(content); key != "" && seen.localUserKeysByTurn[turnID][key] {
			seen.itemIDs[item.ID] = true
			return nil
		}
		return appendIndexedCodexItem(ctx, items, sessionID, zotigosession.DisplayItem{
			ID: item.ID, Type: zotigosession.DisplayItemUserMessage, Role: string(protocol.RoleUser),
			Content: content, Turn: &zotigosession.DisplayTurn{ID: turnID}, CreatedAt: createdAt,
		}, seen)
	case "agentMessage":
		item.Text = item.questionText()
		if seen.itemIDs[item.ID] || item.Text == "" {
			return nil
		}
		var questionID string
		if card := item.questionCard(turnID); card != nil {
			// Keep completed questions searchable without recreating an input card.
			questionID = card.Interaction.ID
		}
		return appendIndexedCodexItem(ctx, items, sessionID, zotigosession.DisplayItem{
			ID: item.ID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			FollowupQuestionID: questionID,
			Content:            []zotigosession.DisplayContentPart{{Type: string(protocol.ContentTypeText), Text: item.Text}},
			Turn:               &zotigosession.DisplayTurn{ID: turnID},
			CreatedAt:          createdAt,
		}, seen)
	case "reasoning":
		text := codexReasoningText(item)
		if seen.itemIDs[item.ID] || text == "" {
			return nil
		}
		return appendIndexedCodexItem(ctx, items, sessionID, zotigosession.DisplayItem{
			ID: item.ID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			Content:   []zotigosession.DisplayContentPart{{Type: string(protocol.ContentTypeReasoning), Text: text}},
			Turn:      &zotigosession.DisplayTurn{ID: turnID},
			CreatedAt: createdAt,
		}, seen)
	case "imageGeneration":
		if seen.itemIDs[item.ID] {
			return nil
		}
		if !codexImageGenerationCompleted(item) {
			seen.itemIDs[item.ID] = true
			return nil
		}
		store := codexSessionStoreFromItems(items)
		if store == nil {
			return errors.New("codex image sync requires a session store")
		}
		displayItem, cleanup, err := codexGeneratedImageDisplayItem(ctx, store, codexSessionStoreRoot(store), sessionID, turnID, item, createdAt)
		if err != nil {
			if errors.Is(err, errCodexImageUnavailable) {
				return appendIndexedCodexItem(ctx, items, sessionID, codexUnavailableImageDisplayItem(item.ID, turnID, createdAt), seen)
			}
			return err
		}
		if err := appendIndexedCodexItem(ctx, items, sessionID, displayItem, seen); err != nil {
			cleanup()
			return err
		}
		if buffer, ok := items.(*codexSyncBuffer); ok {
			buffer.cleanups = append(buffer.cleanups, cleanup)
		}
		return nil
	case "contextCompaction":
		if seen.itemIDs[item.ID] {
			return nil
		}
		return appendIndexedCodexItem(ctx, items, sessionID, zotigosession.DisplayItem{
			ID: item.ID, Type: zotigosession.DisplayItemContextCompacted,
			Turn: &zotigosession.DisplayTurn{ID: turnID}, CreatedAt: createdAt,
		}, seen)
	default:
		return syncCompletedCodexTool(ctx, items, sessionID, turnID, createdAt, item, seen)
	}
}

func codexUserContentKey(content []zotigosession.DisplayContentPart) string {
	parts := make([]string, 0, len(content))
	for _, part := range content {
		switch part.Type {
		case string(protocol.ContentTypeText):
			parts = append(parts, "text\x00"+part.Text)
		case string(protocol.ContentTypeImage):
			if part.Image == nil {
				return ""
			}
			identity := part.Image.FileID
			if identity == "" {
				identity = part.Image.URL
				if query := strings.IndexByte(identity, '?'); query >= 0 {
					identity = identity[:query]
				}
				if slash := strings.LastIndexAny(identity, `/\\`); slash >= 0 {
					identity = identity[slash+1:]
				}
			}
			if identity == "" {
				return ""
			}
			parts = append(parts, "image\x00"+identity)
		default:
			return ""
		}
	}
	return strings.Join(parts, "\x1e")
}

func syncCompletedCodexTool(ctx context.Context, items sessionlog.ItemSource, sessionID string, turnID string, createdAt time.Time, item ThreadItem, seen *codexDisplayIndex) error {
	name, arguments, ok, err := codexToolCall(item)
	if err != nil || !ok {
		return err
	}
	if !seen.itemIDs[item.ID] {
		if err := appendIndexedCodexItem(ctx, items, sessionID, zotigosession.DisplayItem{
			ID: item.ID, Type: zotigosession.DisplayItemAssistantMessage, Role: string(protocol.RoleAssistant),
			Content: []zotigosession.DisplayContentPart{{Type: "tool_call", ToolCall: &zotigosession.DisplayToolCall{
				ID: item.ID, Name: name, Arguments: arguments, CodexActivity: displayActivity(item.Type),
			}}}, Turn: &zotigosession.DisplayTurn{ID: turnID}, CreatedAt: createdAt,
		}, seen); err != nil {
			return err
		}
	}
	if seen.toolResults[item.ID] {
		return nil
	}
	result, ok, err := codexToolResult(item, name)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	resultID := "codex-tool-result-" + item.ID
	provisional := provisionalToolResult(result)
	if provisional {
		if _, recorded := seen.toolResults[item.ID]; recorded {
			return nil
		}
		resultID = "codex-tool-pending-" + item.ID
	}
	cleanup := func() {}
	if store := codexSessionStoreFromItems(items); store != nil {
		cleanup, err = persistCodexToolResultMedia(ctx, store, codexSessionStoreRoot(store), sessionID, result)
		if err != nil {
			return err
		}
	}
	if err := appendSyncedCodexItem(ctx, items, sessionID, zotigosession.DisplayItem{
		ID: resultID, Type: zotigosession.DisplayItemAssistantMessage,
		Role: string(protocol.RoleAssistant), Content: []zotigosession.DisplayContentPart{{Type: "tool_result", ToolResult: result}},
		Turn: &zotigosession.DisplayTurn{ID: turnID}, CreatedAt: createdAt,
	}); err != nil {
		cleanup()
		return err
	}
	if buffer, ok := items.(*codexSyncBuffer); ok {
		buffer.cleanups = append(buffer.cleanups, cleanup)
	}
	seen.toolResults[item.ID] = !provisional
	return nil
}

func codexUserMessageContent(value any) ([]zotigosession.DisplayContentPart, error) {
	encoded, err := sonic.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode Codex user message: %w", err)
	}
	var inputs []codexUserInput
	if err := sonic.Unmarshal(encoded, &inputs); err != nil {
		return nil, fmt.Errorf("decode Codex user message: %w", err)
	}
	content := make([]zotigosession.DisplayContentPart, 0, len(inputs))
	for _, input := range inputs {
		switch input.Type {
		case "text":
			content = append(content, zotigosession.DisplayContentPart{Type: string(protocol.ContentTypeText), Text: input.Text})
		case "image", "localImage":
			url := input.URL
			if url == "" {
				url = input.Path
			}
			content = append(content, zotigosession.DisplayContentPart{
				Type: string(protocol.ContentTypeImage), Image: &zotigosession.DisplayMediaPart{URL: url},
			})
		}
	}
	return content, nil
}

func appendIndexedCodexItem(ctx context.Context, items sessionlog.ItemSource, sessionID string, item zotigosession.DisplayItem, seen *codexDisplayIndex) error {
	if err := appendSyncedCodexItem(ctx, items, sessionID, item); err != nil {
		return err
	}
	seen.itemIDs[item.ID] = true
	return nil
}

func appendSyncedCodexItem(ctx context.Context, items sessionlog.ItemSource, sessionID string, item zotigosession.DisplayItem) error {
	if _, err := items.AppendItem(ctx, sessionID, item); err != nil {
		return fmt.Errorf("append Codex display item: %w", err)
	}
	return nil
}

func codexUnixTime(value *int64) time.Time {
	if value == nil || *value <= 0 {
		return time.Time{}
	}
	return time.Unix(*value, 0).UTC()
}
