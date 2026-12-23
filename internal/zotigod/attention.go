package zotigod

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

const liveRequestEventLimit = 256

type attentionEntry struct {
	Kind     string `json:"kind"`
	Session  string `json:"session,omitempty"`
	Title    string `json:"title"`
	Sequence uint64 `json:"sequence,omitempty"`
	Task     string `json:"task,omitempty"`
	Version  int    `json:"version,omitempty"`
	Evidence string `json:"evidence,omitempty"`
}

func (h *handler) handleAttention(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	if len(q.Get("q")) > 512 {
		writeAPIError(w, 400, "query too long")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	const id = workerbase.MainSessionID
	links, err := h.catalog.AttentionLinks(ctx, id, q.Get("q"), false)
	if err == nil && h.mainEnabled() {
		var tasks []workspace.AttentionLink
		if q.Has("q") {
			tasks, err = h.catalog.TaskMentions(ctx, id, q.Get("q"))
		} else {
			tasks, err = h.catalog.AttentionLinks(ctx, id, "", true)
		}
		links = append(links, tasks...)
	}
	var pending []attentionEntry
	var partial bool
	if err == nil && !q.Has("q") {
		pending, partial, err = h.attentionRequests(ctx)
	}
	if err != nil {
		writeAPIError(w, 500, "cannot load attention")
		return
	}
	writeAPIJSON(w, 200, map[string]any{"links": append([]workspace.AttentionLink{}, links...), "pending": append([]attentionEntry{}, pending...), "partial": partial})
}

func (h *handler) attentionRequests(ctx context.Context) ([]attentionEntry, bool, error) {
	const main = workerbase.MainSessionID
	var out []attentionEntry
	var partial bool
	var ids []string
	for _, s := range h.registry.List() {
		if s.Working && s.ChannelToolsVersion == 0 {
			ids = append(ids, s.ID)
		}
	}
	visible, err := h.catalog.ContextSources(ctx, main, ids)
	if err != nil {
		return nil, false, err
	}
	visible[main] = h.mainEnabled()
	if store, ok := h.store.(*session.FileStore); ok {
		for _, id := range ids {
			if !visible[id] {
				continue
			}
			page, _, e := store.ReadDisplayPage(ctx, id, session.DisplayPageQuery{ContentKind: session.DisplayContentEvent, Limit: liveRequestEventLimit}, session.DisplayTimeWindow{})
			if errors.Is(e, session.ErrDisplayIndexPending) {
				// Never block the other sessions on a background index rebuild.
				partial = true
				continue
			}
			if e != nil {
				return nil, false, e
			}
			for _, p := range sessionlog.LivePendingRequests(page) {
				title := id
				if org, e := h.catalog.GetSessionOrganization(ctx, id); e == nil && org.Title != nil {
					title = *org.Title
				}
				out = append(out, attentionEntry{Kind: p.Kind, Session: id, Title: title, Sequence: p.Sequence})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Session == out[j].Session {
			return out[i].Sequence < out[j].Sequence
		}
		return out[i].Session < out[j].Session
	})
	if !h.mainEnabled() {
		return out, partial, nil
	}
	rows, err := h.catalog.AttentionReceipts(ctx, main)
	if err != nil {
		return nil, false, err
	}
	active, err := h.activeReviewSources(ctx, rows)
	if err != nil {
		return nil, false, err
	}
	versions, err := h.catalog.TaskVersions(ctx, main, rows)
	if err != nil {
		return nil, false, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	for _, tr := range rows {
		r := tr.Review
		if r == nil || tr.State != "fired" || r.State != "reviewed" || r.Verdict != "needs_user" || r.Notification != "delivered" {
			continue
		}
		v := versions[r.TaskID]
		if len(v) == 0 || !v[0].Current(r) || !v[0].Notify || !visibleReview(tr, active) {
			continue
		}
		stamp := r.FinishedAt
		if r.Followup != nil {
			stamp = r.Followup.FinishedAt
		}
		out = append(out, attentionEntry{Kind: "decision", Title: v[0].Goal, Task: r.TaskID, Version: r.Version, Evidence: tr.ID + "-" + stamp.UTC().Format(time.RFC3339Nano)})
	}
	return out, partial, nil
}
