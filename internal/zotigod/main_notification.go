package zotigod

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// An unconditional request needs no second decision from the reviewer.
// Conditional reports require an explicit match, even on malformed output.
func reviewNotification(task workspace.MainTask, summary string) (string, string) {
	if !task.Notify || summary == "" {
		return summary, ""
	}
	if task.NotifyWhen == "" {
		return summary, "pending"
	}
	line, body, _ := strings.Cut(summary, "\n")
	body = strings.TrimSpace(body)
	if body != "" {
		switch strings.TrimSpace(line) {
		case "ALERT":
			return body, "pending"
		case "NO_ALERT":
			return body, "suppressed"
		}
	}
	return summary, "suppressed"
}

// A report is an assistant message, not an input. The eventing log wakes
// connected clients without starting a tool-capable turn or billing a second
// model. The task snapshot carries the same result to the next user turn.
func (h *handler) deliverMainNotification(ctx context.Context) (bool, error) {
	const id = workerbase.MainSessionID
	t, err := h.catalog.NextReviewNotification(ctx, id)
	if err != nil || t == nil {
		return false, err
	}

	// Serialize the final eligibility check with revisions, settings and
	// runtime changes. Never hold these locks while running inference.
	h.main.routingMu.Lock()
	defer h.main.routingMu.Unlock()
	unlock := h.sessionOps.lock(id)
	defer unlock()
	// A runtime switch releases the session lock while compacting. An
	// append in that window would invalidate its history boundary.
	if _, switching := h.switching.Load(id); switching {
		return false, nil
	}
	r := t.Review
	reportID := "main_report_" + r.SessionID
	hasReport := func(items []session.DisplayItem) bool {
		return slices.ContainsFunc(items, func(item session.DisplayItem) bool {
			return item.ID == reportID && item.Type == session.DisplayItemAssistantMessage
		})
	}
	finish := func(delivered bool) (bool, error) {
		// Settings or permissions may have changed since a successful
		// append lost its acknowledgement. Honor the existing message.
		if !delivered {
			items, _, err := h.items.LoadItems(ctx, id)
			if err != nil {
				return false, err
			}
			delivered = hasReport(items)
		}
		return true, h.catalog.FinishReviewNotification(ctx, *t, delivered)
	}
	settings := h.mainSettings()
	if !settings.Enabled || !settings.ReviewEnabled || r.CreatedAt.Before(settings.ReviewSince) ||
		r.State != "reviewed" || r.SessionID == "" || r.Summary == "" {
		return finish(false)
	}
	task, err := h.catalog.MainTask(ctx, id, r.TaskID)
	if err != nil {
		return false, err
	}
	if !task.Notify || !task.Current(r) {
		return finish(false)
	}
	if _, err = h.validateTriggerTarget(ctx, *t); err != nil {
		if errors.Is(err, errTriggerPolicyChanged) || errors.Is(err, errTriggerWorkspaceChanged) {
			return finish(false)
		}
		return false, err
	}
	active, err := h.activeReviewSources(ctx, []workspace.Trigger{*t})
	if err != nil {
		return false, err
	}
	if !visibleReview(*t, active) {
		return finish(false)
	}

	// The display file and the catalog have separate commits. If the daemon
	// stopped between them, reconcile under the same lock as the append.
	item := session.DisplayItem{ID: reportID, Type: session.DisplayItemAssistantMessage, Role: "assistant", Content: []session.DisplayContentPart{{Type: "text", Text: r.Summary}}}
	alreadySent := errors.New("main report already delivered")
	_, err = h.items.AppendItemIf(ctx, id, item, func(items []session.DisplayItem) error {
		if hasReport(items) {
			return alreadySent
		}
		return requireIdleSession(items)
	})
	switch {
	case errors.Is(err, errSessionBusy):
		return false, nil
	case err == nil || errors.Is(err, alreadySent):
		return finish(true)
	default:
		return false, err
	}
}
