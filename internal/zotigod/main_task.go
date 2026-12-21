package zotigod

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// An explicitly empty or null condition must never become an unconditional report.
type reportCondition string

func (condition *reportCondition) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) != nil || strings.TrimSpace(text) == "" || len(text) > 512 {
		return errors.New("notify_when must be a nonempty condition up to 512 bytes")
	}
	*condition = reportCondition(text)
	return nil
}

type taskInput struct {
	TaskID      string          `json:"task_id,omitempty"`
	TaskVersion int             `json:"task_version,omitempty"`
	TaskKey     string          `json:"task_key,omitempty"`
	TaskGoal    string          `json:"task_goal,omitempty"`
	Acceptance  string          `json:"acceptance,omitempty"`
	Notify      bool            `json:"notify,omitempty"`
	NotifyWhen  reportCondition `json:"notify_when,omitempty"`
}

func (in taskInput) validNotification() bool {
	return in.NotifyWhen == "" || in.Notify
}

func newTaskID(c sessionToolCaller, callID, group string) string {
	key := "call:" + callID
	if group != "" {
		key = "group:" + group
	}
	return "task_" + toolDigest(c.SessionID, c.TurnID, key)[:24]
}

// Grouped parts share one report. The caller holds the source workspace
// lock through dispatch and watch registration. Omission inherits the group
// choice, but never discard an explicit restriction on a later part.
func (h *handler) checkGroupReport(ctx context.Context, c sessionToolCaller, req wire.RuntimeToolRequest, in taskInput) error {
	if in.TaskKey == "" {
		return nil
	}
	task, err := h.catalog.MainTask(ctx, c.SessionID, newTaskID(c, req.CallID, in.TaskKey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if task.State != "active" || task.Version != 1 {
		return errors.New("task group changed; refresh list_triggers before dispatch")
	}
	var choice struct {
		Notify *bool `json:"notify"`
	}
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &choice); err != nil {
			return err
		}
	}
	if (choice.Notify != nil && *choice.Notify != task.Notify) || (in.NotifyWhen != "" && string(in.NotifyWhen) != task.NotifyWhen) {
		return errors.New("notify or notify_when conflicts with the task group; use update_task for an authorized change or a different task_key for separate work")
	}
	return nil
}

func (h *handler) validateTask(ctx context.Context, c sessionToolCaller, in taskInput) error {
	if in == (taskInput{}) {
		return nil
	}
	if c.SessionID != workerbase.MainSessionID || requireLocalUserTurn(c) != nil || !h.mainEnabled() {
		return errors.New("task tracking requires local Main Agent input")
	}
	if !in.validNotification() {
		return errors.New("notify_when requires notify=true and a nonempty condition up to 512 bytes")
	}
	if len(in.TaskGoal) > 2048 || len(in.Acceptance) > 1024 || len(in.TaskKey) > 100 || (in.TaskKey != "" && strings.TrimSpace(in.TaskKey) == "") {
		return errors.New("invalid task goal, acceptance or key length")
	}
	if in.TaskID == "" && in.TaskVersion == 0 {
		return nil
	}
	if in.TaskID == "" || in.TaskVersion < 1 || in.TaskGoal != "" || in.TaskKey != "" || in.Acceptance != "" || in.Notify {
		return errors.New("attach with task_id and task_version only; use update_task to change goals")
	}
	t, err := h.catalog.MainTask(ctx, c.SessionID, in.TaskID)
	if err != nil || t.State != "active" || t.Version != in.TaskVersion {
		return errors.New("unknown, closed or outdated task; refresh list_triggers before dispatch")
	}
	return nil
}

func initTask(c sessionToolCaller, req wire.RuntimeToolRequest, in followUpInput, tr *workspace.Trigger) {
	now := time.Now().UTC()
	r := &workspace.TriggerReview{TaskID: in.TaskID, Version: in.TaskVersion, SourceTurn: c.TurnID, CreatedAt: now, State: "waiting"}
	tr.Review = r
	if in.TaskID != "" {
		return
	}
	r.TaskID = newTaskID(c, req.CallID, in.TaskKey)
	r.Version = 1
	goal := strings.TrimSpace(in.TaskGoal)
	if goal == "" {
		goal = reviewText(in.OnFire, 2048)
	}
	tr.NewTask = &workspace.MainTask{ID: r.TaskID, Version: 1, Goal: goal, Acceptance: in.Acceptance, Notify: in.Notify, NotifyByDefault: in.notifyByDefault, NotifyWhen: string(in.NotifyWhen), State: "active", SourceTurn: c.TurnID, Instruction: c.Instruction, CreatedAt: now, Operation: tr.ID}
}

