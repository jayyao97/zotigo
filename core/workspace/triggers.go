package workspace

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrTriggerUnavailable = errors.New("trigger expired, cancelled, or unavailable")
var ErrTriggerContentConflict = errors.New("trigger already accepted different callback text")

type Trigger struct {
	NewTask        *MainTask      `json:"-"`
	Review         *TriggerReview `json:"review,omitempty"`
	ID             string         `json:"id"`
	Kind           string         `json:"kind"`
	SessionID      string         `json:"session_id"`
	WorkspaceID    string         `json:"workspace_id"`
	Title          string         `json:"title"`
	OnFire         string         `json:"on_fire"`
	Policy         string         `json:"policy"`
	TTL            int            `json:"ttl"`
	ExpiresAt      time.Time      `json:"expires_at"`
	State          string         `json:"state"`
	CallbackText   string         `json:"callback_text,omitempty"`
	DeliveryMode   string         `json:"delivery_mode,omitempty"`
	WatchSessionID string         `json:"watch_session_id,omitempty"`
	WatchCommandID string         `json:"watch_command_id,omitempty"`
	// BoundCommandID pins the latest input at registration when no command was supplied.
	BoundCommandID string `json:"bound_command_id,omitempty"`
	// ScheduleID names the schedule whose run this receipt delivers.
	ScheduleID string `json:"schedule_id,omitempty"`
}

// The signing key remains in the private catalog. Returned per-trigger tokens
// cannot authorize another trigger or any general daemon endpoint.
func (s *Store) callbackToken(ctx context.Context, id string) (string, error) {
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('trigger_signing_key',?) ON CONFLICT(key) DO NOTHING`, base64.RawURLEncoding.EncodeToString(seed)); err != nil {
		return "", err
	}
	var encoded string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='trigger_signing_key'`).Scan(&encoded); err != nil {
		return "", err
	}
	key, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	if len(key) != 32 {
		return "", errors.New("invalid trigger signing key")
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(id))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (s *Store) Trigger(ctx context.Context, id string) (Trigger, error) {
	var value Trigger
	var payload string
	err := s.db.QueryRowContext(ctx, `SELECT payload,state FROM triggers WHERE id=?`, id).Scan(&payload, &value.State)
	if err != nil {
		return value, err
	}
	state := value.State
	err = json.Unmarshal([]byte(payload), &value)
	value.State = state
	if value.DeliveryMode == "" {
		value.DeliveryMode = "queue"
	}
	return value, err
}

// Callbacks and session watches share delivery, expiry and authorization; the
// kind follows from whether a watched session is present.
func (s *Store) CreateTrigger(ctx context.Context, value Trigger) (Trigger, string, error) {
	if value.DeliveryMode == "" {
		value.DeliveryMode = "queue"
	}
	value.Kind = "callback"
	if value.WatchSessionID != "" {
		value.Kind = "session_watch"
	}
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	existing, err := s.Trigger(ctx, value.ID)
	if err == nil {
		if existing.SessionID != value.SessionID || existing.WorkspaceID != value.WorkspaceID || existing.Title != value.Title || existing.OnFire != value.OnFire || existing.Policy != value.Policy || existing.TTL != value.TTL || existing.DeliveryMode != value.DeliveryMode || existing.WatchSessionID != value.WatchSessionID || existing.WatchCommandID != value.WatchCommandID || existing.reviewKey() != value.reviewKey() {
			return value, "", fmt.Errorf("trigger call ID conflict")
		}
		token, err := s.callbackCredential(ctx, value)
		return existing, token, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return value, "", err
	}
	// Fired receipts remain the authority for paused queues and durable replay,
	// including after worker acknowledgement. Expiry only limits first delivery.
	if _, err = s.db.ExecContext(ctx, `DELETE FROM triggers WHERE state<>'fired' AND expires_at<? AND json_extract(payload,'$.review.version') IS NULL`, time.Now().Add(-7*24*time.Hour).Unix()); err != nil {
		return value, "", err
	}
	var count int
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM triggers WHERE session_id=? AND state='pending' AND expires_at>?`, value.SessionID, time.Now().Unix()).Scan(&count); err != nil {
		return value, "", err
	}
	if count >= 16 {
		return value, "", fmt.Errorf("at most 16 pending triggers per session")
	}
	value.State = "pending"
	payload, err := json.Marshal(value)
	if err != nil {
		return value, "", err
	}
	token, err := s.callbackCredential(ctx, value)
	if err != nil {
		return value, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return value, "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err = bindTask(ctx, tx, value); err != nil {
		return value, "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES(?,?,?,?,?,'pending')`, value.ID, value.SessionID, value.Kind, string(payload), value.ExpiresAt.Unix())
	if err != nil {
		return value, "", err
	}
	return value, token, tx.Commit()
}

func (s *Store) callbackCredential(ctx context.Context, value Trigger) (string, error) {
	if value.Kind != "callback" {
		return "", nil
	}
	return s.callbackToken(ctx, value.ID)
}

