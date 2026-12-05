package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

var ErrScheduleConflict = errors.New("schedule changed concurrently")

const (
	maxSchedulesPerWorkspace = 50
	maxScheduleRuns          = 20
	minScheduleInterval      = 5 * time.Minute
)

// Schedule runs a prompt at a time or on a cron expression. With SessionID set
// it delivers into that session and belongs to it; otherwise each run starts a
// new session in the workspace with the recorded runtime and policy.
type Schedule struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	SessionID   string `json:"session_id,omitempty"`
	Title       string `json:"title"`
	Prompt      string `json:"prompt"`
	// Exactly one of At and Cron is set. Cron uses five fields in Timezone.
	At       *time.Time `json:"at,omitempty"`
	Cron     string     `json:"cron,omitempty"`
	Timezone string     `json:"timezone,omitempty"`
	// Runtime and approval for new sessions.
	Agent           string          `json:"agent,omitempty"`
	Profile         string          `json:"profile,omitempty"`
	Model           string          `json:"model,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	ApprovalPolicy  string          `json:"approval_policy,omitempty"`
	PromptConfig    json.RawMessage `json:"prompt_config,omitempty"`
	// Policy is the target session's policy digest when the schedule was
	// created or last resumed. A run is refused once the session differs.
	Policy             string        `json:"policy,omitempty"`
	CreatedBySessionID string        `json:"created_by_session_id,omitempty"`
	State              string        `json:"state"`
	PausedReason       string        `json:"paused_reason,omitempty"`
	NextRunAt          *time.Time    `json:"next_run_at,omitempty"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
	Runs               []ScheduleRun `json:"runs,omitempty"`
}

type ScheduleRun struct {
	At        time.Time `json:"at"`
	Manual    bool      `json:"manual,omitempty"`
	Status    string    `json:"status"`
	SessionID string    `json:"session_id,omitempty"`
	CommandID string    `json:"command_id,omitempty"`
	Error     string    `json:"error,omitempty"`
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// cronFieldPattern admits numbers, names, ranges, steps, lists and "?".
// Checking five fields first keeps descriptors and embedded TZ= prefixes,
// which the parser would otherwise interpret, out of the expression.
var cronFieldPattern = regexp.MustCompile(`^[0-9A-Za-z*?,/-]+$`)

func parseCron(expression string) (cron.Schedule, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return nil, errors.New("cron needs five fields: minute hour day-of-month month day-of-week")
	}
	for _, field := range fields {
		if !cronFieldPattern.MatchString(field) {
			return nil, fmt.Errorf("invalid cron field %q", field)
		}
	}
	return cronParser.Parse(strings.Join(fields, " "))
}

// ValidateTiming normalizes the timing fields and rejects schedules that
// cannot run or would run more often than every five minutes.
func (v *Schedule) ValidateTiming(now time.Time) error {
	v.Cron, v.Timezone = strings.TrimSpace(v.Cron), strings.TrimSpace(v.Timezone)
	if (v.At == nil) == (v.Cron == "") {
		return errors.New("set exactly one of at and cron")
	}
	if v.At != nil {
		if v.Timezone != "" {
			return errors.New("timezone applies only to cron")
		}
		at := v.At.UTC()
		v.At = &at
		return nil
	}
	if v.Timezone == "" {
		v.Timezone = "UTC"
	}
	loc, err := time.LoadLocation(v.Timezone)
	if err != nil {
		return fmt.Errorf("unknown timezone %q", v.Timezone)
	}
	spec, err := parseCron(v.Cron)
	if err != nil {
		return fmt.Errorf("invalid cron expression: %v", err)
	}
	first := spec.Next(now.In(loc))
	if first.IsZero() {
		return errors.New("cron expression never runs")
	}
	// Check a year of occurrences so sparse but bursty expressions are caught.
	previous := first
	for i := 0; i < 600; i++ {
		next := spec.Next(previous)
		if next.IsZero() || next.Sub(first) > 366*24*time.Hour {
			break
		}
		if next.Sub(previous) < minScheduleInterval {
			return errors.New("cron schedules may run at most every 5 minutes")
		}
		previous = next
	}
	return nil
}

// NextRun returns the first run strictly after the given time, or nil when a
// one-time schedule has passed.
func (v Schedule) NextRun(after time.Time) *time.Time {
	if v.At != nil {
		if v.At.After(after) {
			at := *v.At
			return &at
		}
		return nil
	}
	loc, err := time.LoadLocation(v.Timezone)
	if err != nil {
		return nil
	}
	spec, err := parseCron(v.Cron)
	if err != nil {
		return nil
	}
	next := spec.Next(after.In(loc))
	if next.IsZero() {
		return nil
	}
	next = next.UTC()
	return &next
}

