package zotigod

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type taskInput struct {
	TaskID      string `json:"task_id,omitempty"`
	TaskVersion int    `json:"task_version,omitempty"`
	TaskKey     string `json:"task_key,omitempty"`
	TaskGoal    string `json:"task_goal,omitempty"`
	Acceptance  string `json:"acceptance,omitempty"`
	Notify      bool   `json:"notify,omitempty"`
	NotifyWhen  string `json:"notify_when,omitempty"`
}

func (in taskInput) validNotification() bool {
	return in.NotifyWhen == "" || (in.Notify && len(in.NotifyWhen) <= 512 && strings.TrimSpace(in.NotifyWhen) != "")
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
	key := "call:" + req.CallID
	if in.TaskKey != "" {
		key = "group:" + in.TaskKey
	}
	r.TaskID = "task_" + toolDigest(c.SessionID, c.TurnID, key)[:24]
	r.Version = 1
	goal := strings.TrimSpace(in.TaskGoal)
	if goal == "" {
		goal = reviewText(in.OnFire, 2048)
	}
	tr.NewTask = &workspace.MainTask{ID: r.TaskID, Version: 1, Goal: goal, Acceptance: in.Acceptance, Notify: in.Notify, NotifyWhen: in.NotifyWhen, State: "active", SourceTurn: c.TurnID, Instruction: c.Instruction, CreatedAt: now, Operation: tr.ID}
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
		item := map[string]any{"trigger_id": t.ID, "session_id": t.WatchSessionID, "state": t.State, "review_state": t.Review.State, "target_turn": t.Review.TargetTurn, "verdict": t.Review.Verdict, "summary": reviewText(t.Review.Summary, 1024)}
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

func (h *handler) taskReceipt(tr workspace.Trigger, out map[string]any) map[string]any {
	if r := tr.Review; r != nil && r.Version > 0 {
		settings := h.mainSettings()
		out["review_enabled"] = settings.ReviewEnabled && !r.CreatedAt.Before(settings.ReviewSince)
		out["task_id"] = r.TaskID
		out["task_version"] = r.Version
	}
	return out
}

func (h *handler) updateMainTask(ctx context.Context, c sessionToolCaller, req wire.RuntimeToolRequest) (workspace.MainTask, error) {
	var in struct {
		taskInput
		Action string `json:"action"`
	}
	var empty workspace.MainTask
	if c.SessionID != workerbase.MainSessionID || requireLocalUserTurn(c) != nil || !h.mainEnabled() {
		return empty, errors.New("requires local Main Agent input")
	}
	if err := decodeSessionToolArguments(req.Arguments, &in); err != nil {
		return empty, err
	}
	if in.TaskID == "" || in.TaskVersion < 1 || in.TaskKey != "" || len(in.TaskGoal) > 2048 || len(in.Acceptance) > 1024 || !in.validNotification() {
		return empty, errors.New("invalid task revision")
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
	next := workspace.MainTask{ID: in.TaskID, Version: in.TaskVersion + 1, State: state, Goal: in.TaskGoal, Acceptance: in.Acceptance, Notify: in.Notify, NotifyWhen: in.NotifyWhen, Instruction: c.Instruction, SourceTurn: c.TurnID, CreatedAt: time.Now().UTC(), Operation: toolDigest(c.TurnID, req.CallID, string(req.Arguments))}
	saved, err := h.catalog.ReviseMainTask(ctx, c.SessionID, next)
	saved.Instruction, saved.Operation = "", ""
	return saved, err
}
