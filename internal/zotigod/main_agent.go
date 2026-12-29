package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type mainHome struct {
	Reservation uuid.UUID `json:"reservation,omitzero"`
	ProjectID   string    `json:"project_id"`
	WorkspaceID string    `json:"workspace_id"`
	RequestKey  string    `json:"request_key,omitempty"`
}

func (h *handler) mainProjects(ctx context.Context) ([]map[string]any, error) {
	projects, err := h.catalog.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, 0, len(projects))
	for _, project := range projects {
		spaces, err := h.catalog.ListWorkspaces(ctx, project.ID, false)
		if err != nil {
			return nil, err
		}
		entries := make([]map[string]any, 0, len(spaces))
		for _, space := range spaces {
			entries = append(entries, map[string]any{"workspace_id": space.ID, "title": space.Title, "status": space.Status})
		}
		result = append(result, map[string]any{"project_id": project.ID, "name": project.Name, "workspaces": entries})
	}
	return result, nil
}

func (h *handler) createMainWorkspace(ctx context.Context, request wire.RuntimeToolRequest) (any, error) {
	var input struct {
		ProjectID    string                `json:"project_id"`
		NewProject   string                `json:"new_project_name"`
		Title        string                `json:"title"`
		Repositories []repositorySelection `json:"repositories"`
	}
	if err := decodeSessionToolArguments(request.Arguments, &input); err != nil {
		return nil, err
	}
	input.Title = strings.TrimSpace(input.Title)
	input.NewProject = strings.TrimSpace(input.NewProject)
	if input.Title == "" || len(input.Title) > 200 || len(input.NewProject) > 200 || (input.ProjectID == "") == (input.NewProject == "") {
		return nil, errors.New("provide a title and exactly one existing project_id or new_project_name (up to 200 bytes each)")
	}
	return h.repositoryReceipt(request, input, func(begin func() error) (any, error) {
		seen := map[string]bool{}
		for _, sel := range input.Repositories {
			id, err := h.validateRepository(ctx, input.ProjectID, sel)
			if err != nil {
				return nil, err
			}
			if seen[id] {
				return nil, errors.New("duplicate repository selection")
			}
			seen[id] = true
		}
		key := toolDigest(workerbase.MainSessionID, request.TurnID, request.CallID)
		path := filepath.Join(h.sessionStoreRoot(), "main-workspaces", key+".json")
		digest := toolDigest(input.ProjectID, input.NewProject, input.Title)
		if len(input.Repositories) > 0 {
			encoded, err := json.Marshal(input.Repositories)
			if err != nil {
				return nil, err
			}
			digest = toolDigest(digest, string(encoded))
		}
		home := mainHome{ProjectID: input.ProjectID, RequestKey: digest}
		if data, err := os.ReadFile(path); err == nil {
			if json.Unmarshal(data, &home) != nil || home.RequestKey != digest {
				return nil, sessionlog.ErrCommandIDConflict
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		ws, err := h.provisionMainWorkspace(ctx, path, home, input.NewProject, input.Title)
		if err != nil {
			return nil, err
		}
		result := map[string]any{"workspace_id": ws.ID, "project_id": ws.ProjectID}
		if len(input.Repositories) > 0 {
			if err := begin(); err != nil {
				return nil, err
			}
			result["checkouts"] = h.checkoutSelections(ctx, ws, input.Repositories)
		}
		return result, nil
	})
}

// The home IDs are durable even when the assistant is disabled or the
// session is archived. Deleting either resource would strand that identity.
func (h *handler) protectMainHome(w http.ResponseWriter, projectID, workspaceID string) bool {
	root := h.sessionStoreRoot()
	if root == "" {
		return false
	}
	h.main.homeMu.Lock()
	defer h.main.homeMu.Unlock()
	data, err := os.ReadFile(filepath.Join(root, "main-agent.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var home mainHome
	if err != nil || json.Unmarshal(data, &home) != nil {
		writeAPIError(w, http.StatusInternalServerError, "could not verify Main Agent home")
		return true
	}
	if home.Reservation != uuid.Nil {
		home.ProjectID, home.WorkspaceID = workspace.ReservedWorkspaceIDs(home.Reservation, home.ProjectID)
	}
	if (projectID != "" && projectID == home.ProjectID) || (workspaceID != "" && workspaceID == home.WorkspaceID) {
		writeAPIError(w, http.StatusConflict, "the Main Agent home cannot be deleted")
		return true
	}
	return false
}

// Reopening the assistant never selects an unrelated project by name or
// silently restores an archived workspace.
func (h *handler) openMainAgent(ctx context.Context) error {
	const id = workerbase.MainSessionID
	unlock := h.sessionOps.lock(id)
	defer unlock()
	if !h.mainEnabled() {
		return errors.New("main agent is disabled")
	}
	h.main.homeMu.Lock()
	defer h.main.homeMu.Unlock()
	dir := h.sessionStoreRoot()
	path := filepath.Join(dir, "main-agent.json")
	var home mainHome
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, &home); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stored, err := h.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if stored != nil {
		org, err := h.catalog.GetSessionOrganization(ctx, id)
		if err == nil && org.WorkspaceID != nil && !org.EffectiveArchived() && *org.WorkspaceID == home.WorkspaceID {
			return nil
		}
		if !errors.Is(err, workspace.ErrNotFound) {
			return errors.New("restore the Main Agent session and its original workspace first")
		}
	}
	settings := h.mainSettings()
	target := initialMainRuntime(settings)
	if stored == nil {
		if err := h.resolveMainRuntime(ctx, &target); err != nil {
			return err
		}
	}
	ws, err := h.provisionMainWorkspace(ctx, path, home, "Main Agent", "Main Agent")
	if err != nil {
		return err
	}
	if stored == nil {
		main := newSession(ws.RootPath, target.storedProfile())
		// Old clients/configurations never consented to full access.
		main.ApprovalPolicy, err = workerbase.NormalizeSessionApprovalPolicy(settings.InitialApproval, true)
		if err != nil {
			return err
		}
		main.Agent, main.Model, main.ReasoningEffort = target.Agent, target.Model, target.ReasoningEffort
		main.ID = id
		if err = h.persistSession(ctx, main); err != nil {
			return err
		}
	}
	if _, err = h.catalog.AssignSession(ctx, id, ws.ID); err != nil {
		return err
	}
	_, err = h.catalog.SetSessionTitle(ctx, id, "Main Agent")
	return err
}

func (h *handler) provisionMainWorkspace(ctx context.Context, path string, home mainHome, projectName, title string) (workspace.Workspace, error) {
	if home.WorkspaceID == "" {
		// Reserve both IDs before the first catalog write. A retry can then
		// recover either insert even if saving the final checkpoint failed.
		dir := filepath.Dir(path)
		if home.Reservation == uuid.Nil {
			home.Reservation = uuid.New()
			if err := saveSessionToolOperation(dir, path, home); err != nil {
				return workspace.Workspace{}, err
			}
		}
		ws, err := h.catalog.CreateReservedWorkspace(ctx, home.Reservation, home.ProjectID, projectName, title)
		if err != nil {
			return workspace.Workspace{}, err
		}
		home.ProjectID, home.WorkspaceID, home.Reservation = ws.ProjectID, ws.ID, uuid.Nil
		if err = saveSessionToolOperation(dir, path, home); err != nil {
			return workspace.Workspace{}, err
		}
	}
	return h.catalog.ProvisionWorkspaceScaffold(ctx, home.WorkspaceID)
}

type mainEvent struct {
	Conversation bool                    `json:"conversation,omitempty"`
	Callback     string                  `json:"untrusted_callback,omitempty"`
	Handoff      string                  `json:"handoff"`
	Activity     string                  `json:"activity,omitempty"`
	ID           string                  `json:"id"`
	Title        string                  `json:"title"`
	Target       string                  `json:"target,omitempty"`
	Review       workspace.TriggerReview `json:"review"`
}

func (h *handler) handleMainAgent(w http.ResponseWriter, r *http.Request) {
	if !h.mainEnabled() {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	const id = workerbase.MainSessionID
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPost {
		if err := h.openMainAgent(ctx); err != nil {
			writeAPIError(w, 409, err.Error())
			return
		}
		writeAPIJSON(w, 200, map[string]string{"session_id": id})
		return
	}
	query := r.URL.Query()
	view := query.Get("view")
	var window session.DisplayTimeWindow
	var triggers []workspace.Trigger
	var err error
	taskSources := map[string]bool{}
	if view == "related" {
		target := query.Get("session_id")
		if target == "" || target == id || len(target) > 256 {
			writeAPIError(w, 400, "invalid target")
			return
		}
		active, err := h.catalog.ContextSources(ctx, id, []string{target})
		if err != nil {
			writeAPIError(w, 500, "cannot check related session")
			return
		}
		if !active[target] {
			writeAPIError(w, 404, "session unavailable")
			return
		}
		filter := query.Get("filter")
		if filter == "" {
			filter = "all"
		}
		limit, offset := 20, 0
		if query.Has("limit") {
			limit, err = strconv.Atoi(query.Get("limit"))
		}
		if err == nil && query.Has("offset") {
			offset, err = strconv.Atoi(query.Get("offset"))
		}
		if err != nil || limit < 1 || limit > 20 || offset < 0 || (filter != "all" && filter != "open" && filter != "ended") {
			writeAPIError(w, 400, "invalid related task filter or page")
			return
		}
		tasks, total, err := h.catalog.RelatedTasks(ctx, id, target, filter, limit, offset)
		if err != nil {
			writeAPIError(w, 500, "cannot load related tasks")
			return
		}
		related := map[string][]workspace.RelatedTask{}
		for _, task := range tasks {
			related[task.ID] = []workspace.RelatedTask{task}
		}
		writeAPIJSON(w, 200, map[string]any{"view": view, "session_id": id, "tasks": related, "related_total": total, "events": []mainEvent{}, "turns": []any{}})
		return
	}
	if view == "attention" {
		triggers, err = h.catalog.AttentionReceipts(ctx, id)
	} else if view == "task" {
		taskID := query.Get("task_id")
		if !strings.HasPrefix(taskID, "task_") || len(taskID) > 100 {
			writeAPIError(w, 400, "invalid task id")
			return
		}
		triggers, err = h.catalog.TaskReceipts(ctx, id, taskID)
	} else if view == "" && !query.Has("since") && !query.Has("until") {
		triggers, err = h.catalog.TriggerHistory(ctx, id, "")
	} else {
		since, startErr := time.Parse(time.RFC3339, query.Get("since"))
		until, endErr := time.Parse(time.RFC3339, query.Get("until"))
		limit := 31 * 24 * time.Hour
		if view == "usage" {
			limit = 26 * time.Hour
		}
		if (view != "usage" && view != "board") || startErr != nil || endErr != nil ||
			!since.Before(until) || until.Sub(since) > limit || since.Nanosecond() != 0 || until.Nanosecond() != 0 ||
			since.Year() < 1970 || until.Year() > 2200 {
			writeAPIError(w, 400, "invalid Main Agent view or time range")
			return
		}
		window = session.DisplayTimeWindow{Since: &since, Until: &until}
		triggers, err = h.catalog.ReviewHistory(ctx, id, since, until, view == "usage")
	}
	if err != nil {
		writeAPIError(w, 500, "could not load Main Agent tasks")
		return
	}
	var from, to time.Time
	if view == "board" {
		from, to = *window.Since, *window.Until
	}
	var selected string
	if view == "task" {
		selected = query.Get("task_id")
	}
	triggers, err = h.withConversationTasks(ctx, triggers, view, selected, from, to)
	if err != nil {
		writeAPIError(w, 500, "could not load conversation tasks")
		return
	}
	var versions map[string][]workspace.MainTask
	if view != "usage" {
		versions, err = h.catalog.TaskVersions(ctx, id, triggers)
		if err != nil {
			writeAPIError(w, 500, "could not load task versions")
			return
		}
		if view != "task" && view != "board" {
			for k, history := range versions {
				history[0].Instruction = ""
				versions[k] = history[:1]
			}
		}
		if view == "task" {
			for _, history := range versions {
				for _, v := range history {
					if v.Conversation == nil {
						taskSources[v.SourceTurn] = true
					}
					if window.Since == nil || v.CreatedAt.Before(*window.Since) {
						start := v.CreatedAt
						window.Since = &start
					}
				}
			}
		}
	}
	events := []mainEvent{}
	liveActivity := map[string]string{}
	for _, t := range triggers {
		if t.Review == nil {
			continue
		}
		review := *t.Review
		if view == "usage" {
			review.Summary, t.OnFire = "", ""
			review.Followup = nil
		} else if review.Followup != nil && view != "task" {
			f := *review.Followup
			f.PreviousSummary = ""
			review.Followup = &f
		}
		if view == "board" || view == "attention" {
			review.Previous = nil
			review.Usage, review.Execution, review.Generations, review.ChildUsage = nil, nil, nil, nil
		}
		if t.State != "pending" && t.State != "fired" {
			review.State = t.State
		}
		event := mainEvent{Conversation: t.Kind == "conversation", ID: t.ID, Title: t.Title, Target: t.WatchSessionID, Review: review, Handoff: t.OnFire}
		if view == "attention" && len(versions[review.TaskID]) > 0 && !versions[review.TaskID][0].Current(&review) {
			// A revision with no current receipts uses a historical ID only as a link.
			event.Handoff, event.Target, event.Review.Summary, event.Review.Verdict = "", "", "", ""
			event.Review.Followup = nil
		}
		if view == "task" && !event.Conversation {
			taskSources[review.SourceTurn] = true
			if t.Kind == "callback" {
				event.Callback = t.CallbackText
			}
		}
		if !event.Conversation && review.State == "waiting" && event.Target != "" {
			if target, ok := h.registry.Get(event.Target); ok {
				switch {
				case target.State == SessionStatePaused || target.State == SessionStatePausing:
					event.Activity = "paused"
				case target.State == SessionStateFailed || target.State == SessionStateOffline:
					event.Activity = "offline"
				case target.Working || target.State == SessionStateStarting:
					activity, found := liveActivity[event.Target]
					if !found {
						activity = h.mainWorkerActivity(ctx, event.Target)
						liveActivity[event.Target] = activity
					}
					event.Activity = activity
				}
			}
		}
		events = append(events, event)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Review.CreatedAt.After(events[j].Review.CreatedAt) })
	type mainTurn struct {
		session.DisplayTurn
		FinishedAt time.Time `json:"finished_at"`
	}
	turns := []mainTurn{}
	if store, ok := h.store.(*session.FileStore); ok && view != "board" && view != "attention" && (view != "task" || len(taskSources) > 0) {
		q := session.DisplayPageQuery{ContentKind: session.DisplayContentEvent, Limit: 128}
		seen := map[string]bool{}
		for {
			page, _, err := store.ReadDisplayPage(ctx, id, q, window)
			if err != nil {
				writeAPIError(w, 500, "could not load Main Agent turns")
				return
			}
			for i := len(page.Items) - 1; i >= 0 && (view == "usage" || view == "task" || len(turns) < 12); i-- {
				item := page.Items[i]
				if item.Subagent != nil || item.Turn == nil {
					continue
				}
				switch item.Type {
				case session.DisplayItemTurnCompleted, session.DisplayItemTurnFailed, session.DisplayItemTurnInterrupted:
					turn := *item.Turn
					if seen[turn.ID] || (view == "task" && !taskSources[turn.ID]) {
						continue
					}
					seen[turn.ID] = true
					turn.LastAgentMessage = ""
					turn.Reason = ""
					turns = append(turns, mainTurn{DisplayTurn: turn, FinishedAt: item.CreatedAt})
				}
			}
			if (view != "usage" && (view != "task" || len(turns) == len(taskSources))) || page.PrevCursor == "" || len(page.Items) == 0 {
				break
			}
			q.HasBefore, q.Before = true, page.Items[0].Sequence
		}
	}
	data := map[string]any{"task_actions": true, "session_id": id, "events": events, "turns": turns, "view": view}
	if view == "board" {
		data["tasks"] = boardTasks(versions, triggers, *window.Since, *window.Until)
	} else if versions != nil {
		data["tasks"] = versions
	}
	if view == "usage" {
		costs, err := h.catalog.ContextUsage(ctx, *window.Since, *window.Until)
		if err != nil {
			writeAPIError(w, 500, "cannot load context usage")
			return
		}
		data["context_runs"] = costs
	}
	writeAPIJSON(w, 200, data)
}

type boardTask struct {
	workspace.MainTask
	BoardAt time.Time `json:"board_at,omitzero"`
}

// Keep the latest state while grouping by activity inside the selected days.
// A revision may have no receipts, and a registration need not add a version.
func boardTasks(versions map[string][]workspace.MainTask, triggers []workspace.Trigger, since, until time.Time) map[string][]boardTask {
	at := make(map[string]time.Time)
	include := func(id string, t time.Time) {
		if !t.Before(since) && t.Before(until) && t.After(at[id]) {
			at[id] = t
		}
	}
	for _, tr := range triggers {
		if r := tr.Review; r != nil {
			include(r.TaskID, r.CreatedAt)
			include(r.TaskID, r.BoardAt)
			if r.Followup != nil {
				include(r.TaskID, r.Followup.FinishedAt)
			}
		}
	}
	out := make(map[string][]boardTask, len(versions))
	for id, history := range versions {
		for _, revision := range history {
			include(id, revision.CreatedAt)
		}
		latest := history[0]
		latest.Instruction = ""
		out[id] = []boardTask{{MainTask: latest, BoardAt: at[id]}}
	}
	return out
}

// Read bounded status records once per busy session. A watch can be queued
// behind another input, so this is always labelled as session activity.
func (h *handler) mainWorkerActivity(ctx context.Context, id string) string {
	if store, ok := h.store.(*session.FileStore); ok {
		page, _, err := store.ReadDisplayPage(ctx, id, session.DisplayPageQuery{ContentKind: session.DisplayContentEvent, Limit: liveRequestEventLimit}, session.DisplayTimeWindow{})
		if err == nil {
			pending := sessionlog.LivePendingRequests(page)
			for _, p := range pending {
				if p.Kind == "approval" {
					return "approval"
				}
			}
			if len(pending) > 0 {
				return "input"
			}
		}
	}
	return "busy"
}

// Only the main local conversation may route an existing-session send across
// workspaces. The destination is pinned before locking and rechecked on replay.
func (h *handler) mainDestination(ctx context.Context, caller sessionToolCaller, target string) (string, error) {
	if caller.SessionID != workerbase.MainSessionID || !h.mainEnabled() || requireLocalUserTurn(caller) != nil {
		return caller.WorkspaceID, nil
	}
	org, err := h.catalog.GetSessionOrganization(ctx, target)
	if err != nil || org.WorkspaceID == nil || org.EffectiveArchived() {
		return "", errors.New("target session is unavailable")
	}
	return *org.WorkspaceID, nil
}

const mainBatchWindow = 3 * time.Second

// The original tool call ID also keys the watch. Replaying a successful
// dispatch can repair a missing watch without submitting the task twice.
func (h *handler) trackMainDispatch(ctx context.Context, caller sessionToolCaller, request wire.RuntimeToolRequest, op sessionToolOperation, result any) {
	input := op.Input
	receipt, ok := result.(map[string]any)
	if !ok || (receipt["status"] != "accepted" && receipt["status"] != "queued") {
		return
	}
	id, _ := receipt["session_id"].(string)
	command, _ := receipt["command_id"].(string)
	if id == "" || command == "" {
		return
	}
	goal := input.InitialMessage
	if goal == "" {
		goal = input.Text
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = boundedToolText(strings.Join(strings.Fields(goal), " "), 120)
	}
	handoff := followUpInput{notifyByDefault: op.NotifyByDefault, taskInput: input.taskInput, Title: title, OnFire: goal, DeliveryMode: "queue", TTL: 604800}
	value, _, err := h.registerTrigger(ctx, caller, request, handoff, workspace.Trigger{WatchSessionID: id, BoundCommandID: command, WatchCommandID: command})
	if err != nil {
		receipt["review_error"] = "Could not register the review. The original dispatch is still valid."
		receipt["notification_status"] = "unavailable"
		receipt["notification_hint"] = "Tell the user tracking failed. No automatic report is scheduled. Do not resubmit."
		return
	}
	h.taskReceipt(ctx, value, receipt)
	receipt["title"] = boundedToolText(value.Title, 120)
	receipt["review_trigger_id"] = value.ID
	if value.State == "pending" {
		go h.reconcileSessionWatches(context.Background(), id)
	}
}
