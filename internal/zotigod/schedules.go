package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

const scheduleTickInterval = 15 * time.Second

// schedulePrompt frames a scheduled run so the model does not mistake it for
// a message the user just typed. The same text is rebuilt from the receipt to
// authorize replay.
func schedulePrompt(title, scheduleID string, at time.Time, instruction string) string {
	return "Scheduled task run. This input comes from a schedule the user created, not a message they just typed, and nobody may be watching live. Carry out the instruction within the authorization the user gave for the schedule.\n\n" +
		"Schedule: " + title + " (" + scheduleID + ")\nScheduled time: " + at.UTC().Format(time.RFC3339) + "\n\nInstruction:\n" + instruction
}

func scheduleOrigin(scheduleID, title string) *protocol.RequestContext {
	return &protocol.RequestContext{Source: protocol.RequestSourceSchedule, ExternalMessageID: scheduleID, ConversationName: title, Actor: protocol.RequestActor{ID: scheduleID, Role: "automation"}}
}

type scheduleInput struct {
	ScheduleID      string     `json:"schedule_id"`
	Title           *string    `json:"title"`
	Prompt          *string    `json:"prompt"`
	At              *time.Time `json:"at"`
	Cron            *string    `json:"cron"`
	Timezone        *string    `json:"timezone"`
	Target          string     `json:"target"`
	Agent           string     `json:"agent"`
	Profile         string     `json:"profile"`
	Model           string     `json:"model"`
	ReasoningEffort string     `json:"reasoning_effort"`
	State           string     `json:"state"`
}

// onlyPauses reports an edit that can only stop future runs.
func (input scheduleInput) onlyPauses() bool {
	return input.Title == nil && input.Prompt == nil && input.At == nil && input.Cron == nil && input.Timezone == nil &&
		!input.runtimeChanged() && (input.State == "" || input.State == "paused")
}

func sameSchedulePolicy(value workspace.Schedule, stored *session.Session) bool {
	var config session.PromptConfig
	if len(value.PromptConfig) > 0 && json.Unmarshal(value.PromptConfig, &config) != nil {
		return false
	}
	return value.ApprovalPolicy == string(stored.ApprovalPolicy) && config == stored.PromptConfig
}

func (input scheduleInput) runtimeChanged() bool {
	return input.Agent != "" || input.Profile != "" || input.Model != "" || input.ReasoningEffort != ""
}

// apply copies the editable fields and validates the result.
func (input scheduleInput) apply(value *workspace.Schedule, now time.Time) error {
	if input.Title != nil {
		value.Title = strings.TrimSpace(*input.Title)
	}
	if input.Prompt != nil {
		value.Prompt = strings.TrimSpace(*input.Prompt)
	}
	if input.At != nil || input.Cron != nil {
		value.At, value.Cron, value.Timezone = nil, "", ""
		if input.At != nil {
			value.At = input.At
		}
		if input.Cron != nil {
			value.Cron = *input.Cron
		}
	}
	if input.Timezone != nil {
		value.Timezone = *input.Timezone
	}
	switch input.State {
	case "":
	case "active", "paused":
		value.State = input.State
	default:
		return errors.New("state must be active or paused")
	}
	// A one-line title keeps the framed run text unambiguous for clients.
	if strings.ContainsFunc(value.Title, unicode.IsControl) {
		return errors.New("title must be a single line")
	}
	if value.Title == "" || len(value.Title) > 200 || value.Prompt == "" || len(value.Prompt) > 8192 {
		return errors.New("require title (1–200 bytes) and prompt (1–8192 bytes)")
	}
	return value.ValidateTiming(now)
}