func scanSchedule(row interface{ Scan(...any) error }) (Schedule, error) {
	var value Schedule
	var payload, state string
	var next int64
	if err := row.Scan(&payload, &state, &next); err != nil {
		return value, err
	}
	if err := json.Unmarshal([]byte(payload), &value); err != nil {
		return value, err
	}
	value.State = state
	value.NextRunAt = nil
	if next > 0 && state == "active" {
		at := time.Unix(next, 0).UTC()
		value.NextRunAt = &at
	}
	return value, nil
}

func (s *Store) Schedule(ctx context.Context, id string) (Schedule, error) {
	value, err := scanSchedule(s.db.QueryRowContext(ctx, `SELECT payload,state,next_run_at FROM schedules WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return value, ErrNotFound
	}
	return value, err
}

func (s *Store) writeSchedule(ctx context.Context, tx *sql.Tx, value Schedule, insert bool) error {
	var next int64
	if value.State == "active" && value.NextRunAt != nil {
		next = value.NextRunAt.Unix()
	}
	if len(value.Runs) > maxScheduleRuns {
		value.Runs = value.Runs[len(value.Runs)-maxScheduleRuns:]
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if insert {
		_, err = tx.ExecContext(ctx, `INSERT INTO schedules(id,workspace_id,session_id,payload,state,next_run_at) VALUES(?,?,?,?,?,?)`, value.ID, value.WorkspaceID, value.SessionID, string(payload), value.State, next)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE schedules SET payload=?,state=?,next_run_at=? WHERE id=?`, string(payload), value.State, next, value.ID)
	}
	return err
}

