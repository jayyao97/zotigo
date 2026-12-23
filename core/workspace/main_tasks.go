package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Task versions are immutable. The input that created a revision can differ
// from the turn that sent a particular part of it to an executor.
type MainTask struct {
	Conversation    *ConversationTracking `json:"conversation,omitempty"`
	Title           string                `json:"task_title,omitempty"`
	CompletionMode  string                `json:"completion_mode,omitempty"`
	UserAction      string                `json:"user_action,omitempty"`
	ID              string                `json:"id"`
	Version         int                   `json:"version"`
	SourceTurn      string                `json:"source_turn"`
	Instruction     string                `json:"instruction,omitempty"`
	Goal            string                `json:"goal"`
	Acceptance      string                `json:"acceptance,omitempty"`
	Notify          bool                  `json:"notify,omitempty"`
	NotifyByDefault bool                  `json:"notify_by_default,omitempty"`
	NotifyWhen      string                `json:"notify_when,omitempty"`
	State           string                `json:"state"`
	CreatedAt       time.Time             `json:"created_at"`
	Operation       string                `json:"operation"`
}

func (t MainTask) Current(r *TriggerReview) bool {
	return r != nil && (r.Version == 0 || (t.ID == r.TaskID && t.Version == r.Version && t.State == "active"))
}

