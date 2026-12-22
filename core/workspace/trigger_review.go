package workspace

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
)

// ReviewAttempt preserves the first attempt's accounting across a retry.
type ReviewAttempt struct {
	Runtime    string          `json:"runtime,omitempty"`
	Model      string          `json:"model,omitempty"`
	StartedAt  time.Time       `json:"started_at,omitzero"`
	FinishedAt time.Time       `json:"finished_at,omitzero"`
	Calls      int             `json:"calls"`
	Retries    int             `json:"retries"`
	Usage      *protocol.Usage `json:"usage,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// TriggerReview lives in the trigger receipt. Firing either queues a normal
// input or makes the receipt itself ready for review, in the same transaction.
type TriggerReview struct {
	ProfileName string `json:"-"` // Live attribution only, never recovered from a receipt.
	// Keep the original execution and review identities for attribution.
	// BoardAt is the last applied update within the selected date window.
	Followup *ReviewFollowup `json:"followup,omitempty"`
	BoardAt  time.Time       `json:"-"`
	// Only explicit interruptions may be picked up again. RecoveryOf is
	// committed with the replacement claim, before it can incur a charge.
	RetryPending   bool           `json:"retry_pending,omitempty"`
	RecoveryOf     string         `json:"recovery_of,omitempty"`
	Previous       *ReviewAttempt `json:"previous,omitempty"`
	TargetSequence uint64         `json:"target_sequence,omitempty"`
	// Only one receipt per batch owns the report. An absent marker on
	// historical receipts must never cause a notification on upgrade.
	Notification string          `json:"notification,omitempty"`
	Runtime      string          `json:"runtime,omitempty"`
	SourceTurn   string          `json:"source_turn,omitempty"`
	Version      int             `json:"version,omitempty"`
	Verdict      string          `json:"verdict,omitempty"`
	ChildUsage   *protocol.Usage `json:"child_usage,omitempty"`
	// Every copy of a shared summary must retain all contributing sessions,
	// even when trigger history has paged some siblings out. nil means unknown.
	Sources             []string                   `json:"sources"`
	ExecutionFinishedAt time.Time                  `json:"execution_finished_at,omitzero"`
	Generations         []protocol.GenerationUsage `json:"generations,omitempty"`
	ExecutionModel      string                     `json:"execution_model,omitempty"`
	TargetTurn          string                     `json:"target_turn,omitempty"`
	Outcome             string                     `json:"outcome,omitempty"`
	Execution           *protocol.Usage            `json:"execution,omitempty"`
	ExecutionMS         int64                      `json:"execution_ms,omitempty"`
	Delegated           bool                       `json:"delegated,omitempty"`
	TaskID              string                     `json:"task_id"`
	State               string                     `json:"state"`
	CreatedAt           time.Time                  `json:"created_at"`
	FiredAt             time.Time                  `json:"fired_at,omitzero"`
	SessionID           string                     `json:"session_id,omitempty"`
	StartedAt           time.Time                  `json:"started_at,omitzero"`
	FinishedAt          time.Time                  `json:"finished_at,omitzero"`
	Model               string                     `json:"model,omitempty"`
	Calls               int                        `json:"calls"`
	Retries             int                        `json:"retries"`
	Usage               *protocol.Usage            `json:"usage,omitempty"`
	Summary             string                     `json:"summary,omitempty"`
	Error               string                     `json:"error,omitempty"`
}

// RecordPolicyBlockedWatch is a terminal transition, not a callback. Competing
// cancellation, expiry or an already fired watch wins over a stale poll.
func (s *Store) RecordPolicyBlockedWatch(ctx context.Context, t Trigger) error {
	if t.Kind != "session_watch" || t.Review == nil || t.Review.State != "waiting" || t.Review.TargetTurn == "" {
		return ErrTriggerUnavailable
	}
	now := time.Now().UTC()
	t.State = "fired"
	t.Review.State, t.Review.Error = "recorded", "policy"
	t.Review.FiredAt, t.Review.FinishedAt = now, now
	payload, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE triggers SET state='fired', payload=?
		WHERE id=? AND session_id=? AND kind='session_watch' AND state='pending' AND expires_at>?
		AND json_extract(payload,'$.review.state')='waiting'`, string(payload), t.ID, t.SessionID, now.Unix())
	return err
}