func checkScheduleQuota(ctx context.Context, tx *sql.Tx, workspaceID string) error {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schedules WHERE workspace_id=? AND state<>'completed'`, workspaceID).Scan(&count); err != nil {
		return err
	}
	if count >= maxSchedulesPerWorkspace {
		return fmt.Errorf("at most %d schedules per workspace", maxSchedulesPerWorkspace)
	}
	return nil
}

// CreateSchedule is idempotent for a repeated ID with the same definition, so
// a replayed tool call returns the original schedule.
func (s *Store) CreateSchedule(ctx context.Context, value Schedule) (Schedule, error) {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	existing, err := s.Schedule(ctx, value.ID)
	if err == nil {
		if existing.WorkspaceID != value.WorkspaceID || existing.SessionID != value.SessionID || existing.Title != value.Title || existing.Prompt != value.Prompt || existing.Cron != value.Cron {
			return value, errors.New("schedule call ID conflict")
		}
		return existing, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return value, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return value, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = checkScheduleQuota(ctx, tx, value.WorkspaceID); err != nil {
		return value, err
	}
	now := time.Now().UTC()
	value.CreatedAt, value.UpdatedAt = now, now
	if value.State == "" {
		value.State = "active"
	}
	value.NextRunAt = value.NextRun(now)
	if value.NextRunAt == nil {
		return value, errors.New("schedule time has already passed")
	}
	if err = s.writeSchedule(ctx, tx, value, true); err != nil {
		return value, err
	}
	return value, tx.Commit()
}

func sameTiming(a, b Schedule) bool {
	return a.Cron == b.Cron && a.Timezone == b.Timezone && (a.At == nil) == (b.At == nil) && (a.At == nil || a.At.Equal(*b.At))
}

// UpdateSchedule applies change under the store lock. Only a timing change
// or a resume recomputes the next run, so editing the title or prompt never
// skips a run that is already due.
func (s *Store) UpdateSchedule(ctx context.Context, id string, change func(*Schedule) error) (Schedule, error) {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	value, err := s.Schedule(ctx, id)
	if err != nil {
		return value, err
	}
	before := value
	if err = change(&value); err != nil {
		return value, err
	}
	now := time.Now().UTC()
	value.UpdatedAt = now
	if value.State == "active" {
		value.PausedReason = ""
		if before.State != "active" || !sameTiming(before, value) || value.NextRunAt == nil {
			value.NextRunAt = value.NextRun(now)
		}
		if value.NextRunAt == nil {
			return value, errors.New("schedule time has already passed")
		}
	} else {
		value.NextRunAt = nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return value, err
	}
	defer func() { _ = tx.Rollback() }()
	if before.State == "completed" && value.State != "completed" {
		if err = checkScheduleQuota(ctx, tx, value.WorkspaceID); err != nil {
			return value, err
		}
	}
	if err = s.writeSchedule(ctx, tx, value, false); err != nil {
		return value, err
	}
	return value, tx.Commit()
}

func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM schedules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

type ScheduleFilter struct {
	WorkspaceID string
	SessionID   string
	// Visible selects what a session's model may manage: schedules owned by
	// SessionID plus workspace-owned schedules in WorkspaceID.
	Visible bool
}

func (s *Store) ListSchedules(ctx context.Context, filter ScheduleFilter) ([]Schedule, error) {
	query := `SELECT payload,state,next_run_at FROM schedules`
	var where []string
	var args []any
	switch {
	case filter.Visible:
		where = append(where, `(session_id=? OR (session_id='' AND workspace_id=?))`)
		args = append(args, filter.SessionID, filter.WorkspaceID)
	default:
		if filter.WorkspaceID != "" {
			where = append(where, `workspace_id=?`)
			args = append(args, filter.WorkspaceID)
		}
		if filter.SessionID != "" {
			where = append(where, `session_id=?`)
			args = append(args, filter.SessionID)
		}
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY json_extract(payload,'$.created_at'),id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	values := []Schedule{}
	for rows.Next() {
		value, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// DueSchedules returns active schedules whose next run is at or before now.
func (s *Store) DueSchedules(ctx context.Context, now time.Time) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload,state,next_run_at FROM schedules WHERE state='active' AND next_run_at>0 AND next_run_at<=? ORDER BY next_run_at LIMIT 100`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var values []Schedule
	for rows.Next() {
		value, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// ClaimScheduleRun advances a due schedule past now before it runs, so a run
// happens at most once even across restarts. Runs missed while the daemon was
// stopped collapse into this one. One-time schedules complete. The returned
// schedule is re-read under the lock, so the run uses the latest definition.
func (s *Store) ClaimScheduleRun(ctx context.Context, due Schedule, now time.Time) (Schedule, error) {
	if due.NextRunAt == nil {
		return due, ErrScheduleConflict
	}
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	value, err := s.Schedule(ctx, due.ID)
	if err != nil {
		return due, err
	}
	if value.State != "active" || value.NextRunAt == nil || !value.NextRunAt.Equal(*due.NextRunAt) {
		return due, ErrScheduleConflict
	}
	claimed := value
	// Measuring from the claimed run as well as now keeps runs at least the
	// minimum interval apart when a daylight-saving change repeats an hour.
	after := due.NextRunAt.Add(minScheduleInterval - time.Second)
	if now.After(after) {
		after = now
	}
	claimed.NextRunAt = value.NextRun(after)
	if claimed.NextRunAt == nil || claimed.At != nil {
		claimed.State, claimed.NextRunAt = "completed", nil
	}
	var next int64
	if claimed.NextRunAt != nil {
		next = claimed.NextRunAt.Unix()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE schedules SET state=?,next_run_at=?,payload=json_set(payload,'$.state',?) WHERE id=? AND state='active' AND next_run_at=?`, claimed.State, next, claimed.State, value.ID, value.NextRunAt.Unix())
	if err != nil {
		return due, err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return due, ErrScheduleConflict
	}
	return claimed, nil
}

// RecordScheduleRun appends a run and optionally pauses the schedule with a
// reason, leaving other concurrent edits intact. A one-time schedule stays
// completed; its failed run records the reason.
func (s *Store) RecordScheduleRun(ctx context.Context, id string, run ScheduleRun, pauseReason string) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	value, err := s.Schedule(ctx, id)
	if err != nil {
		return err
	}
	value.Runs = append(value.Runs, run)
	if pauseReason != "" && value.State == "active" {
		value.State, value.PausedReason, value.NextRunAt = "paused", pauseReason, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = s.writeSchedule(ctx, tx, value, false); err != nil {
		return err
	}
	return tx.Commit()
}

// PendingScheduleSessions lists sessions holding unstarted schedule runs,
// so a restarted daemon can dispatch them without waiting for other input.
func (s *Store) PendingScheduleSessions(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT session_id FROM session_input_queue WHERE state='trigger_queued' AND id GLOB 'trigger:sr_*'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ScheduleRunPending reports whether an earlier run of the schedule is still
// waiting in the session queue.
func (s *Store) ScheduleRunPending(ctx context.Context, sessionID, scheduleID string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM session_input_queue WHERE session_id=? AND id GLOB ? AND state IN ('trigger_queued','trigger_paused','trigger_sending')`, sessionID, "trigger:"+ScheduleTriggerPrefix(scheduleID)+"*").Scan(&count)
	return count > 0, err
}

func ScheduleTriggerPrefix(scheduleID string) string {
	return "sr_" + scheduleID + "_"
}

// DeliverScheduledTrigger records a fired schedule receipt and its queue row
// together. The receipt authorizes durable replay like other triggers.
func (s *Store) DeliverScheduledTrigger(ctx context.Context, value Trigger, payload []byte) error {
	value.Kind, value.State = "schedule", "fired"
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Like other fired triggers, receipts are kept: they authorize the queued
	// input and its durable replay for as long as either may still happen.
	if _, err = tx.ExecContext(ctx, `INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES(?,?,'schedule',?,?,'fired')`, value.ID, value.SessionID, string(encoded), value.ExpiresAt.Unix()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES(?,?,?,'trigger_queued')`, value.SessionID, "trigger:"+value.ID, string(payload)); err != nil {
		return err
	}
	return tx.Commit()
}
