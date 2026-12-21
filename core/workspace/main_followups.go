package workspace

import (
	"context"
	"encoding/json"
	"time"
)

// A follow-up revises the assessment, never the task version, original
// assignment or its execution counters. Keep a bounded first-vs-latest record.
type ReviewFollowup struct {
	TurnID          string    `json:"turn_id"`
	Sequence        uint64    `json:"sequence"`
	Through         uint64    `json:"through"`
	Evidence        string    `json:"evidence"`
	FinishedAt      time.Time `json:"finished_at"`
	SessionID       string    `json:"session_id"`
	PreviousVerdict string    `json:"previous_verdict"`
	PreviousSummary string    `json:"previous_summary"`
}

type FollowupCandidate struct {
	Trigger  Trigger
	Sequence uint64
	Ended    time.Time
	After    uint64
	payload  string
}

// The join to the latest active version is also part of the publication
// guard. Recheck every source of a previously shared assessment.
const followupSourceJoins = `
 JOIN main_tasks t ON t.session_id=tr.session_id AND t.id=json_extract(tr.payload,'$.review.task_id')
 AND t.version=json_extract(tr.payload,'$.review.version')
 JOIN sessions s ON s.id=json_extract(tr.payload,'$.watch_session_id')` + contextJoins + `
 WHERE tr.session_id=?1 AND tr.kind='session_watch' AND tr.state='fired'
 AND json_extract(tr.payload,'$.review.delegated')=1
 AND json_extract(tr.payload,'$.review.state')='reviewed'
 AND json_extract(tr.payload,'$.review.verdict') IN ('needs_user','blocked','uncertain','partial')
 AND json_extract(tr.payload,'$.review.target_sequence')>0
 AND json_extract(tr.payload,'$.review.session_id')<>''
 AND coalesce(json_extract(tr.payload,'$.review.notification'),'')<>'pending'
 AND json_extract(tr.payload,'$.review.session_id') NOT IN (
 SELECT coalesce(json_extract(p.payload,'$.review.session_id'),'') FROM triggers p
 WHERE p.session_id=?1 AND p.state='fired' AND json_extract(p.payload,'$.review.notification')='pending'
 AND json_extract(p.payload,'$.review.followup') IS NULL)
 AND json_type(tr.payload,'$.review.sources')='array'
 AND t.version>0 AND json_extract(t.payload,'$.state')='active'
 AND NOT EXISTS (SELECT 1 FROM main_tasks n WHERE n.session_id=t.session_id AND n.id=t.id AND n.version>t.version)
 AND s.id<>tr.session_id AND ` + contextEligible + `
 AND NOT EXISTS (SELECT 1 FROM json_each(tr.payload,'$.review.sources') x WHERE NOT EXISTS (
 SELECT 1 FROM sessions s ` + contextJoins + ` WHERE s.id=x.value AND s.id<>tr.session_id AND ` + contextEligible + `))`

// Keep the cursor independent of main_context_runs. Summaries may be disabled,
// and an irrelevant or interrupted assessment must not be billed again.
const followupAfter = `max(json_extract(tr.payload,'$.review.target_sequence'),
 coalesce((SELECT max(f.through) FROM main_followup_runs f WHERE f.trigger_id=tr.id AND f.applied<>-1),0))`

const followupIdle = `
 AND r.session_id=s.id
 AND d.session_id=s.id AND d.sequence=r.completed_sequence
 AND s.dialogue_updated_at<=d.message_at AND NOT EXISTS (
 SELECT 1 FROM display_items n WHERE n.session_id=s.id AND n.sequence>r.completed_sequence AND n.dialogue=1)`

const followupReady = followupIdle + ` AND r.completed_sequence>` + followupAfter

// Only the latest terminal carries a reliable acknowledgement boundary.
// Older evidence and manual unread changes must not generate another report.
func (s *Store) FollowupUnread(ctx context.Context, id string, through uint64) bool {
	var unread bool
	err := s.db.QueryRowContext(ctx, `SELECT completed_version>read_version FROM session_read_state
 WHERE session_id=? AND completed_sequence=?`, id, through).Scan(&unread)
	return err == nil && unread
}

// NextFollowups coalesces completed turns into one bounded set for a single
// session. The daemon must still check the origin and actual dialogue before
// placing a model call. The stored review timestamps are RFC3339Nano UTC.
func (s *Store) NextFollowups(ctx context.Context, mainID string, since, quietBefore time.Time) ([]FollowupCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tr.payload,r.completed_sequence,d.message_at,`+followupAfter+`
 FROM session_read_state r JOIN display_items d JOIN triggers tr`+followupSourceJoins+followupReady+`
 AND rtrim(json_extract(tr.payload,'$.review.created_at'),'Z')>=?2
 AND d.message_at<?3 ORDER BY d.message_at,s.id,tr.id LIMIT 8`,
		mainID, since.UTC().Format("2006-01-02T15:04:05.999999999"), quietBefore.UnixNano())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []FollowupCandidate
	for rows.Next() {
		var c FollowupCandidate
		var ended int64
		if err = rows.Scan(&c.payload, &c.Sequence, &ended, &c.After); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(c.payload), &c.Trigger); err != nil {
			return nil, err
		}
		if len(candidates) > 0 && c.Trigger.WatchSessionID != candidates[0].Trigger.WatchSessionID {
			break
		}
		c.Trigger.State = "fired"
		c.Ended = time.Unix(0, ended).UTC()
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

// Claim even when local filtering found no usable evidence. A single SQL
// statement guards against another claim, newer dialogue or a task revision.
func (s *Store) ClaimFollowup(ctx context.Context, c FollowupCandidate, id string, now time.Time) (bool, error) {
	if id == "" || c.payload == "" {
		return false, nil
	}
	result, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO main_followup_runs(trigger_id,through,id,started_at)
 SELECT tr.id,r.completed_sequence,?2,?3 FROM session_read_state r JOIN display_items d JOIN triggers tr`+
		followupSourceJoins+followupReady+` AND tr.id=?4 AND tr.payload=?5 AND r.completed_sequence=?6 AND `+followupAfter+`=?7`,
		c.Trigger.SessionID, id, now.UnixNano(), c.Trigger.ID, c.payload, c.Sequence, c.After)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// FinishFollowup settles metering even if the task has since been cancelled,
