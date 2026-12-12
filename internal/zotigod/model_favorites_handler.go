package zotigod

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/jayyao97/zotigo/core/config"
)

func (h *handler) handleModelFavorites(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var change *config.ModelFavoritesChange
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		change = &config.ModelFavoritesChange{}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		d.DisallowUnknownFields()
		if d.Decode(change) != nil || d.Decode(&struct{}{}) != io.EOF || !change.Valid() {
			writeAPIError(w, 400, "invalid model favorites request")
			return
		}
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	items, err := config.ModelFavorites(change)
	if err != nil {
		writeAPIError(w, 500, "could not access model favorites")
		return
	}
	writeAPIJSON(w, 200, map[string]any{"items": items})
}