// resolveScheduleRuntime fixes the runtime for new sessions at creation, so a
// later change of the workspace default profile does not change the schedule.
func (h *handler) resolveScheduleRuntime(ctx context.Context, value *workspace.Schedule, root string, input scheduleInput) error {
	child := newSession(root, value.Profile)
	child.Agent, child.Model, child.ReasoningEffort = value.Agent, value.Model, value.ReasoningEffort
	if child.Agent == "" {
		child.Agent = "zotigo"
	}
	in := sessionToolWriteInput{Agent: input.Agent, Profile: input.Profile, Model: input.Model, ReasoningEffort: input.ReasoningEffort}
	if !input.runtimeChanged() {
		// Force validation against the destination workspace configuration.
		in.Agent = child.Agent
		if child.Agent == "zotigo" {
			in.Profile = child.ProfileName
		} else {
			in.Model, in.ReasoningEffort = child.Model, child.ReasoningEffort
		}
	}
	if err := h.selectToolRuntime(ctx, &child, in, root); err != nil {
		return err
	}
	value.Agent, value.Profile, value.Model, value.ReasoningEffort = child.Agent, child.ProfileName, child.Model, child.ReasoningEffort
	return nil
}

func defaultScheduleRuntime(stored *session.Session) workspace.Schedule {
	value := workspace.Schedule{Agent: stored.Agent, Model: stored.Model, ReasoningEffort: stored.ReasoningEffort, ApprovalPolicy: string(stored.ApprovalPolicy)}
	if stored.Agent == "zotigo" {
		value.Profile, value.Model, value.ReasoningEffort = stored.ProfileName, "", ""
	}
	value.PromptConfig, _ = json.Marshal(stored.PromptConfig)
	return value
}

func scheduleView(value workspace.Schedule) map[string]any {
	target := "new_session"
	if value.SessionID != "" {
		target = "this_session"
	}
	view := map[string]any{
		"id": value.ID, "workspace_id": value.WorkspaceID, "target": target, "title": value.Title, "prompt": value.Prompt,
		"state": value.State, "created_at": value.CreatedAt, "updated_at": value.UpdatedAt, "runs": value.Runs,
	}
	if value.Runs == nil {
		view["runs"] = []workspace.ScheduleRun{}
	}
	optional := map[string]string{
		"session_id": value.SessionID, "cron": value.Cron, "timezone": value.Timezone, "paused_reason": value.PausedReason,
		"created_by_session_id": value.CreatedBySessionID, "agent": value.Agent, "profile": value.Profile, "model": value.Model,
		"reasoning_effort": value.ReasoningEffort, "approval_policy": value.ApprovalPolicy,
	}
	for key, item := range optional {
		if item != "" {
			view[key] = item
		}
	}
	if value.At != nil {
		view["at"] = value.At
	}
	if value.NextRunAt != nil {
		view["next_run_at"] = value.NextRunAt
	}
	return view
}

// scheduleViews reports where queued runs are now: a run into a session
// stays "queued" in the record, but its input may have since been delivered
// or removed from the queue.
func (h *handler) scheduleViews(ctx context.Context, values []workspace.Schedule) ([]map[string]any, error) {
	items := make([]map[string]any, 0, len(values))
	for _, value := range values {
		for i, run := range value.Runs {
			if run.Status != "queued" || run.CommandID == "" {
				continue
			}
			row, err := h.catalog.QueuedInputByID(ctx, run.SessionID, run.CommandID)
			if err != nil {
				return nil, err
			}
			switch {
			case row == nil || row.State == "sent":
				value.Runs[i].Status = "delivered"
			case row.State == "cancelled":
				value.Runs[i].Status = "cancelled"
			}
		}
		items = append(items, scheduleView(value))
	}
	return items, nil
}

// Model-side scope: a session manages schedules it owns and those owned by its
// workspace, never another session's.
func scheduleVisibleTo(value workspace.Schedule, caller sessionToolCaller) bool {
	if value.SessionID != "" {
		return value.SessionID == caller.SessionID
	}
	return value.WorkspaceID == caller.WorkspaceID
}

