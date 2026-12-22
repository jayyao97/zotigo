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

// Never let participation in one part silence an unrelated part. Older
// journals and explicit requests have no default-report marker.
func canSkipDuplicate(task workspace.MainTask, events []reviewEvidence) bool {
	if !task.NotifyByDefault || !task.Notify || task.NotifyWhen != "" || len(events) == 0 {
		return false
	}
	for _, e := range events {
		if e.Origin != "main_agent" || !e.Direct || !e.hasUserText || e.Outcome != string(session.DisplayItemTurnCompleted) {
			return false
		}
	}
	return true
}

// Conditional reports need an explicit match. Default reports go through
// unless review explicitly confirms an acknowledged, verified duplicate.
func reviewNotification(task workspace.MainTask, verdict, summary string, checkDuplicate bool) (string, string) {
	if !task.Notify || summary == "" {
		return summary, ""
	}
	line, body, _ := strings.Cut(summary, "\n")
	line, body = strings.TrimSpace(line), strings.TrimSpace(body)
	if line == "ALERT" || line == "NO_ALERT" {
		if body == "" {
			// A decision alone is not a report. Keep it on the board.
			return summary, "suppressed"
		}
		if line == "NO_ALERT" && (task.NotifyWhen != "" || (checkDuplicate && verdict == "VERIFIED")) {
			return body, "suppressed"
		}
		return body, "pending"
	}
	if task.NotifyWhen != "" {
		return summary, "suppressed"
	}
	return summary, "pending"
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
	if f := r.Followup; f != nil {
		// A later result has its own durable delivery, distinct from the
		// original blocker. A shared decision can cover several tasks.
		reportID = "main_report_" + f.SessionID + "_" + t.ID
	}
	finish := func(delivered bool) (bool, error) {
		// Settings or permissions may have changed since a successful
		// append lost its acknowledgement. Honor the existing message.
		if !delivered {
			items, _, err := h.items.LoadItems(ctx, id)
			if err != nil {
				return false, err
			}
			delivered = hasMainReport(items, reportID)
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
	if f := r.Followup; f != nil && !h.catalog.FollowupUnread(ctx, t.WatchSessionID, f.Through) {
		return finish(false)
	}

	report := reviewReport(*t)
	report.Title = boundedToolText(strings.Join(strings.Fields(task.Goal), " "), 100)
	sent, err := h.appendMainReport(ctx, reportID, r.Summary, report)
	if err != nil || !sent {
		return false, err
	}
	return finish(true)
}

func hasMainReport(items []session.DisplayItem, reportID string) bool {
	return slices.ContainsFunc(items, func(item session.DisplayItem) bool {
		return item.ID == reportID && item.Type == session.DisplayItemAssistantMessage
	})
}

func reviewReport(t workspace.Trigger) *session.DisplayReport {
	r := t.Review
	report := &session.DisplayReport{Kind: "task", TaskID: r.TaskID, Version: r.Version}
	seen := map[string]bool{}
	for _, id := range append([]string{t.WatchSessionID}, r.Sources...) {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		link := session.ReportSource{Session: id}
		if id == t.WatchSessionID {
			link.Through = r.TargetSequence
			if f := r.Followup; f != nil {
				link.Sequence, link.Through = f.Sequence, 0
			}
		}
		report.Sources = append(report.Sources, link)
	}
	return report
}

// Caller holds the main session operation lock.
func (h *handler) appendMainReport(ctx context.Context, reportID, text string, report *session.DisplayReport) (bool, error) {
	// The display file and the catalog have separate commits. If the daemon
	// stopped between them, reconcile under the same lock as the append.
	item := session.DisplayItem{Report: report, ID: reportID, Type: session.DisplayItemAssistantMessage, Role: "assistant", Content: []session.DisplayContentPart{{Type: "text", Text: text}}}
	alreadySent := errors.New("main report already delivered")
	_, err := h.items.AppendItemIf(ctx, workerbase.MainSessionID, item, func(items []session.DisplayItem) error {
		if hasMainReport(items, reportID) {
			return alreadySent
		}
		return requireIdleSession(items)
	})
	switch {
	case errors.Is(err, errSessionBusy):
		return false, nil
	case err == nil || errors.Is(err, alreadySent):
		return true, nil
	default:
		return false, err
	}
}
