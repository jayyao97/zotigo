package workspace

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
)

// SessionActivity joins the existing terminal cursor with its most recent
// successful summary. No extra writes or model calls on ordinary turn end.
type SessionActivity struct {
	ID         string    `json:"session"`
	Project    string    `json:"project,omitempty"`
	Workspace  string    `json:"workspace,omitempty"`
	Title      string    `json:"title,omitempty"`
	Sequence   uint64    `json:"through"`
	Ended      time.Time `json:"ended"`
	Summary    string    `json:"summary,omitempty"`
	Summarized uint64    `json:"summarized_through,omitempty"`
}

type MainActivityQuery struct {
	Limit                     int
	SessionIDs                []string
	Term                      string
	PendingSince, QuietBefore time.Time
	PendingAfter              *SessionActivity
}

const contextJoins = ` JOIN session_organization o ON o.session_id=s.id
 LEFT JOIN workspaces w ON w.id=o.workspace_id LEFT JOIN projects p ON p.id=o.project_id`
const contextEligible = `substr(s.id,1,12)<>'sess_review_'
 AND o.self_archived_at IS NULL AND o.workspace_archived_at IS NULL AND o.deleted_workspace_id IS NULL
 AND w.status='ready' AND p.status='active'
 AND coalesce(json_extract(s.capabilities,'$.channel_tools_version'),0)=0`

// ContextSources applies the same visibility policy to watches, including
// pending tasks without a terminal cursor yet.
func (s *Store) ContextSources(ctx context.Context, mainID string, ids []string) (map[string]bool, error) {
	active := make(map[string]bool)
	if len(ids) == 0 {
		return active, nil
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.id FROM sessions s `+contextJoins+`
 WHERE s.id<>? AND s.id IN (SELECT value FROM json_each(?)) AND `+contextEligible, mainID, string(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = true
	}
	return active, rows.Err()
}

// Pending mode coalesces changes by session. A durable claim prevents
// automatically replaying a possibly billed request after a crash.
func (s *Store) MainActivity(ctx context.Context, mainID string, q MainActivityQuery) ([]SessionActivity, error) {
	query := `SELECT r.session_id,coalesce(p.name,''),coalesce(w.title,''),coalesce(o.title,''),
 r.completed_sequence,d.message_at,coalesce(c.summary,''),coalesce(c.sequence,0)
 FROM session_read_state r JOIN sessions s ON s.id=r.session_id
 JOIN display_items d ON d.session_id=r.session_id AND d.sequence=r.completed_sequence
` + contextJoins + `
 LEFT JOIN main_context_runs c ON c.session_id=r.session_id AND c.sequence=(
 SELECT max(sequence) FROM main_context_runs WHERE session_id=r.session_id AND sequence<=r.completed_sequence AND summary<>'')
 WHERE r.session_id<>? AND ` + contextEligible
	args := []any{mainID}
	if len(q.SessionIDs) > 0 {
		data, err := json.Marshal(q.SessionIDs)
		if err != nil {
			return nil, err
		}
		query += " AND r.session_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(data))
	}
	if !q.PendingSince.IsZero() {
		query += ` AND d.message_at>=? AND d.message_at<? AND s.dialogue_updated_at<=d.message_at AND NOT EXISTS (
 SELECT 1 FROM main_context_runs a WHERE a.session_id=r.session_id AND a.sequence=r.completed_sequence)`
		args = append(args, q.PendingSince.UnixNano(), q.QuietBefore.UnixNano())
		if q.PendingAfter != nil {
			query += " AND (d.message_at,r.session_id)>(?,?)"
			args = append(args, q.PendingAfter.Ended.UnixNano(), q.PendingAfter.ID)
		}
		query += " ORDER BY d.message_at ASC,r.session_id"
	} else {
		if q.Term != "" {
			query += " AND instr(lower(coalesce(o.title,'')||' '||coalesce(p.name,'')||' '||coalesce(w.title,'')||' '||coalesce(c.summary,'')),lower(?))>0"
			args = append(args, q.Term)
		}
		query += " ORDER BY d.message_at DESC,r.session_id"
	}
	rows, err := s.db.QueryContext(ctx, query+" LIMIT ?", append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SessionActivity
	for rows.Next() {
		var v SessionActivity
		var ns int64
		if err = rows.Scan(&v.ID, &v.Project, &v.Workspace, &v.Title, &v.Sequence, &ns, &v.Summary, &v.Summarized); err != nil {
			return nil, err
		}
		v.Ended = time.Unix(0, ns).UTC()
		out = append(out, v)
	}
	return out, rows.Err()
}

type ContextReceipt struct {
	Stage     string          `json:"stage,omitempty"`
	Attention bool            `json:"attention,omitempty"`
	SessionID string          `json:"session_id"`
	Sequence  uint64          `json:"sequence"`
	Finished  time.Time       `json:"finished_at"`
	Model     string          `json:"model"`
	Calls     int             `json:"calls"`
	Duration  int64           `json:"duration_ms"`
	Error     string          `json:"error,omitempty"`
	Usage     *protocol.Usage `json:"usage,omitempty"`
}

func (s *Store) ClaimContext(ctx context.Context, v SessionActivity, now time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO main_context_runs(session_id,sequence,started_at)
 SELECT r.session_id,r.completed_sequence,? FROM session_read_state r JOIN sessions s ON s.id=r.session_id `+contextJoins+`
 WHERE r.session_id=? AND r.completed_sequence=? AND `+contextEligible, now.UnixNano(), v.ID, v.Sequence)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) FinishContext(ctx context.Context, receipt ContextReceipt, summary string) error {
	return s.FinishContextWithTask(ctx, receipt, summary, "", nil)
}