// ReviewHistory filters UTC receipt timestamps before decoding. Whole-second
// bounds avoid rounding a fractional timestamp up to the next midnight.
func (s *Store) ReviewHistory(ctx context.Context, sessionID string, since, until time.Time, usage bool) ([]Trigger, error) {
	within := func(field string) string {
		return "(substr(" + field + ",1,19) >= ?2 AND substr(" + field + ",1,19) < ?3)"
	}
	condition := within("json_extract(payload,'$.review.created_at')")
	const seconds = "2006-01-02T15:04:05"
	args := []any{sessionID, since.UTC().Format(seconds), until.UTC().Format(seconds)}
	var board map[string]time.Time
	if !usage {
		var err error
		board, err = s.followupBoard(ctx, sessionID, since, until)
		if err != nil {
			return nil, err
		}
		ids, err := json.Marshal(board)
		if err != nil {
			return nil, err
		}
		args = append(args, string(ids))
		// Include the entire chain for tasks registered or revised during the window.
		condition = "(" + condition + ` OR json_extract(payload,'$.review.task_id') IN (
 SELECT key FROM json_each(?4)
 UNION SELECT id FROM main_tasks WHERE session_id=?1 AND version>1 AND ` + within("json_extract(payload,'$.created_at')") + `
 UNION SELECT json_extract(payload,'$.review.task_id') FROM triggers
 WHERE session_id=?1 AND kind<>'schedule' AND json_extract(payload,'$.review.version') IS NOT NULL AND ` + condition + "))"
	}
	if usage {
		condition = within("json_extract(payload,'$.review.finished_at')") + " OR " +
			within("json_extract(payload,'$.review.previous.finished_at')") + " OR " +
			within("coalesce(json_extract(payload,'$.review.execution_finished_at'), json_extract(payload,'$.review.fired_at'))")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT payload,state FROM triggers WHERE session_id=?1 AND kind<>'schedule' AND ("+condition+")",
		args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	receipts, err := scanTriggers(rows)
	if err != nil {
		return nil, err
	}
	if !usage {
		for _, t := range receipts {
			if t.Review != nil {
				t.Review.BoardAt = board[t.Review.TaskID]
			}
		}
		return receipts, err
	}
	// Give existing usage clients one event per attempt. Only the current
	// receipt carries execution costs, even across midnight or model changes.
	result, err := s.followupUsage(ctx, sessionID, since, until)
	if err != nil {
		return nil, err
	}
	inside := func(stamp time.Time) bool { return !stamp.Before(since) && stamp.Before(until) }
	for _, tr := range receipts {
		r := tr.Review
		if prior := r.Previous; prior != nil && inside(prior.FinishedAt) {
			result = append(result, Trigger{ID: tr.ID + "_" + r.RecoveryOf, SessionID: tr.SessionID, State: tr.State, Title: tr.Title, Review: &TriggerReview{
				TaskID: r.TaskID, Version: r.Version, CreatedAt: r.CreatedAt, State: "interrupted", SessionID: r.RecoveryOf,
				StartedAt: prior.StartedAt, FinishedAt: prior.FinishedAt, Runtime: prior.Runtime, Model: prior.Model,
				Calls: prior.Calls, Retries: prior.Retries, Usage: prior.Usage, Error: prior.Error,
			}})
		}
		r.Previous = nil
		r.Followup = nil
		executed := r.ExecutionFinishedAt
		if executed.IsZero() {
			executed = r.FiredAt
		}
		if inside(executed) || inside(r.FinishedAt) {
			result = append(result, tr)
		}
	}
	return result, nil
}

func (t Trigger) reviewKey() string {
	if t.Review == nil {
		return ""
	}
	return t.Review.TaskID + "@" + strconv.Itoa(t.Review.Version)
}

// NextReviewBatch chooses the oldest task first. Limit the input even when
// several rounds of callbacks have accumulated while the daemon was offline.
func (s *Store) NextReviewBatch(ctx context.Context, sessionID string) ([]Trigger, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM triggers
        WHERE session_id=? AND state='fired' AND (json_extract(payload,'$.review.state') IN ('queued','running')
          OR (json_extract(payload,'$.review.state')='interrupted' AND json_extract(payload,'$.review.retry_pending')=1))
        ORDER BY json_extract(payload,'$.review.session_id') IS NULL, json_extract(payload,'$.review.session_id'),
          json_extract(payload,'$.review.fired_at'), id LIMIT 16`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var batch []Trigger
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var t Trigger
		if err := json.Unmarshal([]byte(payload), &t); err != nil {
			return nil, err
		}
		if len(batch) > 0 {
			first := batch[0]
			if t.reviewKey() != first.reviewKey() || t.Policy != first.Policy || t.WorkspaceID != first.WorkspaceID || t.Review.SessionID != first.Review.SessionID || t.Review.State != first.Review.State {
				continue
			}
		}
		batch = append(batch, t)
	}
	return batch, rows.Err()
}

// SaveReviewBatch transitions all receipts together. A stale claim cannot
// overwrite another attempt or re-run an already completed model call.
func (s *Store) SaveReviewBatch(ctx context.Context, batch []Trigger, from string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range batch {
		if t.Review.State == "running" && t.WatchSessionID != "" {
			// A source can be archived while the batch reads other turns.
			var visible bool
			err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions s "+contextJoins+
				" WHERE s.id=? AND s.id<>? AND "+contextEligible+")", t.WatchSessionID, t.SessionID).Scan(&visible)
			if err != nil {
				return err
			}
			if !visible {
				return ErrConflict
			}
		}
		// Building evidence can race with a correction or cancellation.
		// Validate the revision inside the claim transaction. Already claimed
		// calls must still settle against their original version.
		if t.Review.State == "running" && t.Review.Version > 0 {
			task, err := latestTask(ctx, tx, t.SessionID, t.Review.TaskID)
			if err != nil {
				return err
			}
			if !task.Current(t.Review) {
				return ErrConflict
			}
		}
		payload, err := json.Marshal(t)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE triggers SET payload=? WHERE id=? AND session_id=? AND state='fired'
            AND json_extract(payload,'$.review.state')=? AND coalesce(json_extract(payload,'$.review.session_id'),'')=?
            AND (? <> 'interrupted' OR json_extract(payload,'$.review.retry_pending')=1)
            AND (? <> 'running' OR json_extract(payload,'$.review.recovery_of') IS NULL)`,
			string(payload), t.ID, t.SessionID, from, reviewOwner(t, from), from, t.Review.State)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return ErrConflict
		}
	}
	return tx.Commit()
}

