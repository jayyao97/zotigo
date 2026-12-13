package zotigod

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/jayyao97/zotigo/core/workspace"
)

func (h *handler) handleArchives(w http.ResponseWriter, r *http.Request) {
	if !h.requireCatalog(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	limit := 100
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > 200 {
			writeAPIError(w, 400, "invalid archive limit")
			return
		}
		limit = n
	}
	var cursor catalogSessionCursor
	if q.Has("cursor") {
		b, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
		if err != nil || len(b) > 512 || json.Unmarshal(b, &cursor) != nil || cursor.At <= 0 || cursor.ID == "" {
			writeAPIError(w, 400, "invalid archive cursor")
			return
		}
	}
	items, err := h.catalog.RecentArchives(r.Context(), cursor.At, cursor.ID, limit+1)
	if err != nil {
		h.writeCatalogError(w, err)
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		b, _ := json.Marshal(catalogSessionCursor{At: last.At, ID: last.Kind + ":" + last.ID})
		next = base64.RawURLEncoding.EncodeToString(b)
	}
	writeAPIJSON(w, http.StatusOK, struct {
		Items []workspace.ArchiveEntry `json:"items"`
		Next  string                   `json:"next_cursor,omitempty"`
	}{items, next})
}
