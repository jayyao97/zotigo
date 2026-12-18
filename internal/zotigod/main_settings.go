package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type mainSettings struct {
	ContextEnabled bool      `json:"context_enabled"`
	ContextProfile string    `json:"context_profile"`
	ContextSince   time.Time `json:"context_since"`
	Enabled        bool      `json:"enabled"`
	ReviewEnabled  bool      `json:"review_enabled"`
	InitialProfile string    `json:"initial_profile"`
	ReviewProfile  string    `json:"review_profile"`
	ReviewSince    time.Time `json:"review_since"`
}

type mainController struct {
	routingMu     sync.RWMutex
	homeMu        sync.Mutex
	mu            sync.Mutex
	settings      mainSettings
	cancel        context.CancelFunc
	contextCancel context.CancelFunc
}

const mainSettingsFile = "main-agent-settings.json"

func (h *handler) loadMainSettings() {
	var settings mainSettings
	data, err := os.ReadFile(filepath.Join(h.sessionStoreRoot(), mainSettingsFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Legacy opt-in exposes the assistant. Sending excerpts to an
		// evaluator requires a separate, explicit setting.
		settings.Enabled = os.Getenv("ZOTIGO_MAIN_AGENT") == "1"
	case err != nil || json.Unmarshal(data, &settings) != nil:
		log.Print("cannot read Main Agent settings, disabling Main Agent")
		settings = mainSettings{}
	}
	h.main.settings = settings
}

func (h *handler) mainSettings() mainSettings {
	h.main.mu.Lock()
	defer h.main.mu.Unlock()
	return h.main.settings
}

func (h *handler) mainEnabled() bool {
	return h.mainWake != nil && h.mainSettings().Enabled
}

func (h *handler) mainDisabled(id string) bool {
	return id == workerbase.MainSessionID && !h.mainEnabled()
}

func (h *handler) handleMainSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var change struct {
		ContextEnabled *bool   `json:"context_enabled"`
		ContextProfile *string `json:"context_profile"`
		Enabled        *bool   `json:"enabled"`
		ReviewEnabled  *bool   `json:"review_enabled"`
		InitialProfile *string `json:"initial_profile"`
		ReviewProfile  *string `json:"review_profile"`
	}
	if r.Method == http.MethodPatch {
		// Never hold the health or routing locks while waiting for client input.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&change) != nil || dec.Decode(new(any)) != io.EOF || (change.Enabled == nil && change.ReviewEnabled == nil && change.InitialProfile == nil && change.ReviewProfile == nil && change.ContextProfile == nil && change.ContextEnabled == nil) {
			writeAPIError(w, 400, "invalid Main Agent settings")
			return
		}
		// Complete any admitted delegation and its watch before switching off.
		// Tools waiting for workspace locks have not entered admission yet.
		h.main.routingMu.Lock()
		defer h.main.routingMu.Unlock()
	}
	// Serialize the initial profile choice with first use.
	unlock := h.sessionOps.lock(workerbase.MainSessionID)
	defer unlock()
	session, err := h.store.Get(r.Context(), workerbase.MainSessionID)
	if err != nil && r.Method == http.MethodGet {
		writeAPIError(w, 500, "cannot read Main Agent session")
		return
	}
	h.main.mu.Lock()
	defer h.main.mu.Unlock()
	settings := h.main.settings
	if r.Method == http.MethodPatch {
		if change.InitialProfile != nil && (session != nil || err != nil) {
			writeAPIError(w, 409, "change the existing profile in the main conversation")
			return
		}
		for _, field := range []struct{ src, dest *string }{{change.ContextProfile, &settings.ContextProfile}, {change.InitialProfile, &settings.InitialProfile}, {change.ReviewProfile, &settings.ReviewProfile}} {
			src, dest := field.src, field.dest
			if src == nil {
				continue
			}
			*dest = strings.TrimSpace(*src)
			if *dest != "" {
				name, ok, err := resolveProfileForDirectory("", *dest)
				if err != nil || !ok {
					writeAPIError(w, 400, "unknown global profile")
					return
				}
				*dest = name
			}
		}
		if change.Enabled != nil {
			settings.Enabled = *change.Enabled
		}
		if change.ReviewEnabled != nil {
			settings.ReviewEnabled = *change.ReviewEnabled
		}
		if change.ContextEnabled != nil {
			settings.ContextEnabled = *change.ContextEnabled
		}
		if !settings.Enabled {
			settings.ContextEnabled = false
			settings.ReviewEnabled = false
		}
		if settings.ContextEnabled && !h.main.settings.ContextEnabled {
			settings.ContextSince = time.Now().UTC()
		}
		if settings.ReviewEnabled && !h.main.settings.ReviewEnabled {
			settings.ReviewSince = time.Now().UTC()
		}
		dir := h.sessionStoreRoot()
		if err := saveSessionToolOperation(dir, filepath.Join(dir, mainSettingsFile), settings); err != nil {
			writeAPIError(w, 500, "cannot save Main Agent settings")
			return
		}
		h.main.settings = settings
		if !settings.ContextEnabled && h.main.contextCancel != nil {
			h.main.contextCancel()
		}
		if !settings.ReviewEnabled && h.main.cancel != nil {
			h.main.cancel()
		}
		select {
		case h.mainWake <- struct{}{}:
		default:
		}
	}
	profile := ""
	if session != nil {
		profile = session.ProfileName
	}
	writeAPIJSON(w, 200, struct {
		mainSettings
		CurrentProfile string `json:"current_profile"`
	}{settings, profile})
}