// External callback bodies are only returned for an explicit lookup by the
// local Main Agent. General trigger history never forwards callback bodies.
func (h *handler) mainTaskDetails(ctx context.Context, sessionID, id string) (any, error) {
	task, err := h.catalog.MainTask(ctx, sessionID, id)
	if err != nil {
		return nil, err
	}
	receipts, err := h.catalog.TaskReceipts(ctx, sessionID, id)
	if err != nil {
		return nil, err
	}
	active, err := h.activeReviewSources(ctx, receipts)
	if err != nil {
		return nil, err
	}
	var results []map[string]any
	for _, t := range receipts {
		if !task.Current(t.Review) || !visibleReview(t, active) {
			continue
		}
		item := map[string]any{"trigger_id": t.ID, "session_id": t.WatchSessionID, "state": t.State, "review_state": t.Review.State, "target_turn": t.Review.TargetTurn, "outcome": t.Review.Outcome, "verdict": t.Review.Verdict, "summary": reviewText(t.Review.Summary, 1024)}
		if t.Review.Error != "" {
			item["review_error"] = t.Review.Error
		}
		if t.Review.Followup != nil {
			item["followup"] = t.Review.Followup
		}
		if t.Review.Notification != "" {
			item["notification"] = t.Review.Notification
		}
		if t.Kind == "callback" && t.State == "fired" {
			item["untrusted_callback"] = reviewText(t.CallbackText, 2048)
		}
		results = append(results, item)
	}
	return map[string]any{"task_id": id, "task_version": task.Version, "state": task.State, "goal": task.Goal, "acceptance": task.Acceptance, "notify": task.Notify, "notify_when": task.NotifyWhen, "items": results}, nil
}

func (h *handler) taskReceipt(ctx context.Context, tr workspace.Trigger, out map[string]any) map[string]any {
	if r := tr.Review; r != nil && r.Version > 0 {
		settings := h.mainSettings()
		eligible := settings.allowsReview(r.CreatedAt)
		out["review_enabled"] = eligible
		out["task_id"] = r.TaskID
		out["task_version"] = r.Version
		// Attachments and grouped calls inherit the persisted task choice.
		task, err := h.catalog.MainTask(ctx, tr.SessionID, r.TaskID)
		if err != nil || !task.Current(r) {
			out["notification_status"] = "unavailable"
			out["notification_hint"] = "Automatic reporting could not be confirmed. Tell the user to check the board. Do not resubmit."
			return out
		}
		out["notify"] = task.Notify
		if task.NotifyWhen != "" {
			out["notify_when"] = task.NotifyWhen
		}
		switch {
		case !task.Notify:
			out["notification_status"] = "not_requested"
		case !eligible:
			out["notification_status"] = "review_disabled"
			out["notification_hint"] = "Board only. Tell the user automatic review is off or this task predates opt-in. Enable Settings > Main Agent > Review results automatically for future tasks. Do not resubmit this task."
		case task.NotifyWhen != "":
			out["notification_status"] = "conditional"
		default:
			out["notification_status"] = "requested"
			if task.NotifyByDefault {
				out["notification_hint"] = "Automatic review may skip a duplicate verified result already acknowledged by the user in the delegated turn."
			}
		}
	}
	return out
}

func (h *handler) updateMainTask(ctx context.Context, c sessionToolCaller, req wire.RuntimeToolRequest) (workspace.MainTask, error) {
	var in struct {
		taskInput
		NotifyOverride *bool  `json:"notify"`
		Action         string `json:"action"`
	}
	var empty workspace.MainTask
	if c.SessionID != workerbase.MainSessionID || requireLocalUserTurn(c) != nil || !h.mainEnabled() {
		return empty, errors.New("requires local Main Agent input")
	}
	if err := decodeSessionToolArguments(req.Arguments, &in); err != nil {
		return empty, err
	}
	if in.TaskID == "" || in.TaskVersion < 1 || in.TaskKey != "" || len(in.TaskGoal) > 2048 || len(in.Acceptance) > 1024 {
		return empty, errors.New("invalid task revision")
	}
	current, err := h.catalog.MainTask(ctx, c.SessionID, in.TaskID)
	if err != nil {
		return empty, err
	}
	in.Notify = current.Notify
	if in.NotifyOverride != nil {
		in.Notify = *in.NotifyOverride
	}
	if in.Notify && in.NotifyWhen == "" {
		in.NotifyWhen = reportCondition(current.NotifyWhen)
	}
	if !in.validNotification() {
		return empty, errors.New("invalid task notification condition")
	}
	state := "active"
	switch in.Action {
	case "revise":
		if strings.TrimSpace(in.TaskGoal) == "" {
			return empty, errors.New("provide the complete replacement goal and acceptance criteria")
		}
	case "cancel":
		state = "cancelled"
	case "close":
		state = "closed"
	default:
		return empty, errors.New("choose revise, cancel or close")
	}
	byDefault := current.NotifyByDefault && in.NotifyOverride == nil && in.NotifyWhen == ""
	next := workspace.MainTask{NotifyByDefault: byDefault, ID: in.TaskID, Version: in.TaskVersion + 1, State: state, Goal: in.TaskGoal, Acceptance: in.Acceptance, Notify: in.Notify, NotifyWhen: string(in.NotifyWhen), Instruction: c.Instruction, SourceTurn: c.TurnID, CreatedAt: time.Now().UTC(), Operation: toolDigest(c.TurnID, req.CallID, string(req.Arguments))}
	saved, err := h.catalog.ReviseMainTask(ctx, c.SessionID, next)
	saved.Instruction, saved.Operation = "", ""
	return saved, err
}
