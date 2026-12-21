package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type InboxEntry struct {
	SessionActivity
	Attention bool      `json:"attention,omitempty"`
	Finished  time.Time `json:"finished,omitzero"`
}

type InboxReport struct {
	ID      string
	Entries []InboxEntry
	Message string
	Started time.Time
}

// The cursor table is bounded by the number of sessions, not completed
// turns. Always rejoin the live source, including at claim and delivery.
// A queued or backdated message can have an earlier timestamp than the
// terminal, so check for newer dialogue by sequence as well.
const inboxSources = `
 FROM main_inbox i
 JOIN sessions s ON s.id=i.session_id
 JOIN session_read_state r ON r.session_id=i.session_id AND r.completed_sequence=i.sequence
 JOIN display_items d ON d.session_id=i.session_id AND d.sequence=i.sequence
 JOIN main_context_runs c ON c.session_id=i.session_id AND c.sequence=i.sequence` + contextJoins + `
 WHERE i.observed<i.sequence AND c.summary<>'' AND c.finished_at IS NOT NULL
 AND s.dialogue_updated_at<=d.message_at AND NOT EXISTS (
 SELECT 1 FROM display_items n WHERE n.session_id=i.session_id AND n.sequence>i.sequence AND n.dialogue=1)
 AND ` + contextEligible

// MainInbox returns only summaries published by this version. Pending
// attention takes precedence over ordinary unseen activity.
func (s *Store) MainInbox(ctx context.Context, since time.Time, limit int) ([]InboxEntry, error) {
	return s.inboxEntries(ctx, since, limit, true)
}

// A background claim only prevents a second paid decision. In particular
// invalidating one member of a batch must not hide the other updates.
func (s *Store) ForegroundInbox(ctx context.Context, since time.Time, limit int) ([]InboxEntry, error) {
	return s.inboxEntries(ctx, since, limit, false)
}

func (s *Store) inboxEntries(ctx context.Context, since time.Time, limit int, unclaimed bool) ([]InboxEntry, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.session_id,coalesce(p.name,''),coalesce(w.title,''),coalesce(o.title,''),
 i.sequence,d.message_at,c.summary,i.attention,c.finished_at`+inboxSources+`
 AND (NOT ? OR i.claimed<i.sequence) AND d.message_at>=?
 ORDER BY i.attention DESC,c.finished_at,i.session_id LIMIT ?`, unclaimed, since.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var entries []InboxEntry
	for rows.Next() {
		var entry InboxEntry
		var ended, finished int64
		if err = rows.Scan(&entry.ID, &entry.Project, &entry.Workspace, &entry.Title, &entry.Sequence, &ended, &entry.Summary, &entry.Attention, &finished); err != nil {
			return nil, err
		}
		entry.Ended = time.Unix(0, ended).UTC()
		entry.Finished = time.Unix(0, finished).UTC()
		entry.Summarized = entry.Sequence
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// ObserveMainInbox also accepts cursors for which no summary is ready yet.
// Later completion or an older foreground acknowledgement cannot revive them.
func (s *Store) ObserveMainInbox(ctx context.Context, cursors map[string]uint64) error {
	if len(cursors) == 0 {
		return nil
	}
	data, err := json.Marshal(cursors)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO main_inbox(session_id,observed)
 SELECT key,value FROM json_each(?) WHERE value>0
 ON CONFLICT(session_id) DO UPDATE SET observed=excluded.observed WHERE excluded.observed>main_inbox.observed`, string(data))
	return err
}

// Only keep identifiers in a batch. Summaries belong to their source and
// must disappear when it is deleted.
func inboxCursors(entries []InboxEntry) (string, error) {
	type cursor struct {
		ID       string `json:"session"`
		Sequence uint64 `json:"through"`
	}
	cursors := make([]cursor, len(entries))
	for i, entry := range entries {
		cursors[i] = cursor{entry.ID, entry.Sequence}
	}
	raw, err := json.Marshal(cursors)
	return string(raw), err
}

const inboxMembership = ` AND (i.session_id,i.sequence) IN (
 SELECT json_extract(value,'$.session'),json_extract(value,'$.through') FROM json_each(?))`

func inboxCurrent(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, cursors string) (bool, error) {
	var current bool
	err := db.QueryRowContext(ctx, `SELECT count(*)>0 AND count(*)=json_array_length(?1)`+inboxSources+
		` AND i.attention=1`+inboxMembership, cursors, cursors).Scan(&current)
	return current, err
}

// InboxCurrent remains true for claimed sources, but fails closed if any
// member changed, became unavailable or was seen in the foreground.
func (s *Store) InboxCurrent(ctx context.Context, entries []InboxEntry) (bool, error) {
	cursors, err := inboxCursors(entries)
	if err != nil {
		return false, err
	}
	return inboxCurrent(ctx, s.db, cursors)
}

