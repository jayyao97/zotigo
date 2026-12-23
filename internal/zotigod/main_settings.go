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

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type mainSettings struct {
	InitialApproval agent.ApprovalPolicy  `json:"initial_approval_policy,omitempty"`
	InitialCodex    *codexSettingsRequest `json:"initial_codex,omitempty"`
	ContextCodex    *codexSettingsRequest `json:"context_codex,omitempty"`
	ReviewCodex     *codexSettingsRequest `json:"review_codex,omitempty"`

	TrackingEnabled bool      `json:"tracking_enabled"`
	TrackingSince   time.Time `json:"tracking_since,omitzero"`
	ContextEnabled  bool      `json:"context_enabled"`
	ContextProfile  string    `json:"context_profile"`
	ContextSince    time.Time `json:"context_since"`
	InboxEnabled    bool      `json:"inbox_enabled"`
	InboxSince      time.Time `json:"inbox_since,omitzero"`
	Enabled         bool      `json:"enabled"`
	ReviewEnabled   bool      `json:"review_enabled"`
	InitialProfile  string    `json:"initial_profile"`
	ReviewProfile   string    `json:"review_profile"`
	ReviewSince     time.Time `json:"review_since"`
}

type mainController struct {
	routingMu     sync.RWMutex
	homeMu        sync.Mutex
	mu            sync.Mutex
	settings      mainSettings
	cancel        context.CancelFunc
	contextCancel context.CancelFunc
	inboxCancel   context.CancelFunc
	excerpts      map[string]activityExcerpt
}