func (s *Store) PendingSessionWatches(ctx context.Context, target string) ([]Trigger, error) {
	query := `SELECT payload FROM triggers WHERE state='pending' AND kind='session_watch' AND expires_at>?`
	args := []any{time.Now().Unix()}
	if target != "" {
		query += " AND json_extract(payload,'$.watch_session_id')=?"
		args = append(args, target)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var values []Trigger
	for rows.Next() {
		var data string
		var value Trigger
		if err = rows.Scan(&data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (s *Store) AuthenticateCallback(ctx context.Context, id, token string) (Trigger, error) {
	value, err := s.Trigger(ctx, id)
	if err != nil || value.Kind != "callback" {
		return value, ErrTriggerUnavailable
	}
	expected, err := s.callbackToken(ctx, id)
	if err != nil {
		return value, err
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
		return Trigger{}, ErrTriggerUnavailable
	}
	return value, nil
}

// Consumption and queue insertion commit together. A lost HTTP response can be
// retried without adding another queue entry, even after daemon restart.
func (s *Store) FireTrigger(ctx context.Context, id, callbackText string, payload []byte) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var state, sessionID, storedPayload string
	var expiry int64
	if err = tx.QueryRowContext(ctx, `SELECT state,session_id,expires_at,payload FROM triggers WHERE id=?`, id).Scan(&state, &sessionID, &expiry, &storedPayload); err != nil {
		return false, err
	}
	var value Trigger
	if err := json.Unmarshal([]byte(storedPayload), &value); err != nil {
		return false, err
	}
	if state == "fired" {
		if value.CallbackText != callbackText {
			return false, ErrTriggerContentConflict
		}
		return false, nil
	}
	if state != "pending" || expiry <= time.Now().Unix() {
		return false, ErrTriggerUnavailable
	}
	if value.Review != nil {
		value.Review.FiredAt = time.Now().UTC()
		value.Review.State = "queued"
	} else if _, err = tx.ExecContext(ctx, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES(?,?,?,'trigger_queued')`, sessionID, "trigger:"+id, string(payload)); err != nil {
		return false, err
	}
	value.CallbackText, value.State = callbackText, "fired"
	encoded, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE triggers SET state='fired',payload=? WHERE id=?`, string(encoded), id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Store) CancelTrigger(ctx context.Context, sessionID, id string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE triggers SET state='cancelled' WHERE session_id=? AND id=? AND state='pending'`, sessionID, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrTriggerUnavailable
	}
	return err
}
func (s *Store) ListTriggers(ctx context.Context, sessionID string) ([]Trigger, error) {
	return s.listTriggers(ctx, sessionID, false, "")
}

func (s *Store) TriggerHistory(ctx context.Context, sessionID, targetID string) ([]Trigger, error) {
	return s.listTriggers(ctx, sessionID, true, targetID)
}

func (s *Store) listTriggers(ctx context.Context, sessionID string, history bool, targetID string) ([]Trigger, error) {
	now := time.Now().Unix()
	// Schedule receipts are listed with their schedule, not as notifications.
	query := `SELECT payload,state FROM triggers WHERE session_id=? AND kind<>'schedule' AND state='pending' AND expires_at>? ORDER BY expires_at`
	args := []any{sessionID, now}
	if history {
		// Bound decoded payloads while retaining every live notification and an
		// explicitly requested old receipt. All three branches stay session-scoped.
		query = `SELECT payload,state FROM triggers WHERE session_id=? AND kind<>'schedule' AND id IN (
			SELECT id FROM triggers WHERE session_id=? AND state='pending' AND expires_at>?
			UNION SELECT id FROM (SELECT id FROM triggers WHERE session_id=? AND kind<>'schedule' AND (state<>'pending' OR expires_at<=?) ORDER BY expires_at DESC,id LIMIT 100)
			UNION SELECT id FROM triggers WHERE session_id=? AND id=?
		) ORDER BY CASE WHEN state='pending' AND expires_at>? THEN 0 ELSE 1 END,expires_at DESC,id`
		args = []any{sessionID, sessionID, now, sessionID, now, sessionID, targetID, now}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanTriggers(rows)
}

func scanTriggers(rows *sql.Rows) ([]Trigger, error) {
	values := []Trigger{}
	for rows.Next() {
		var raw, state string
		if err := rows.Scan(&raw, &state); err != nil {
			return nil, err
		}
		var value Trigger
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, err
		}
		value.State = state
		if value.State == "pending" && !value.ExpiresAt.After(time.Now()) {
			value.State = "expired"
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// DeliverChildReport records an internal result without allocating a pending
// callback or issuing a credential. A round has a stable ID across retries.
func (s *Store) DeliverChildReport(ctx context.Context, value Trigger, payload []byte) error {
	value.Kind, value.State = "callback", "fired"
	existing, err := s.Trigger(ctx, value.ID)
	if err == nil {
		if existing.State == "fired" && existing.Kind == value.Kind && existing.SessionID == value.SessionID && existing.Policy == value.Policy && existing.CallbackText == value.CallbackText {
			return nil
		}
		return ErrTriggerContentConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.deliverFiredTrigger(ctx, value, payload)
}

func (s *Store) deliverFiredTrigger(ctx context.Context, value Trigger, payload []byte) error {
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
	if _, err = tx.ExecContext(ctx, `INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES(?,?,?,?,?,'fired')`, value.ID, value.SessionID, value.Kind, string(encoded), value.ExpiresAt.Unix()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES(?,?,?,'trigger_queued')`, value.SessionID, "trigger:"+value.ID, string(payload)); err != nil {
		return err
	}
	return tx.Commit()
}