func (h *handler) createScheduleTool(ctx context.Context, caller sessionToolCaller, request wire.RuntimeToolRequest) (any, error) {
	if err := requireLocalUserTurn(caller); err != nil {
		return nil, err
	}
	var input scheduleInput
	if err := decodeSessionToolArguments(request.Arguments, &input); err != nil {
		return nil, err
	}
	if input.ScheduleID != "" || input.State != "" {
		return nil, errors.New("create_schedule does not take schedule_id or state")
	}
	value := defaultScheduleRuntime(caller.Stored)
	value.ID = "sch_" + toolDigest(caller.SessionID, caller.TurnID, request.CallID)[:16]
	value.WorkspaceID, value.CreatedBySessionID = caller.WorkspaceID, caller.SessionID
	switch input.Target {
	case "", "new_session":
		ws, err := h.catalog.GetWorkspace(ctx, caller.WorkspaceID)
		if err != nil {
			return nil, err
		}
		if err := h.resolveScheduleRuntime(ctx, &value, ws.RootPath, input); err != nil {
			return nil, err
		}
	case "this_session":
		if input.runtimeChanged() {
			return nil, errors.New("runtime options apply only to new_session schedules")
		}
		value = workspace.Schedule{ID: value.ID, WorkspaceID: value.WorkspaceID, CreatedBySessionID: value.CreatedBySessionID, SessionID: caller.SessionID, Policy: triggerPolicy(caller.Stored)}
	default:
		return nil, errors.New("target must be new_session or this_session")
	}
	if err := input.apply(&value, time.Now()); err != nil {
		return nil, err
	}
	created, err := h.catalog.CreateSchedule(ctx, value)
	if err != nil {
		return nil, err
	}
	return scheduleView(created), nil
}