// ClaimInbox atomically claims every cursor or none. Claimed inference
// may have been billed even if the process exits before recording a result.
func (s *Store) ClaimInbox(ctx context.Context, mainID, id string, entries []InboxEntry, now time.Time) (bool, error) {
	if len(entries) == 0 || mainID == "" || id == "" {
		return false, nil
	}
	data, err := inboxCursors(entries)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE main_inbox AS i SET claimed=sequence
 WHERE i.claimed<i.sequence AND i.attention=1`+inboxMembership, data)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != int64(len(entries)) {
		return false, err
	}
	if valid, err := inboxCurrent(ctx, tx, data); err != nil || !valid {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO main_inbox_batches(id,entries,started_at,state,receipt)
 VALUES(?,?,?,'running',json_object('stage','inbox','session_id',?))`, id, data, now.UnixNano(), mainID)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Record the one metering receipt and optional report in one transaction.
// The model call can outlive a foreground observation or session deletion.
func (s *Store) FinishInbox(ctx context.Context, id string, receipt ContextReceipt, message string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var cursors string
	err = tx.QueryRowContext(ctx, `SELECT sequence,entries,json_extract(receipt,'$.session_id')
 FROM main_inbox_batches WHERE id=? AND state='running'`, id).Scan(&receipt.Sequence, &cursors, &receipt.SessionID)
	if err != nil {
		return err
	}
	receipt.Stage = "inbox"
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	state := "silent"
	switch {
	case receipt.Error != "":
		state, message = "failed", ""
	case message != "":
		current, err := inboxCurrent(ctx, tx, cursors)
		if err != nil {
			return err
		}
		state = "pending"
		if !current {
			state, message = "suppressed", ""
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE main_inbox_batches SET state=?,receipt=?,finished_at=?,message=? WHERE id=?`,
		state, string(data), receipt.Finished.UnixNano(), message, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// The consumer rechecks InboxCurrent and delivery policy under its append
// lock, and reconciles the deterministic message ID after a restart.
func (s *Store) NextInboxReport(ctx context.Context) (*InboxReport, error) {
	var report InboxReport
	var data string
	var started int64
	err := s.db.QueryRowContext(ctx, `SELECT id,entries,message,started_at FROM main_inbox_batches
 WHERE state='pending' ORDER BY sequence LIMIT 1`).Scan(&report.ID, &data, &report.Message, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(data), &report.Entries); err != nil {
		return nil, err
	}
	report.Started = time.Unix(0, started).UTC()
	return &report, nil
}

func (s *Store) FinishInboxReport(ctx context.Context, id string, delivered bool) error {
	state := "suppressed"
	if delivered {
		state = "delivered"
	}
	_, err := s.db.ExecContext(ctx, `UPDATE main_inbox_batches SET state=?,message='' WHERE id=? AND state='pending'`, state, id)
	return err
}

// MainSessionTracked keeps autonomous reminders out of the dispatch
// notification path, including old, cancelled, silent and conditional work.
// A later, distinct user turn is eligible after an unconditional watch
// finishes. A shared review may have a pending report on a sibling receipt.
func (s *Store) MainSessionTracked(ctx context.Context, mainID, sessionID, turnID string) (bool, error) {
	var tracked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM triggers tr
 WHERE tr.kind='session_watch' AND tr.session_id=? AND json_extract(tr.payload,'$.watch_session_id')=?
 AND (tr.state<>'fired' OR ?3='' OR coalesce(json_extract(tr.payload,'$.review.target_turn'),'') IN ('',?3)
 OR json_extract(tr.payload,'$.review.followup.turn_id')=?3
 OR coalesce(json_extract(tr.payload,'$.review.state'),'') NOT IN ('recorded','reviewed','failed','interrupted')
 OR json_extract(tr.payload,'$.review.notification')='pending'
 OR NOT EXISTS (SELECT 1 FROM main_tasks t WHERE t.session_id=tr.session_id AND t.id=json_extract(tr.payload,'$.review.task_id')
   AND t.version=json_extract(tr.payload,'$.review.version'))
 OR EXISTS (SELECT 1 FROM main_tasks t WHERE t.session_id=tr.session_id AND t.id=json_extract(tr.payload,'$.review.task_id')
   AND (coalesce(json_extract(t.payload,'$.notify'),0)<>1 OR coalesce(json_extract(t.payload,'$.notify_when'),'')<>''
    OR coalesce(json_extract(t.payload,'$.state'),'')<>'active'))
 OR EXISTS (SELECT 1 FROM triggers sibling WHERE sibling.session_id=tr.session_id AND sibling.kind<>'schedule'
   AND json_extract(sibling.payload,'$.review.task_id')=json_extract(tr.payload,'$.review.task_id')
   AND json_extract(sibling.payload,'$.review.session_id')=json_extract(tr.payload,'$.review.session_id')
   AND json_extract(sibling.payload,'$.review.notification')='pending')))`, mainID, sessionID, turnID).Scan(&tracked)
	return tracked, err
}