// superseded or archived. Later turns remain eligible; a newer claim wins.
func (s *Store) FinishFollowup(ctx context.Context, c FollowupCandidate, id string, result TriggerReview, update *ReviewFollowup) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if result.FinishedAt.IsZero() {
		result.FinishedAt = time.Now().UTC()
	}
	var receipt any
	if result.Calls > 0 || result.Usage != nil {
		data, err := json.Marshal(ReviewAttempt{Runtime: result.Runtime, Model: result.Model, Calls: result.Calls, Retries: result.Retries, Usage: result.Usage, Error: result.Error})
		if err != nil {
			return err
		}
		receipt = string(data)
	}
	res, err := tx.ExecContext(ctx, `UPDATE main_followup_runs SET receipt=?,finished_at=?
 WHERE trigger_id=? AND through=? AND id=? AND finished_at IS NULL`, receipt, result.FinishedAt.UnixNano(), c.Trigger.ID, c.Sequence, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if update == nil || result.Error != "" {
		return tx.Commit()
	}
	previous := c.Trigger.Review
	f := *update
	f.SessionID, f.Through, f.FinishedAt = id, c.Sequence, result.FinishedAt.UTC()
	f.PreviousVerdict, f.PreviousSummary = previous.Verdict, previous.Summary
	if p := previous.Followup; p != nil {
		f.PreviousVerdict, f.PreviousSummary = p.PreviousVerdict, p.PreviousSummary
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	// A new user correction can arrive while the model is running. Keep
	// the charge, but leave the evidence available for the next quiet turn.
	res, err = tx.ExecContext(ctx, `UPDATE main_followup_runs SET applied=-1
 WHERE trigger_id=? AND through=? AND NOT EXISTS (
 SELECT 1 FROM sessions s JOIN session_read_state r JOIN display_items d
 WHERE s.id=? AND r.completed_sequence=?`+followupIdle+`)`, c.Trigger.ID, c.Sequence, c.Trigger.WatchSessionID, c.Sequence)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		return tx.Commit()
	}
	res, err = tx.ExecContext(ctx, `UPDATE triggers SET payload=json_set(payload,
 '$.review.verdict',?2,'$.review.summary',?3,'$.review.notification',?4,'$.review.followup',json(?5))
 WHERE id=?6 AND payload=?7 AND EXISTS (SELECT 1 FROM triggers tr`+followupSourceJoins+`
 AND tr.id=?6 AND NOT EXISTS (SELECT 1 FROM main_followup_runs f WHERE f.trigger_id=tr.id AND f.through>?8))`,
		c.Trigger.SessionID, result.Verdict, result.Summary, result.Notification, string(data), c.Trigger.ID, c.payload, c.Sequence)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		if _, err = tx.ExecContext(ctx, "UPDATE main_followup_runs SET applied=1 WHERE trigger_id=? AND through=?", c.Trigger.ID, c.Sequence); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) followupBoard(ctx context.Context, mainID string, since, until time.Time) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT json_extract(tr.payload,'$.review.task_id'),max(f.finished_at)
 FROM main_followup_runs f JOIN triggers tr ON tr.id=f.trigger_id
 WHERE tr.session_id=? AND f.applied=1 AND f.finished_at>=? AND f.finished_at<? GROUP BY 1`, mainID, since.UnixNano(), until.UnixNano())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	times := make(map[string]time.Time)
	for rows.Next() {
		var task string
		var at int64
		if err = rows.Scan(&task, &at); err != nil {
			return nil, err
		}
		times[task] = time.Unix(0, at).UTC()
	}
	return times, rows.Err()
}

// Synthetic review rows carry no execution, dialogue or callback payload.
// The shared review session ID lets clients group a multi-task model call.
func (s *Store) followupUsage(ctx context.Context, mainID string, since, until time.Time) ([]Trigger, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tr.payload,f.id,f.started_at,f.finished_at,f.receipt
 FROM main_followup_runs f JOIN triggers tr ON tr.id=f.trigger_id
 WHERE tr.session_id=? AND f.receipt IS NOT NULL AND f.finished_at>=? AND f.finished_at<?`, mainID, since.UnixNano(), until.UnixNano())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Trigger
	for rows.Next() {
		var t Trigger
		var r TriggerReview
		var data, receipt string
		var start, finish int64
		if err = rows.Scan(&data, &r.SessionID, &start, &finish, &receipt); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &t); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(receipt), &r); err != nil {
			return nil, err
		}
		r.TaskID, r.Version, r.CreatedAt, r.SourceTurn = t.Review.TaskID, t.Review.Version, t.Review.CreatedAt, t.Review.SourceTurn
		r.StartedAt, r.FinishedAt = time.Unix(0, start).UTC(), time.Unix(0, finish).UTC()
		r.State = "reviewed"
		if r.Error == "interrupted" {
			r.State = "interrupted"
		} else if r.Error != "" {
			r.State = "failed"
		}
		out = append(out, Trigger{ID: t.ID + "_" + r.SessionID, SessionID: mainID, State: "fired", Title: t.Title, Review: &r})
	}
	return out, rows.Err()
}