func (h *handler) listSchedulesTool(ctx context.Context, caller sessionToolCaller, request wire.RuntimeToolRequest) (any, error) {
	if err := requireLocalUserTurn(caller); err != nil {
		return nil, err
	}
	if err := decodeSessionToolArguments(request.Arguments, &struct{}{}); err != nil {
		return nil, err
	}
	values, err := h.catalog.ListSchedules(ctx, workspace.ScheduleFilter{Visible: true, SessionID: caller.SessionID, WorkspaceID: caller.WorkspaceID})
	if err != nil {
		return nil, err
	}
	items, err := h.scheduleViews(ctx, values)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

func (h *handler) visibleSchedule(ctx context.Context, caller sessionToolCaller, id string) error {
	value, err := h.catalog.Schedule(ctx, id)
	if err != nil || !scheduleVisibleTo(value, caller) {
		return errors.New("schedule not found")
	}
	return nil
}

func (h *handler) updateScheduleTool(ctx context.Context, caller sessionToolCaller, request wire.RuntimeToolRequest) (any, error) {
	if err := requireLocalUserTurn(caller); err != nil {
		return nil, err
	}
	var input scheduleInput
	if err := decodeSessionToolArguments(request.Arguments, &input); err != nil {
		return nil, err
	}
	if input.Target != "" {
		return nil, errors.New("target cannot change; create a new schedule instead")
	}
	if err := h.visibleSchedule(ctx, caller, input.ScheduleID); err != nil {
		return nil, err
	}
	if !input.onlyPauses() {
		// A shared schedule runs with its creator's policy, so a model may
		// change what or when it runs only under the same constraints.
		current, err := h.catalog.Schedule(ctx, input.ScheduleID)
		if err != nil {
			return nil, err
		}
		if current.SessionID == "" && !sameSchedulePolicy(current, caller.Stored) {
			return nil, errors.New("this schedule runs with different approval or prompt settings; change it in Zotigo's Scheduled page")
		}
	}
	value, err := h.updateSchedule(ctx, input.ScheduleID, input)
	if err != nil {
		return nil, err
	}
	return scheduleView(value), nil
}

func (h *handler) deleteScheduleTool(ctx context.Context, caller sessionToolCaller, request wire.RuntimeToolRequest) (any, error) {
	if err := requireLocalUserTurn(caller); err != nil {
		return nil, err
	}
	var input struct {
		ScheduleID string `json:"schedule_id"`
	}
	if err := decodeSessionToolArguments(request.Arguments, &input); err != nil {
		return nil, err
	}
	if err := h.visibleSchedule(ctx, caller, input.ScheduleID); err != nil {
		return nil, err
	}
	if err := h.catalog.DeleteSchedule(ctx, input.ScheduleID); err != nil {
		return nil, err
	}
	return map[string]any{"schedule_id": input.ScheduleID, "deleted": true}, nil
}

// updateSchedule applies an edit from either a tool or the client API.
// Resuming a session schedule re-captures that session's current policy.
func (h *handler) updateSchedule(ctx context.Context, id string, input scheduleInput) (workspace.Schedule, error) {
	current, err := h.catalog.Schedule(ctx, id)
	if err != nil {
		return current, err
	}
	var policy string
	if current.SessionID != "" {
		if input.runtimeChanged() {
			return current, errors.New("runtime options apply only to new_session schedules")
		}
		if input.State == "active" {
			stored, err := h.store.Get(ctx, current.SessionID)
			if err != nil {
				return current, err
			}
			if stored == nil {
				return current, workerbase.ErrSessionNotFound
			}
			policy = triggerPolicy(stored)
		}
	}
	base := current
	if current.SessionID == "" && input.runtimeChanged() {
		ws, err := h.catalog.GetWorkspace(ctx, current.WorkspaceID)
		if err != nil {
			return current, err
		}
		if err := h.resolveScheduleRuntime(ctx, &current, ws.RootPath, input); err != nil {
			return current, err
		}
	}
	return h.catalog.UpdateSchedule(ctx, id, func(value *workspace.Schedule) error {
		// current was read outside the store lock; only a runtime edit may
		// write its resolved runtime back.
		if current.SessionID == "" && input.runtimeChanged() {
			if value.Agent != base.Agent || value.Profile != base.Profile || value.Model != base.Model || value.ReasoningEffort != base.ReasoningEffort {
				return workspace.ErrScheduleConflict
			}
			value.Agent, value.Profile, value.Model, value.ReasoningEffort = current.Agent, current.Profile, current.Model, current.ReasoningEffort
		}
		if policy != "" {
			value.Policy = policy
		}
		return input.apply(value, time.Now())
	})
}

func (h *handler) maintainSchedules(ctx context.Context) {
	// Runs queued before a restart wait for no other input; dispatch them.
	if sessions, err := h.catalog.PendingScheduleSessions(ctx); err != nil {
		log.Printf("schedules: list queued runs: %v", err)
	} else {
		for _, id := range sessions {
			go func() { _ = h.dispatchQueuedInputs(id, false, false) }()
		}
	}
	ticker := time.NewTicker(scheduleTickInterval)
	defer ticker.Stop()
	for {
		h.runDueSchedules(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *handler) runDueSchedules(ctx context.Context) {
	now := time.Now().UTC()
	due, err := h.catalog.DueSchedules(ctx, now)
	if err != nil {
		log.Printf("schedules: list due: %v", err)
		return
	}
	for _, value := range due {
		at := *value.NextRunAt
		claimed, err := h.catalog.ClaimScheduleRun(ctx, value, now)
		if err != nil {
			continue
		}
		go h.runSchedule(context.WithoutCancel(ctx), claimed, at, false)
	}
}

// runSchedule performs one run and records it. Conditions that will not
// recover on their own pause the schedule with a reason.
func (h *handler) runSchedule(ctx context.Context, value workspace.Schedule, at time.Time, manual bool) workspace.ScheduleRun {
	run := workspace.ScheduleRun{At: at, Manual: manual}
	var pause string
	var err error
	if value.SessionID != "" {
		pause, err = h.runScheduleInSession(ctx, value, at, &run)
	} else {
		pause, err = h.runScheduleInNewSession(ctx, value, at, &run)
	}
	if err != nil {
		run.Status, run.Error = "failed", err.Error()
	}
	if pause != "" {
		run.Status, run.Error = "failed", pause
	}
	if recordErr := h.catalog.RecordScheduleRun(ctx, value.ID, run, pause); recordErr != nil {
		log.Printf("schedules: record run of %s: %v", value.ID, recordErr)
	}
	return run
}

func (h *handler) runScheduleInSession(ctx context.Context, value workspace.Schedule, at time.Time, run *workspace.ScheduleRun) (string, error) {
	run.SessionID = value.SessionID
	unlock := h.queueOps.lock(value.SessionID)
	defer unlock()
	receipt := workspace.Trigger{
		ID: workspace.ScheduleTriggerPrefix(value.ID) + strconv.FormatInt(time.Now().UnixNano(), 36), Kind: "schedule",
		SessionID: value.SessionID, WorkspaceID: value.WorkspaceID, Title: value.Title, OnFire: value.Prompt,
		Policy: value.Policy, CallbackText: at.UTC().Format(time.RFC3339), ScheduleID: value.ID,
		ExpiresAt: time.Now().UTC(), DeliveryMode: "queue",
	}
	if _, err := h.validateTriggerTarget(ctx, receipt); err != nil {
		if errors.Is(err, errSessionUnavailable) {
			return "", err
		}
		return "session changed: " + err.Error(), nil
	}
	if pending, err := h.catalog.ScheduleRunPending(ctx, value.SessionID, value.ID); err != nil {
		return "", err
	} else if pending {
		run.Status, run.Error = "skipped", "the previous run has not started yet"
		go func() { _ = h.dispatchQueuedInputs(value.SessionID, false, false) }()
		return "", nil
	}
	text := triggerText(receipt)
	rows, err := h.catalog.QueuedInputs(ctx, value.SessionID)
	if err == nil {
		err = validateQueueCapacity(rows, text, nil)
	}
	if err != nil {
		return "", err
	}
	command := wire.Command{ID: "trigger:" + receipt.ID, Type: wire.CommandMessage, CreatedAt: time.Now().UTC(), Message: &wire.MessageCommandPayload{
		Text: text, RequestContext: triggerOrigin(receipt),
	}}
	payload, err := json.Marshal(command)
	if err != nil {
		return "", err
	}
	if err := h.catalog.DeliverScheduledTrigger(ctx, receipt, payload); err != nil {
		return "", err
	}
	run.Status, run.CommandID = "queued", command.ID
	go func() { _ = h.dispatchQueuedInputs(value.SessionID, false, false) }()
	return "", nil
}

func (h *handler) runScheduleInNewSession(ctx context.Context, value workspace.Schedule, at time.Time, run *workspace.ScheduleRun) (string, error) {
	ws, err := h.catalog.GetWorkspace(ctx, value.WorkspaceID)
	if errors.Is(err, workspace.ErrNotFound) || (err == nil && (ws.ArchivedAt != nil || ws.DeletedAt != nil)) {
		return "workspace was archived or deleted", nil
	}
	if err != nil {
		return "", err
	}
	if ws.Status != workspace.WorkspaceStatusReady {
		return "", errors.New("workspace is not ready")
	}
	created := newSession(ws.RootPath, value.Profile)
	created.Agent, created.Model, created.ReasoningEffort = value.Agent, value.Model, value.ReasoningEffort
	in := sessionToolWriteInput{Agent: value.Agent, Profile: value.Profile, Model: value.Model, ReasoningEffort: value.ReasoningEffort}
	if err := h.selectToolRuntime(ctx, &created, in, ws.RootPath); err != nil {
		return "runtime unavailable: " + err.Error(), nil
	}
	created.ApprovalPolicy = agent.ApprovalPolicy(value.ApprovalPolicy)
	if err := h.persistSession(ctx, created); err != nil {
		return "", err
	}
	run.SessionID = created.ID
	stored, err := h.store.Get(ctx, created.ID)
	if err != nil {
		return "", err
	}
	if len(value.PromptConfig) > 0 {
		if err := json.Unmarshal(value.PromptConfig, &stored.PromptConfig); err != nil {
			return "", err
		}
		if err := h.store.Put(ctx, stored); err != nil {
			return "", err
		}
	}
	if _, err := h.catalog.AssignSession(ctx, created.ID, value.WorkspaceID); err != nil {
		return "", err
	}
	loc, err := time.LoadLocation(value.Timezone)
	if err != nil || value.Timezone == "" {
		loc = time.Local
	}
	if _, err := h.catalog.SetSessionTitle(ctx, created.ID, scheduledSessionTitle(value.Title, at.In(loc))); err != nil {
		return "", err
	}
	if _, err := h.ensureSessionRunningInWorkspace(ctx, created.ID); err != nil {
		return "", err
	}
	if !h.ensureWorkerOnline(ctx, created.ID) {
		return "", errWorkerOffline
	}
	commandID := "schedule:" + value.ID + ":" + strconv.FormatInt(time.Now().UnixNano(), 36)
	text := schedulePrompt(value.Title, value.ID, at, value.Prompt)
	if _, err := h.acceptSessionInputCommand(ctx, created.ID, commandID, text, nil, nil, "", false, true, &sessionInputConstraints{
		approvalPolicy: stored.ApprovalPolicy, promptRevision: stored.PromptConfig.Revision, requestContext: scheduleOrigin(value.ID, value.Title),
	}); err != nil {
		return "", err
	}
	run.Status, run.CommandID = "started", commandID
	return "", nil
}

// scheduledSessionTitle shortens the schedule title on a character boundary
// so the run time still fits the 200-byte session title limit.
func scheduledSessionTitle(title string, at time.Time) string {
	suffix := " · " + at.Format("01-02 15:04")
	for len(title)+len(suffix) > 200 {
		_, size := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-size]
	}
	return title + suffix
}

// Client API. Desktop/Web see every schedule; filters narrow the list.
func (h *handler) handleSchedules(w http.ResponseWriter, r *http.Request) {
	if !h.requireCatalog(w) {
		return
	}
	if r.Method == http.MethodGet {
		values, err := h.catalog.ListSchedules(r.Context(), workspace.ScheduleFilter{WorkspaceID: r.URL.Query().Get("workspace_id"), SessionID: r.URL.Query().Get("session_id")})
		var items []map[string]any
		if err == nil {
			items, err = h.scheduleViews(r.Context(), values)
		}
		if err != nil {
			writeAPIError(w, 500, err.Error())
			return
		}
		writeAPIJSON(w, 200, map[string]any{"items": items})
		return
	}
	var input struct {
		scheduleInput
		WorkspaceID    string `json:"workspace_id"`
		SessionID      string `json:"session_id"`
		ApprovalPolicy string `json:"approval_policy"`
	}
	if err := readRequiredJSON(r, &input); err != nil {
		writeAPIError(w, 400, "decode request: "+err.Error())
		return
	}
	value, status, err := h.newClientSchedule(r.Context(), input.WorkspaceID, input.SessionID, input.ApprovalPolicy, input.scheduleInput)
	if err != nil {
		writeAPIError(w, status, err.Error())
		return
	}
	created, err := h.catalog.CreateSchedule(r.Context(), value)
	if err != nil {
		writeAPIError(w, 400, err.Error())
		return
	}
	writeAPIJSON(w, 201, scheduleView(created))
}

func (h *handler) newClientSchedule(ctx context.Context, workspaceID, sessionID, approval string, input scheduleInput) (workspace.Schedule, int, error) {
	value := workspace.Schedule{ID: sessionlog.NewID("sch")}
	if input.ScheduleID != "" || input.Target != "" {
		return value, 400, errors.New("use workspace_id for a new session per run, or session_id to deliver into a session")
	}
	if sessionID != "" {
		if input.runtimeChanged() || approval != "" {
			return value, 400, errors.New("runtime and approval options apply only to new-session schedules")
		}
		stored, err := h.store.Get(ctx, sessionID)
		if err != nil {
			return value, 500, err
		}
		if stored == nil {
			return value, 404, workerbase.ErrSessionNotFound
		}
		if stored.Capabilities.ChannelToolsVersion != 0 {
			return value, 400, errors.New("schedules cannot deliver into a Channel-bound session")
		}
		organization, err := h.catalog.GetSessionOrganization(ctx, sessionID)
		if err != nil || organization.WorkspaceID == nil {
			return value, 400, errors.New("session is not in a workspace")
		}
		if workspaceID != "" && workspaceID != *organization.WorkspaceID {
			return value, 400, errors.New("session is in a different workspace")
		}
		value.WorkspaceID, value.SessionID, value.Policy = *organization.WorkspaceID, sessionID, triggerPolicy(stored)
	} else {
		if workspaceID == "" {
			return value, 400, errors.New("workspace_id or session_id is required")
		}
		ws, err := h.catalog.GetWorkspace(ctx, workspaceID)
		if err != nil {
			return value, 404, errors.New("workspace not found")
		}
		if ws.Status != workspace.WorkspaceStatusReady {
			return value, 409, errors.New("workspace is not ready")
		}
		policy, err := workerbase.NormalizeSessionApprovalPolicy(agent.ApprovalPolicy(approval), true)
		if err != nil {
			return value, 400, err
		}
		value.WorkspaceID, value.ApprovalPolicy = workspaceID, string(policy)
		if input.Agent == "" {
			input.Agent = "zotigo"
		}
		if err := h.resolveScheduleRuntime(ctx, &value, ws.RootPath, input); err != nil {
			return value, 400, err
		}
	}
	if err := input.apply(&value, time.Now()); err != nil {
		return value, 400, err
	}
	return value, 0, nil
}

func (h *handler) handleSchedule(w http.ResponseWriter, r *http.Request) {
	if !h.requireCatalog(w) {
		return
	}
	id := r.PathValue("schedule")
	if r.Method == http.MethodDelete {
		if err := h.catalog.DeleteSchedule(r.Context(), id); errors.Is(err, workspace.ErrNotFound) {
			writeAPIError(w, 404, "schedule not found")
			return
		} else if err != nil {
			writeAPIError(w, 500, err.Error())
			return
		}
		writeAPIJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	var input struct {
		scheduleInput
		WorkspaceID *string `json:"workspace_id"`
		SessionID   *string `json:"session_id"`
	}
	if err := readRequiredJSON(r, &input); err != nil {
		writeAPIError(w, 400, "decode request: "+err.Error())
		return
	}
	if input.ScheduleID != "" || input.Target != "" || input.WorkspaceID != nil || input.SessionID != nil {
		writeAPIError(w, 400, "target cannot change; create a new schedule instead")
		return
	}
	value, err := h.updateSchedule(r.Context(), id, input.scheduleInput)
	if errors.Is(err, workspace.ErrNotFound) {
		writeAPIError(w, 404, "schedule not found")
		return
	}
	if err != nil {
		writeAPIError(w, 400, err.Error())
		return
	}
	writeAPIJSON(w, 200, scheduleView(value))
}

// A manual run leaves the timing untouched and works while paused.
func (h *handler) handleRunSchedule(w http.ResponseWriter, r *http.Request) {
	if !h.requireCatalog(w) {
		return
	}
	value, err := h.catalog.Schedule(r.Context(), r.PathValue("schedule"))
	if errors.Is(err, workspace.ErrNotFound) {
		writeAPIError(w, 404, "schedule not found")
		return
	} else if err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	if value.State == "paused" && value.SessionID != "" {
		// Resuming re-checks the session; a manual run must not bypass that.
		writeAPIError(w, 409, "resume the schedule before running it")
		return
	}
	run := h.runSchedule(context.WithoutCancel(r.Context()), value, time.Now().UTC(), true)
	writeAPIJSON(w, 200, run)
}
