package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ConversationTracking is a passive observation, never a worker or a watch.
type ConversationTracking struct {
	Session string `json:"session"`
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
	Through uint64 `json:"through"`
}

// Ordinary tasks have their own receipts. A conversation task is visible only
// while its source is still eligible for Main Agent context.
const visibleConversation = `(m.id NOT GLOB 'task_chat_*' OR EXISTS (
 SELECT 1 FROM sessions s ` + contextJoins + ` WHERE s.id=json_extract(m.payload,'$.conversation.session') AND ` + contextEligible + `))`

const conversationPriority = `CASE json_extract(m.payload,'$.conversation.status')
 WHEN 'progress' THEN 3 WHEN 'resolved' THEN 2 ELSE 4 END`

type ConversationTaskQuery struct {
	Session, Task              string
	Since, Until               time.Time
	ActiveOnly, UnresolvedOnly bool
	Limit                      int
}

// ConversationTasks returns current revisions. A date filter matches any
// revision, as on the dispatch board. Scope model suggestions to one session.
func (s *Store) ConversationTasks(ctx context.Context, mainID string, q ConversationTaskQuery) ([]MainTask, error) {
	query := `SELECT m.payload FROM main_tasks m WHERE m.session_id=? AND m.id GLOB 'task_chat_*'
 AND NOT EXISTS (SELECT 1 FROM main_tasks n WHERE n.session_id=m.session_id AND n.id=m.id AND n.version>m.version)
 AND ` + visibleConversation
	args := []any{mainID}
	if q.Task != "" {
		query += " AND m.id=?"
		args = append(args, q.Task)
	}
	if !q.Since.IsZero() {
		query += ` AND EXISTS (SELECT 1 FROM main_tasks v WHERE v.session_id=m.session_id AND v.id=m.id
 AND substr(json_extract(v.payload,'$.created_at'),1,19)>=? AND substr(json_extract(v.payload,'$.created_at'),1,19)<?)`
		const layout = "2006-01-02T15:04:05"
		args = append(args, q.Since.UTC().Format(layout), q.Until.UTC().Format(layout))
	}
	if q.ActiveOnly || q.UnresolvedOnly {
		query += ` AND json_extract(m.payload,'$.state')='active'`
	}
	if q.UnresolvedOnly {
		query += ` AND json_extract(m.payload,'$.conversation.status')<>'resolved'`
	}
	if q.Session != "" {
		query += ` AND json_extract(m.payload,'$.conversation.session')=?`
		args = append(args, q.Session)
	}
	if q.Limit > 0 {
		query += ` ORDER BY (json_extract(m.payload,'$.state')='active' AND json_extract(m.payload,'$.conversation.status')<>'resolved') DESC,
 json_extract(m.payload,'$.created_at') DESC,m.id LIMIT ?`
		args = append(args, q.Limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tasks []MainTask
	for rows.Next() {
		var raw string
		var t MainTask
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &t); err != nil {
			return nil, err
		}
		if t.Conversation != nil {
			tasks = append(tasks, t)
		}
	}
	return tasks, rows.Err()
}

// Don't compete with the existing execution/follow-up reviewer. Recheck at
// publication as a dispatch may have been registered during inference.
const dispatchOwnsTurn = `SELECT EXISTS(
 SELECT 1 FROM triggers tr LEFT JOIN main_tasks m ON m.session_id=tr.session_id
 AND m.id=json_extract(tr.payload,'$.review.task_id') AND m.version=json_extract(tr.payload,'$.review.version')
 WHERE tr.session_id=?1 AND tr.kind='session_watch' AND json_extract(tr.payload,'$.watch_session_id')=?2
 AND ((tr.state='pending' AND tr.expires_at>unixepoch()) OR json_extract(tr.payload,'$.review.target_turn')=?3
 OR json_extract(tr.payload,'$.review.followup.turn_id')=?3
 OR (tr.state='fired' AND json_extract(m.payload,'$.state')='active'
 AND NOT EXISTS (SELECT 1 FROM main_tasks n WHERE n.session_id=m.session_id AND n.id=m.id AND n.version>m.version)
 AND (coalesce(json_extract(tr.payload,'$.review.state'),'') NOT IN ('recorded','reviewed')
 OR json_extract(tr.payload,'$.review.verdict') IN ('blocked','needs_user','partial','uncertain')
 OR json_extract(m.payload,'$.completion_mode')='user'))))`

func (s *Store) DispatchOwnsTurn(ctx context.Context, mainID, target, turn string) (bool, error) {
	var owned bool
	err := s.db.QueryRowContext(ctx, dispatchOwnsTurn, mainID, target, turn).Scan(&owned)
	return owned, err
}

func saveConversationTask(ctx context.Context, tx *sql.Tx, mainID string, receipt ContextReceipt, task MainTask) error {
	c := task.Conversation
	if c == nil || c.Session != receipt.SessionID || c.Through != receipt.Sequence || mainID == c.Session || task.SourceTurn == "" || !strings.HasPrefix(task.ID, "task_chat_") {
		return ErrConflict
	}
	var current, owned bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main_context_runs a
 JOIN session_read_state r ON r.session_id=a.session_id AND r.completed_sequence=a.sequence
 WHERE a.session_id=? AND a.sequence=? AND a.summary<>'' AND NOT EXISTS (
 SELECT 1 FROM display_items d WHERE d.session_id=a.session_id AND d.sequence>a.sequence AND d.dialogue=1))`, c.Session, c.Through).Scan(&current)
	if err != nil || !current {
		return err
	}
	if err = tx.QueryRowContext(ctx, dispatchOwnsTurn, mainID, c.Session, task.SourceTurn).Scan(&owned); err != nil || owned {
		return err
	}
	prior, err := latestTask(ctx, tx, mainID, task.ID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if task.Version != 1 {
			return nil
		}
	case err != nil:
		return err
	case prior.Version+1 != task.Version || prior.State != "active" || prior.Conversation == nil || prior.Conversation.Session != c.Session || prior.Conversation.Through >= c.Through:
		return nil // a manual edit or a newer observation wins
	}
	task.CreatedAt = receipt.Finished.UTC()
	return insertTask(ctx, tx, mainID, task)
}