func reviewOwner(t Trigger, from string) string {
	if from == "queued" {
		return ""
	}
	if t.Review.State == "running" {
		return t.Review.RecoveryOf
	}
	return t.Review.SessionID
}

// NextReviewNotification reads the durable outbox without claiming it. The
// display log uses the review session ID to reconcile an unacknowledged write.
func (s *Store) NextReviewNotification(ctx context.Context, sessionID string) (*Trigger, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload,state FROM triggers
		WHERE session_id=? AND state='fired' AND json_extract(payload,'$.review.notification')='pending'
		ORDER BY json_extract(payload,'$.review.finished_at'),id LIMIT 1`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	batch, err := scanTriggers(rows)
	if err != nil || len(batch) == 0 {
		return nil, err
	}
	return &batch[0], nil
}

func (s *Store) FinishReviewNotification(ctx context.Context, t Trigger, delivered bool) error {
	state := "suppressed"
	if delivered {
		state = "delivered"
	}
	followup := ""
	if t.Review.Followup != nil {
		followup = t.Review.Followup.SessionID
	}
	_, err := s.db.ExecContext(ctx, `UPDATE triggers SET payload=json_set(payload,'$.review.notification',?)
		WHERE id=? AND session_id=? AND state='fired' AND json_extract(payload,'$.review.session_id')=?
		AND coalesce(json_extract(payload,'$.review.followup.session_id'),'')=?
		AND json_extract(payload,'$.review.notification')='pending'`, state, t.ID, t.SessionID, t.Review.SessionID, followup)
	return err
}
