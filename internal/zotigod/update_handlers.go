package zotigod

import (
	"context"
	"net/http"

	"github.com/jayyao97/zotigo/internal/update"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

// backgroundTaskRef is a Codex command still running after its turn. Applying
// a daemon update restarts the daemon, which ends these commands.
type backgroundTaskRef struct {
	SessionID    string `json:"session_id"`
	SessionTitle string `json:"session_title,omitempty"`
	ItemID       string `json:"item_id"`
}

type updateStatusResponse struct {
	update.Status
	AffectedBackgroundTasks []backgroundTaskRef `json:"affected_background_tasks,omitempty"`
}

func (h *handler) backgroundTasks(ctx context.Context) []backgroundTaskRef {
	if h.workers == nil {
		return nil
	}
	var tasks []backgroundTaskRef
	for _, entry := range h.workers.AllBackgroundTerminals() {
		task := backgroundTaskRef{SessionID: entry.SessionID, ItemID: entry.Terminal.ItemID}
		if h.catalog != nil {
			if organization, err := h.catalog.GetSessionOrganization(ctx, entry.SessionID); err == nil && organization.Title != nil {
				task.SessionTitle = *organization.Title
			}
		}
		tasks = append(tasks, task)
	}
	return tasks
}

func (h *handler) handleUpdates(w http.ResponseWriter, r *http.Request) {
	if h.updater == nil {
		writeAPIError(w, http.StatusNotImplemented, "This installation does not support application updates; install an update-capable managed release first.")
		return
	}
	if r.Method == http.MethodGet {
		status, err := h.updater.Status()
		if err != nil {
			writeAPIError(w, 500, err.Error())
			return
		}
		writeAPIJSON(w, 200, updateStatusResponse{Status: status, AffectedBackgroundTasks: h.backgroundTasks(r.Context())})
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, 405, "method not allowed")
		return
	}
	var request struct {
		Action         string `json:"action"`
		Channel        string `json:"channel"`
		ExpectedCommit string `json:"expected_commit"`
		// InterruptBackgroundTasks acknowledges that running background
		// commands will end when the daemon restarts.
		InterruptBackgroundTasks bool `json:"interrupt_background_tasks"`
	}
	if err := readOptionalJSON(r, &request); err != nil {
		writeAPIError(w, 400, "invalid update request")
		return
	}
	var result update.Status
	var err error
	switch request.Action {
	case "branches":
		result, err = h.updater.Branches(r.Context())
	case "check":
		result, err = h.updater.CheckExpected(r.Context(), request.ExpectedCommit)
	case "channel":
		result, err = h.updater.SetChannel(request.Channel)
	case "prepare":
		result, err = h.updater.StartExpected(request.Action, request.ExpectedCommit)
	case "apply":
		if tasks := h.backgroundTasks(r.Context()); len(tasks) > 0 && !request.InterruptBackgroundTasks {
			// The caller re-reads GET /updates for the current list to confirm.
			writeAPIErrorCode(w, http.StatusConflict, "background_tasks_active", "running background commands will end when the daemon restarts; confirm interrupt_background_tasks to update anyway")
			return
		}
		result, err = h.updater.StartExpected(request.Action, request.ExpectedCommit)
	case "cancel":
		result, err = h.updater.CancelWaiting()
	default:
		writeAPIError(w, 400, "invalid update action")
		return
	}
	if err != nil {
		writeAPIError(w, 409, err.Error())
		return
	}
	writeAPIJSON(w, 200, updateStatusResponse{Status: result, AffectedBackgroundTasks: h.backgroundTasks(r.Context())})
}

func (h *handler) handleUpdateDrain(w http.ResponseWriter, r *http.Request) {
	if h.updater == nil {
		writeAPIError(w, 501, "updates unavailable")
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, 405, "method not allowed")
		return
	}
	h.updateMu.Lock()
	defer h.updateMu.Unlock()
	status, err := h.updater.Status()
	if err != nil || status.Phase != "waiting" {
		writeAPIError(w, 409, "no update waiting to activate")
		return
	}
	if err := h.updater.BeginDrain(); err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	// Archived review sessions have no worker in the registry.
	h.main.mu.Lock()
	reviewing := h.main.cancel != nil
	h.main.mu.Unlock()
	if reviewing {
		writeAPIJSON(w, 200, false)
		return
	}
	for _, session := range h.registry.List() {
		if session.Working || session.ActiveTool != "" || session.State == SessionStateStarting || session.State == SessionStatePausing || session.State == SessionStatePaused {
			writeAPIJSON(w, 200, false)
			return
		}
		items, _, err := h.items.LoadItems(r.Context(), session.ID)
		if err != nil {
			writeAPIError(w, 500, "cannot verify session is idle")
			return
		}
		if sessionlog.LastOpenTurnID(items) != "" || hasPendingMessageCommand(items) || sessionlog.HasPendingHumanRequest(items) {
			writeAPIJSON(w, 200, false)
			return
		}
	}
	writeAPIJSON(w, 200, !h.subagents.blocksUpdate())
}
