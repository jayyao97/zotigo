package codexworker

import (
	"context"
	"errors"

	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

// The worker and history sync both append to the same log. Keep a cursor
// and only index newly persisted rows. Never hold the append lock while
// decoding a long session, and never advance past an uncommitted write.
type toolLogIndex struct {
	offset   int64
	sequence uint64
	calls    map[string]bool
	results  map[string]bool // false denotes a provisional result
}

func (idx *toolLogIndex) add(items []zotigosession.DisplayItem) {
	if idx.calls == nil {
		idx.calls = make(map[string]bool)
		idx.results = make(map[string]bool)
	}
	for _, item := range items {
		idx.sequence = item.Sequence
		if item.Subagent != nil {
			continue
		}
		for _, part := range item.Content {
			if part.ToolCall != nil {
				idx.calls[item.ID] = true
			}
			if result := part.ToolResult; result != nil && !idx.results[result.ToolCallID] {
				idx.results[result.ToolCallID] = !provisionalToolResult(result)
			}
		}
	}
}

func (idx *toolLogIndex) contains(item zotigosession.DisplayItem) bool {
	result := item.Content[0].ToolResult
	if result == nil {
		return idx.calls[item.ID]
	}
	final, exists := idx.results[result.ToolCallID]
	return exists && (final || provisionalToolResult(result))
}

func (r *Runtime) appendUniqueToolItem(ctx context.Context, item zotigosession.DisplayItem) (bool, error) {
	source := sessionlog.StoredItemSource{Store: r.store}
	idx := &r.toolLog
	const pageSize = 256
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		rows, _, next, err := source.LoadItemsFromOffset(ctx, r.cfg.SessionID, idx.offset, pageSize)
		if err != nil {
			return false, err
		}
		idx.add(rows)
		advanced := next > idx.offset
		idx.offset = next
		if advanced && len(rows) == pageSize {
			continue
		}
		if idx.contains(item) {
			return false, nil
		}
		stored, err := source.AppendItemsAfter(ctx, r.cfg.SessionID, idx.sequence, []zotigosession.DisplayItem{item})
		if errors.Is(err, zotigosession.ErrDisplayLogChanged) {
			continue
		}
		if err != nil {
			return false, err
		}
		if r.writer != nil {
			r.writer.SendDisplayItem(stored[0])
		}
		return true, nil
	}
}

func provisionalToolResult(result *zotigosession.DisplayToolResult) bool {
	fields, _ := result.JSON.(map[string]any)
	return fields["status"] == "exit_status_unknown" && (result.Metadata["codex_activity"] == true || result.ToolName == "spawn_agent" || result.ToolName == "send_message")
}