func (s mainSettings) allowsReview(registered time.Time) bool {
	return s.Enabled && s.ReviewEnabled && !registered.Before(s.ReviewSince)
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
	type patch struct {
		InitialApproval *agent.ApprovalPolicy `json:"initial_approval_policy"`
		InitialCodex    *codexSettingsRequest `json:"initial_codex,omitempty"`
		ContextCodex    *codexSettingsRequest `json:"context_codex,omitempty"`
		ReviewCodex     *codexSettingsRequest `json:"review_codex,omitempty"`
		Switch          *switchRequest        `json:"switch_runtime,omitempty"`
		TrackingEnabled *bool                 `json:"tracking_enabled"`
		ContextEnabled  *bool                 `json:"context_enabled"`
		InboxEnabled    *bool                 `json:"inbox_enabled"`
		ContextProfile  *string               `json:"context_profile"`
		Enabled         *bool                 `json:"enabled"`
		ReviewEnabled   *bool                 `json:"review_enabled"`
		InitialProfile  *string               `json:"initial_profile"`
		ReviewProfile   *string               `json:"review_profile"`
	}
	var change patch
	if r.Method == http.MethodPatch {
		// Never hold the health or routing locks while waiting for client input.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&change) != nil || dec.Decode(new(any)) != io.EOF || change == (patch{}) {
			writeAPIError(w, 400, "invalid Main Agent settings")
			return
		}
		if change.Switch != nil {
			if change != (patch{Switch: change.Switch}) {
				writeAPIError(w, 400, "switch runtime separately")
				return
			}
			if err := h.switchRuntime(r.Context(), workerbase.MainSessionID, change.Switch.runtimeSelection, change.Switch.Handoff); err != nil {
				writeSwitchError(w, err)
				return
			}
		}
		for _, c := range []*codexSettingsRequest{change.InitialCodex, change.ContextCodex, change.ReviewCodex} {
			if c != nil {
				choice := codexMainRuntime(c)
				if err := h.resolveMainRuntime(r.Context(), &choice); err != nil {
					writeAPIError(w, 400, err.Error())
					return
				}
			}
		}
		if change.Switch == nil {
			// Complete any admitted delegation and its watch before switching off.
			// Tools waiting for workspace locks have not entered admission yet.
			h.main.routingMu.Lock()
			defer h.main.routingMu.Unlock()
		}
	}
	// Serialize the initial profile choice with first use.
	unlock := h.sessionOps.lock(workerbase.MainSessionID)
	defer unlock()
	session, err := h.store.Get(r.Context(), workerbase.MainSessionID)
	if err != nil && (r.Method == http.MethodGet || change.Switch != nil) {
		writeAPIError(w, 500, "cannot read Main Agent session")
		return
	}
	h.main.mu.Lock()
	defer h.main.mu.Unlock()
	settings := h.main.settings
	if r.Method == http.MethodPatch && change.Switch == nil {
		if change.InitialApproval != nil {
			if change.Enabled == nil || !*change.Enabled {
				writeAPIError(w, 400, "choose initial approval when enabling Main Agent")
				return
			}
			if session != nil || err != nil || settings.Enabled || settings.InitialApproval != "" {
				writeAPIError(w, 409, "change access in the existing main conversation")
				return
			}
			policy, policyErr := workerbase.NormalizeSessionApprovalPolicy(*change.InitialApproval, false)
			if policyErr != nil {
				writeAPIError(w, 400, policyErr.Error())
				return
			}
			settings.InitialApproval = policy
		}
		if (change.InitialProfile != nil || change.InitialCodex != nil) && (session != nil || err != nil) {
			writeAPIError(w, 409, "change the existing model in the main conversation or switch runtime")
			return
		}
		for _, field := range []struct {
			src, dest *string
			codex     *codexSettingsRequest
			selected  **codexSettingsRequest
		}{
			{change.ContextProfile, &settings.ContextProfile, change.ContextCodex, &settings.ContextCodex},
			{change.InitialProfile, &settings.InitialProfile, change.InitialCodex, &settings.InitialCodex},
			{change.ReviewProfile, &settings.ReviewProfile, change.ReviewCodex, &settings.ReviewCodex},
		} {
			src, dest := field.src, field.dest
			if field.codex != nil {
				if src != nil {
					writeAPIError(w, 400, "choose either a profile or Codex")
					return
				}
				*field.selected = field.codex
				*dest = ""
				continue
			}
			if src == nil {
				continue
			}
			*field.selected = nil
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
		if change.TrackingEnabled != nil {
			if *change.TrackingEnabled && !settings.ContextEnabled {
				writeAPIError(w, 400, "enable automatic session summaries first")
				return
			}
			settings.TrackingEnabled = *change.TrackingEnabled
		}
		if !settings.ContextEnabled {
			settings.TrackingEnabled = false
		}
		if settings.TrackingEnabled && !h.main.settings.TrackingEnabled {
			settings.TrackingSince = time.Now().UTC()
		}
		if change.InboxEnabled != nil {
			if *change.InboxEnabled && !settings.ContextEnabled {
				writeAPIError(w, 400, "enable Main Agent and automatic session summaries first")
				return
			}
			if *change.InboxEnabled && session == nil {
				writeAPIError(w, 409, "open the main conversation before enabling reminders")
				return
			}
			settings.InboxEnabled = *change.InboxEnabled
		}
		if !settings.ContextEnabled {
			settings.InboxEnabled = false
		}
		if settings.InboxEnabled && !h.main.settings.InboxEnabled {
			settings.InboxSince = time.Now().UTC()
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
		if !settings.InboxEnabled && h.main.inboxCancel != nil {
			h.main.inboxCancel()
		}
		if !settings.ContextEnabled {
			h.main.excerpts = nil
		}
		if !settings.ContextEnabled && h.main.contextCancel != nil {
			h.main.contextCancel()
		}
		if !settings.ReviewEnabled && h.main.cancel != nil {
			h.main.cancel()
		}
		h.wakeMainAgent()
	}
	profile := ""
	var current *runtimeSelection
	if session != nil {
		active := storedRuntime(session)
		current = &active
		profile = active.Profile
	}
	writeAPIJSON(w, 200, struct {
		mainSettings
		InboxSupported        bool              `json:"inbox_supported"`
		DefaultDispatchNotify bool              `json:"default_dispatch_notify"`
		ChooseInitialApproval bool              `json:"choose_initial_approval"`
		CurrentProfile        string            `json:"current_profile"`
		RuntimeSelection      bool              `json:"runtime_selection"`
		RuntimeHandoffChoice  bool              `json:"runtime_handoff_choice"`
		TaskFollowupReview    bool              `json:"task_followup_review"`
		Current               *runtimeSelection `json:"current_runtime,omitempty"`
	}{mainSettings: settings, InboxSupported: true, DefaultDispatchNotify: true, ChooseInitialApproval: session == nil && err == nil && !settings.Enabled && settings.InitialApproval == "", CurrentProfile: profile, RuntimeSelection: true, RuntimeHandoffChoice: true, TaskFollowupReview: true, Current: current})
}