func (s *Store) TaskVersions(ctx context.Context, sessionID string, triggers []Trigger) (map[string][]MainTask, error) {
	result := make(map[string][]MainTask)
	var ids []string
	for _, tr := range triggers {
		if r := tr.Review; r != nil && r.Version > 0 {
			ids = append(ids, r.TaskID)
		}
	}
	if len(ids) == 0 {
		return result, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM main_tasks WHERE session_id=? AND id IN (SELECT value FROM json_each(?)) ORDER BY version DESC`, sessionID, string(raw))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data string
		var task MainTask
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &task); err != nil {
			return nil, err
		}
		result[task.ID] = append(result[task.ID], task)
	}
	return result, rows.Err()
}

func (s *Store) MainTask(ctx context.Context, sessionID, id string) (MainTask, error) {
	return latestTask(ctx, s.db, sessionID, id)
}

func latestTask(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, sessionID, id string) (MainTask, error) {
	var data string
	var task MainTask
	err := db.QueryRowContext(ctx, "SELECT payload FROM main_tasks WHERE session_id=? AND id=? ORDER BY version DESC LIMIT 1", sessionID, id).Scan(&data)
	if err != nil {
		return task, err
	}
	err = json.Unmarshal([]byte(data), &task)
	return task, err
}

func insertTask(ctx context.Context, tx *sql.Tx, sessionID string, task MainTask) error {
	data, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO main_tasks(session_id,id,version,payload) VALUES(?,?,?,?)", sessionID, task.ID, task.Version, string(data))
	return err
}

// Attach a watch to the expected revision or create its first revision in
// the same transaction. The caller holds operationMu during registration.
func bindTask(ctx context.Context, tx *sql.Tx, t Trigger) error {
	r := t.Review
	if r == nil || r.Version == 0 {
		return nil
	}
	current, err := latestTask(ctx, tx, t.SessionID, r.TaskID)
	if errors.Is(err, sql.ErrNoRows) && t.NewTask != nil && r.Version == 1 && t.NewTask.ID == r.TaskID {
		return insertTask(ctx, tx, t.SessionID, *t.NewTask)
	}
	if err != nil {
		return err
	}
	if current.Conversation != nil || !current.Current(r) {
		return ErrConflict
	}
	return nil
}

// Include whole user-acceptance groups so one verified target can't stand
// in for siblings that are still under review. Other open tasks need a
// pending worker, a problem, a revision awaiting work or an undelivered report. Dynamic
// pause/offline state is only available from the daemon registry.
func (s *Store) AttentionReceipts(ctx context.Context, sessionID string) ([]Trigger, error) {
	rows, err := s.db.QueryContext(ctx, `
 SELECT tr.payload,tr.state FROM triggers tr
 JOIN main_tasks t ON t.session_id=tr.session_id AND t.id=json_extract(tr.payload,'$.review.task_id')
 AND t.version=json_extract(tr.payload,'$.review.version')
 WHERE tr.session_id=? AND tr.kind<>'schedule'
 AND json_extract(t.payload,'$.state')='active'
 AND NOT EXISTS (SELECT 1 FROM main_tasks n WHERE n.session_id=t.session_id AND n.id=t.id AND n.version>t.version)
 AND (json_extract(t.payload,'$.completion_mode')='user' OR
 (tr.state IN ('pending','fired') AND (tr.state='pending' OR json_extract(tr.payload,'$.review.notification')='pending'
 OR json_extract(tr.payload,'$.review.state') IN ('failed','interrupted')
 OR json_extract(tr.payload,'$.review.verdict') IN ('blocked','needs_user','uncertain','partial')
 OR (json_extract(tr.payload,'$.review.followup') IS NULL AND json_extract(tr.payload,'$.review.outcome') IN ('turn_failed','turn_interrupted')))))
 UNION ALL
 SELECT tr.payload,tr.state FROM main_tasks t JOIN triggers tr ON tr.id=(
   SELECT x.id FROM triggers x WHERE x.session_id=t.session_id AND x.kind<>'schedule'
   AND json_extract(x.payload,'$.review.task_id')=t.id LIMIT 1)
 WHERE t.session_id=?1 AND t.version>1 AND json_extract(t.payload,'$.state')='active'
 AND NOT EXISTS (SELECT 1 FROM main_tasks n WHERE n.session_id=t.session_id AND n.id=t.id AND n.version>t.version)
 AND NOT EXISTS (SELECT 1 FROM triggers x WHERE x.session_id=t.session_id AND x.kind<>'schedule'
   AND json_extract(x.payload,'$.review.task_id')=t.id AND json_extract(x.payload,'$.review.version')=t.version)`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanTriggers(rows)
}

// RelatedTask describes the assignment to this executor. A later revision
// assigned elsewhere must not replace its goal or keep the old assignment open.
type RelatedTask struct {
	MainTask
	Status string `json:"related_status"`
}

// Use the same precedence for the related-task list and @ suggestions.
const receiptPriority = `max(CASE
 WHEN state IN ('cancelled','expired') OR json_extract(r,'$.state') IN ('cancelled','expired') THEN 0
 WHEN json_extract(r,'$.state') IN ('failed','interrupted')
   OR json_extract(r,'$.verdict') IN ('needs_user','partial','blocked','uncertain')
   OR (json_extract(r,'$.followup') IS NULL AND json_extract(r,'$.outcome') IN ('turn_failed','turn_interrupted')) THEN 4
 WHEN state='pending' THEN 3
 WHEN json_extract(r,'$.state')='recorded' THEN 2
 WHEN json_extract(r,'$.state')='reviewed' AND json_extract(r,'$.verdict')='verified' THEN 1
 ELSE 3 END)`

// RelatedTasks groups before filtering and paging. A completed receipt cannot
// hide unfinished work on the same revision. Read totals and rows together so
// an empty page after a status change still returns the correct count.
func (s *Store) RelatedTasks(ctx context.Context, mainID, target, filter string, limit, offset int) ([]RelatedTask, int, error) {
	rows, err := s.db.QueryContext(ctx, `WITH receipts AS (
 SELECT state, json_extract(payload,'$.review') AS r
 FROM triggers WHERE session_id=?1 AND kind='session_watch' AND json_extract(payload,'$.watch_session_id')=?2
 ), assignments AS (
 SELECT json_extract(r,'$.task_id') AS task,json_extract(r,'$.version') AS revision,
 `+receiptPriority+` AS priority
 FROM receipts GROUP BY task, revision
 UNION ALL SELECT m.id,m.version,`+conversationPriority+` FROM main_tasks m
 WHERE m.session_id=?1 AND m.id GLOB 'task_chat_*' AND json_extract(m.payload,'$.conversation.session')=?2 AND `+visibleConversation+`
 ), latest AS (
 SELECT *, row_number() OVER (PARTITION BY task ORDER BY revision DESC) AS rank FROM assignments
 ), classified AS (
 SELECT m.id,m.payload,json_extract(m.payload,'$.created_at') AS created,
 CASE WHEN json_extract(current.payload,'$.state') IN ('closed','cancelled') THEN json_extract(current.payload,'$.state')
 WHEN current.version>m.version THEN 'superseded'
 WHEN priority=1 AND json_extract(current.payload,'$.completion_mode')='user' THEN 'attention'
 WHEN priority=4 THEN 'attention' WHEN priority=3 THEN 'progress'
 WHEN priority=2 THEN 'recorded' WHEN priority=1 THEN 'verified' ELSE 'ended' END AS status
 FROM latest l JOIN main_tasks m ON m.session_id=?1 AND m.id=l.task AND m.version=l.revision
 JOIN main_tasks current ON current.session_id=m.session_id AND current.id=m.id
 AND current.version=(SELECT max(version) FROM main_tasks WHERE session_id=m.session_id AND id=m.id)
 WHERE l.rank=1
 ), filtered AS (
 SELECT * FROM classified WHERE ?3='all' OR (?3='open')=(status IN ('progress','attention'))
 ), page AS (
 SELECT * FROM filtered ORDER BY created DESC,id LIMIT ?4 OFFSET ?5
 )
 SELECT total,coalesce(page.payload,''),coalesce(page.status,'')
 FROM (SELECT count(*) AS total FROM filtered) LEFT JOIN page ON true ORDER BY page.created DESC,page.id`, mainID, target, filter, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var result []RelatedTask
	var total int
	for rows.Next() {
		var payload, status string
		if err = rows.Scan(&total, &payload, &status); err != nil {
			return nil, 0, err
		}
		if payload == "" {
			continue
		}
		var m MainTask
		if err = json.Unmarshal([]byte(payload), &m); err != nil {
			return nil, 0, err
		}
		result = append(result, RelatedTask{MainTask: MainTask{ID: m.ID, Version: m.Version, Title: m.Title, Goal: m.Goal, SourceTurn: m.SourceTurn, State: m.State, CreatedAt: m.CreatedAt}, Status: status})
	}
	return result, total, rows.Err()
}

// TaskReceipts retrieves all generations, including superseded executions
// whose cost must remain attributable to their original task.
func (s *Store) TaskReceipts(ctx context.Context, sessionID, id string) ([]Trigger, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload,state FROM triggers WHERE session_id=? AND kind<>'schedule' AND json_extract(payload,'$.review.task_id')=?`, sessionID, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanTriggers(rows)
}

// ReviseMainTask uses optimistic concurrency. Replaying the same tool call
// returns its revision without reviving old watches or resubmitting work.
func (s *Store) ReviseMainTask(ctx context.Context, sessionID string, next MainTask) (MainTask, error) {
	return s.reviseTask(ctx, sessionID, next, false)
}

// ManageMainTask records a user decision without executing any work. A reopened
// task starts a fresh revision so previous workers cannot revive old watches.
func (s *Store) ManageMainTask(ctx context.Context, sessionID, id string, version int, action string) (MainTask, error) {
	if version < 1 || (action != "complete" && action != "close" && action != "reopen") {
		return MainTask{}, ErrConflict
	}
	next := MainTask{ID: id, Version: version + 1, CreatedAt: time.Now().UTC(), Operation: "user:" + action, UserAction: action, State: "closed"}
	if action == "reopen" {
		next.State = "active"
	}
	return s.reviseTask(ctx, sessionID, next, true)
}

func (s *Store) reviseTask(ctx context.Context, sessionID string, next MainTask, user bool) (MainTask, error) {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MainTask{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Check eligibility before replaying a prior operation as well as before
	// accepting a new decision. Archived conversations must stay hidden.
	if strings.HasPrefix(next.ID, "task_chat_") {
		var visible bool
		err = tx.QueryRowContext(ctx, "SELECT "+visibleConversation+" FROM main_tasks m WHERE m.session_id=? AND m.id=? ORDER BY m.version DESC LIMIT 1", sessionID, next.ID).Scan(&visible)
		if err != nil {
			return MainTask{}, err
		}
		if !visible {
			return MainTask{}, ErrConflict
		}
	}
	var data string
	err = tx.QueryRowContext(ctx, "SELECT payload FROM main_tasks WHERE session_id=? AND id=? AND version=?", sessionID, next.ID, next.Version).Scan(&data)
	if err == nil {
		var old MainTask
		if err = json.Unmarshal([]byte(data), &old); err != nil {
			return MainTask{}, err
		}
		if !user && old.Operation == next.Operation {
			return old, nil
		}
		return MainTask{}, ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return MainTask{}, err
	}
	current, err := latestTask(ctx, tx, sessionID, next.ID)
	if err != nil {
		return MainTask{}, err
	}
	expected := "active"
	if user && next.UserAction == "reopen" {
		expected = "closed"
	}
	if current.Version+1 != next.Version || current.State != expected {
		return MainTask{}, ErrConflict
	}
	if user {
		next.SourceTurn = current.SourceTurn
		next.Notify, next.NotifyWhen, next.NotifyByDefault = current.Notify, current.NotifyWhen, current.NotifyByDefault
	}
	if current.Conversation != nil {
		if next.Notify || next.CompletionMode != "" {
			return MainTask{}, ErrConflict
		}
		info := *current.Conversation
		if next.State == "active" {
			info.Status, info.Summary = "progress", ""
		}
		next.Conversation = &info
	}
	if next.Title == "" {
		next.Title = current.Title
	}
	if next.CompletionMode == "" {
		next.CompletionMode = current.CompletionMode
	}
	if user || next.State != "active" {
		next.Goal = current.Goal
		next.Acceptance = current.Acceptance
	}
	if err = insertTask(ctx, tx, sessionID, next); err != nil {
		return MainTask{}, err
	}
	return next, tx.Commit()
}

// AttentionLink contains navigation metadata only. Never index prompts,
// tool arguments, private summaries or channel messages for autocomplete.
type AttentionLink struct {
	Session   string `json:"session,omitempty"`
	Task      string `json:"task,omitempty"`
	Title     string `json:"title"`
	Through   int64  `json:"through,omitempty"`
	Unread    bool   `json:"unread,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Status    string `json:"related_status,omitempty"`
}

func (s *Store) AttentionLinks(ctx context.Context, mainID, term string, tasks bool) ([]AttentionLink, error) {
	query := `SELECT s.id,'',coalesce(nullif(o.title,''),s.id),coalesce(r.completed_sequence,0),coalesce(r.version>r.read_version,0),coalesce(w.title,'')
 FROM sessions s LEFT JOIN session_read_state r ON r.session_id=s.id ` + contextJoins + `
 WHERE s.id<>? AND ` + contextEligible + ` AND NOT EXISTS (
 SELECT 1 FROM json_each(?) WHERE instr(zotigo_lower(coalesce(o.title,'')||' '||s.id||' '||coalesce(w.title,'')),value)=0
 ) ORDER BY o.activity_at DESC,s.id LIMIT 60`
	if tasks {
		query = `SELECT '',m.id,json_extract(m.payload,'$.goal'),0,0,'' FROM main_tasks m
 WHERE m.session_id=? AND ` + visibleConversation + ` AND instr(lower(json_extract(m.payload,'$.goal')||' '||m.id),lower(?))>0
 AND NOT EXISTS(SELECT 1 FROM main_tasks n WHERE n.session_id=m.session_id AND n.id=m.id AND n.version>m.version)
 ORDER BY json_extract(m.payload,'$.created_at') DESC,m.id LIMIT 40`
	} else {
		words, err := json.Marshal(strings.Fields(strings.ToLower(term)))
		if err != nil {
			return nil, err
		}
		term = string(words)
	}
	rows, err := s.db.QueryContext(ctx, query, mainID, term)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var links []AttentionLink
	for rows.Next() {
		var l AttentionLink
		if err = rows.Scan(&l.Session, &l.Task, &l.Title, &l.Through, &l.Unread, &l.Workspace); err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

// TaskMentions adds receipt status only for autocomplete. Keep the normal
// attention refresh cheap and omit private task instructions and review text.
func (s *Store) TaskMentions(ctx context.Context, mainID, term string) ([]AttentionLink, error) {
	terms := strings.Fields(strings.ToLower(term))
	words, err := json.Marshal(terms)
	if err != nil {
		return nil, err
	}
	// Probe idx_trigger_task for each matching latest revision. Rank before
	// applying the cap so newer completed work cannot bury unresolved work.
	// Unary + strips c.id's TEXT affinity so SQLite can use the second
	// index column (the affinity-less json_extract expression) as well.
	rows, err := s.db.QueryContext(ctx, `WITH candidates AS MATERIALIZED (
 SELECT m.id,m.version,coalesce(json_extract(m.payload,'$.task_title'),json_extract(m.payload,'$.goal')) AS goal,
 json_extract(m.payload,'$.completion_mode') AS completion_mode,
 CASE WHEN m.id GLOB 'task_chat_*' THEN `+conversationPriority+` END AS tracking_priority,
 json_extract(m.payload,'$.state') AS task_state,json_extract(m.payload,'$.created_at') AS created
 FROM main_tasks m WHERE m.session_id=?1 AND `+visibleConversation+`
 AND NOT EXISTS(SELECT 1 FROM main_tasks n WHERE n.session_id=m.session_id AND n.id=m.id AND n.version>m.version)
 AND (?3 OR json_extract(m.payload,'$.state') NOT IN ('closed','cancelled'))
 AND NOT EXISTS(SELECT 1 FROM json_each(?2) WHERE instr(zotigo_lower(coalesce(json_extract(m.payload,'$.task_title'),'')||' '||json_extract(m.payload,'$.goal')||' '||m.id),value)=0)
 ), receipts AS (
 SELECT c.id,tr.state,json_extract(tr.payload,'$.review') AS r
 FROM candidates c CROSS JOIN triggers tr
 WHERE tr.session_id=?1 AND tr.kind<>'schedule'
 AND json_extract(tr.payload,'$.review.task_id')=+c.id AND json_extract(tr.payload,'$.review.version')=c.version
 ), assignments AS (
 SELECT id, max(`+receiptPriority+`,max(CASE WHEN state NOT IN ('cancelled','expired')
 AND json_extract(r,'$.state') NOT IN ('cancelled','expired')
 AND json_extract(r,'$.notification')='pending' THEN 4 ELSE 0 END)) AS priority
 FROM receipts GROUP BY id
 ), classified AS (
 SELECT c.id,c.goal,c.created,CASE WHEN task_state IN ('closed','cancelled') THEN task_state
 WHEN priority=1 AND completion_mode='user' THEN 'attention'
 WHEN priority=4 THEN 'attention' WHEN priority=3 THEN 'progress'
 WHEN priority=2 THEN 'recorded' WHEN priority=1 THEN 'verified'
 WHEN priority=0 THEN 'ended' ELSE 'awaiting' END AS status
 FROM candidates c LEFT JOIN (SELECT * FROM assignments UNION ALL SELECT id,tracking_priority FROM candidates WHERE tracking_priority IS NOT NULL) a ON a.id=c.id
 )
 SELECT id,goal,status FROM classified ORDER BY
 CASE WHEN status IN ('attention','awaiting') THEN 0 WHEN status='progress' THEN 1
 WHEN status IN ('recorded','verified') THEN 2 ELSE 3 END,created DESC,id LIMIT 40`, mainID, string(words), len(terms) > 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var links []AttentionLink
	for rows.Next() {
		var link AttentionLink
		if err := rows.Scan(&link.Task, &link.Title, &link.Status); err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, rows.Err()
}
