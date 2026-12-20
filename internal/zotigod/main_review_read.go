package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// The allowlist comes from the already filtered local turn, never from
// assistant prose or model-supplied cursors. No general history browsing.
func (h *handler) reviewReader(batch []workspace.Trigger, events []reviewEvidence) workerbase.ReviewReader {
	type key struct {
		session  string
		sequence uint64
	}
	type source struct {
		trigger workspace.Trigger
		message reviewMessage
	}
	allowed := make(map[key]source)
	for i, event := range events {
		for _, msg := range event.Messages {
			if msg.Truncated {
				allowed[key{batch[i].WatchSessionID, msg.Sequence}] = source{batch[i], msg}
			}
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var req struct {
			SessionID string `json:"session_id"`
			Sequence  uint64 `json:"message_sequence"`
			Offset    int    `json:"text_offset"`
		}
		if err := decodeSessionToolArguments(raw, &req); err != nil {
			return "", errors.New("invalid read_session arguments")
		}
		src, ok := allowed[key{req.SessionID, req.Sequence}]
		if !ok || req.Offset < 0 {
			return "", errors.New("read_session requires a truncated message from this review")
		}
		return h.readReviewMessage(ctx, src.trigger, src.message, req.Offset)
	}
}

func (h *handler) readReviewMessage(ctx context.Context, t workspace.Trigger, msg reviewMessage, offset int) (string, error) {
	unavailable := errors.New("review evidence unavailable")
	if ctx.Err() != nil || !h.mainSettings().allowsReview(t.Review.CreatedAt) {
		return "", unavailable
	}
	if _, err := h.validateTriggerTarget(ctx, t); err != nil {
		return "", unavailable
	}
	if t.Review.Version > 0 {
		task, err := h.catalog.MainTask(ctx, t.SessionID, t.Review.TaskID)
		if err != nil || !task.Current(t.Review) {
			return "", unavailable
		}
	}
	active, err := h.activeReviewSources(ctx, []workspace.Trigger{t})
	if err != nil || !visibleReview(t, active) || h.authorizeToolTarget(ctx, sessionToolCaller{SessionID: t.SessionID}, t.WatchSessionID, true) != nil {
		return "", unavailable
	}
	store := h.store.(*session.FileStore) // required by reviewEvidence
	page, _, err := store.ReadDisplayPage(ctx, t.WatchSessionID, session.DisplayPageQuery{HasAfter: true, After: msg.Sequence - 1, Limit: 1}, session.DisplayTimeWindow{})
	if err != nil || len(page.Items) != 1 {
		return "", unavailable
	}
	item := page.Items[0]
	if item.Sequence != msg.Sequence || item.ID != msg.id || item.Type != msg.kind || item.Subagent != nil || item.Command != nil && session.IsChannelRequest(item.Command.RequestContext) {
		return "", unavailable
	}
	if turn := watchInputTurn(&item); turn != "" && turn != t.Review.TargetTurn {
		return "", unavailable
	}
	row := toolHistoryItem{Sequence: item.Sequence, Type: item.Type, Timestamp: item.CreatedAt}
	if item.Type == session.DisplayItemTurnCompleted || item.Type == session.DisplayItemTurnInterrupted || item.Type == session.DisplayItemTurnFailed {
		if item.Turn == nil {
			return "", unavailable
		}
		row.Text = item.Turn.LastAgentMessage
	} else {
		row.Text = reviewMessageText(item)
	}
	if offset >= len(row.Text) || !utf8.RuneStart(row.Text[offset]) {
		return "", errors.New("invalid or unavailable text offset")
	}
	row.TextOffset, row.Text = offset, row.Text[offset:]
	if historyItemBytes(row) > toolHistoryPageBytes {
		row, err = historyTextChunk(row, toolHistoryPageBytes)
		if err != nil {
			return "", unavailable
		}
	}
	data, err := json.Marshal(row)
	return string(data), err
}