// FinishContextWithTask publishes a passive task only with the successful claim.
func (s *Store) FinishContextWithTask(ctx context.Context, receipt ContextReceipt, summary, mainID string, task *MainTask) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if summary != "" {
		if _, err = tx.ExecContext(ctx, "UPDATE main_context_runs SET summary='' WHERE session_id=? AND sequence<? AND summary<>''", receipt.SessionID, receipt.Sequence); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE main_context_runs SET summary=CASE WHEN EXISTS (
 SELECT 1 FROM sessions s `+contextJoins+` WHERE s.id=main_context_runs.session_id AND `+contextEligible+`)
 THEN ? ELSE '' END,receipt=?,finished_at=? WHERE session_id=? AND sequence=? AND finished_at IS NULL`, summary, string(data), receipt.Finished.UnixNano(), receipt.SessionID, receipt.Sequence)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 1 && summary != "" && receipt.Error == "" {
		if task != nil {
			if err = saveConversationTask(ctx, tx, mainID, receipt, *task); err != nil {
				return err
			}
		}
		// A foreground turn can already have seen this cursor while the
		// summary model was running. Never overwrite its observation.
		if _, err = tx.ExecContext(ctx, `INSERT INTO main_inbox(session_id,sequence,attention)
 SELECT session_id,sequence,? FROM main_context_runs WHERE session_id=? AND sequence=? AND summary<>''
 ON CONFLICT(session_id) DO UPDATE SET sequence=excluded.sequence,attention=excluded.attention
 WHERE excluded.sequence>main_inbox.sequence`, receipt.Attention, receipt.SessionID, receipt.Sequence); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// InterruptContextRuns is called by the sole consumer before taking new work.
// Attribute unknown charges to the day the request began. Never replay a claim.
func (s *Store) InterruptContextRuns(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE main_context_runs SET finished_at=started_at,
 receipt=json_object('session_id',session_id,'sequence',sequence,'error','interrupted') WHERE finished_at IS NULL;
 UPDATE main_inbox_batches SET state='interrupted',finished_at=started_at,
 receipt=json_set(receipt,'$.sequence',sequence,'$.error','interrupted') WHERE state='running';
 UPDATE main_followup_runs SET finished_at=started_at,receipt='{"error":"interrupted"}' WHERE finished_at IS NULL`)
	return err
}

func (s *Store) ContextUsage(ctx context.Context, since, until time.Time) ([]ContextReceipt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT receipt,finished_at FROM main_context_runs WHERE finished_at>=?1 AND finished_at<?2
 UNION ALL SELECT receipt,finished_at FROM main_inbox_batches WHERE finished_at>=?1 AND finished_at<?2
 ORDER BY finished_at DESC`, since.UnixNano(), until.UnixNano())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ContextReceipt{}
	for rows.Next() {
		var data string
		var r ContextReceipt
		var finished int64
		if err = rows.Scan(&data, &finished); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &r); err != nil {
			return nil, err
		}
		r.Finished = time.Unix(0, finished).UTC()
		if r.Calls > 0 || r.Error != "" {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}
