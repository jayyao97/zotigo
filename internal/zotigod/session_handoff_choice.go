package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type switchRequest struct {
	runtimeSelection
	Handoff *handoffChoice `json:"handoff,omitempty"`
}
type handoffChoice struct {
	Strategy    string `json:"strategy"`
	Revision    string `json:"revision"`
	OperationID string `json:"operation_id"`
}

type handoffPreview struct {
	Background         *handoffBackground `json:"background,omitempty"`
	Mode               string             `json:"mode"`
	VisibleMessages    int                `json:"visible_messages"`
	HasExistingSummary bool               `json:"has_existing_summary"`
	Revision           string             `json:"revision"`
	OperationID        string             `json:"operation_id"`
	Source             runtimeSelection   `json:"source"`
	Target             runtimeSelection   `json:"target"`
	SourceLabel        string             `json:"source_label"`
	TargetLabel        string             `json:"target_label"`
}

// Only effective followers of the main runtime are affected. Background
// inference resolves profiles globally even if the workspace overrides them.
type handoffBackground struct {
	Summaries bool   `json:"summaries"`
	Reviews   bool   `json:"reviews"`
	Reminders bool   `json:"reminders"`
	Label     string `json:"label,omitempty"`
}

type handoffError struct{ code, reason string }

func (e handoffError) Error() string { return e.code + ": " + e.reason }

var errHandoffChanged = handoffError{"handoff_changed", "refresh the handoff preview"}
var errHandoffPending = handoffError{"handoff_pending", "runtime switch already in progress"}

func writeSwitchError(w http.ResponseWriter, err error) {
	var problem handoffError
	if errors.As(err, &problem) {
		writeAPIErrorCode(w, 409, problem.code, problem.Error())
		return
	}
	writeAPIError(w, 409, err.Error())
}

// Bind the model actually used for inference to the same config snapshot as
// the confirmation. Only a host name, never URL credentials or a path, is shown.
type handoffModel struct {
	runtimeSelection
	profile *config.ProfileConfig
}

func (m handoffModel) label() string {
	if m.Agent == "codex" {
		return m.displayName()
	}
	label := "Zotigo · " + m.Profile
	if m.profile == nil {
		return label
	}
	label += " · " + m.profile.Provider
	if u, err := url.Parse(m.profile.BaseURL); err == nil && u.Hostname() != "" {
		label += " (" + u.Hostname() + ")"
	}
	return label + " · " + m.profile.Model
}

func (m handoffModel) prepare() (mainInference, error) {
	model := mainInference{runtimeSelection: m.runtimeSelection}
	if m.Agent == "codex" {
		return model, nil
	}
	if m.profile == nil {
		return model, errors.New("profile unavailable")
	}
	model.Model = m.profile.Model
	var err error
	model.provider, err = providers.NewProvider(*m.profile)
	return model, err
}

type handoffPlan struct {
	source, target handoffModel
	excerpt        conversationHandoff
	background     *handoffBackground
	globalProfile  *config.ProfileConfig
}

func (h *handler) planHandoff(current *session.Session, items []session.DisplayItem, target runtimeSelection) (handoffPlan, error) {
	p := handoffPlan{
		source:  handoffModel{runtimeSelection: storedRuntime(current)},
		target:  handoffModel{runtimeSelection: target},
		excerpt: buildHandoff(current, items, priorCompactSummary(current), excerptBudget),
	}
	if p.source.Agent == target.Agent {
		return p, errors.New("runtime already selected, refresh settings")
	}
	native := &p.source
	if target.Agent == "zotigo" {
		native = &p.target
	}
	cfg, err := config.NewManager().LoadForDir(current.WorkingDirectory)
	if err == nil {
		name, profile, resolveErr := cfg.ResolveProfile(native.Profile)
		if resolveErr == nil {
			native.Profile = name
			native.profile = &profile
		}
	}
	// Losing access to the old profile must not prevent recovery via the new one.
	if native.profile == nil && target.Agent == "zotigo" {
		return p, errors.New("cannot prepare Zotigo provider")
	}
	if current.ID == workerbase.MainSessionID {
		settings := h.mainSettings()
		bg := &handoffBackground{
			Summaries: settings.ContextEnabled && settings.ContextProfile == "" && settings.ContextCodex == nil,
			Reviews:   settings.ReviewEnabled && settings.ReviewProfile == "" && settings.ReviewCodex == nil,
			Reminders: settings.InboxEnabled,
		}
		p.background = bg
		if bg.Summaries || bg.Reviews || bg.Reminders {
			recipient := p.target
			if target.Agent == "zotigo" {
				global, err := config.NewManager().LoadForDir("")
				if err != nil {
					return p, errors.New("cannot prepare background profile")
				}
				name, profile, err := global.ResolveProfile(target.Profile)
				if err != nil {
					return p, errors.New("cannot prepare background profile")
				}
				recipient.Profile, recipient.profile = name, &profile
				p.globalProfile = &profile
			}
			bg.Label = recipient.label()
		}
	}
	return p, nil
}

func (p handoffPlan) revision(current *session.Session, items []session.DisplayItem, nonce, operationID string) string {
	// Hash exactly the bounded input, in addition to the display boundary. This
	// also catches a corrected or edited display row with the same sequence.
	data, _ := json.Marshal(buildHandoff(current, items, p.excerpt.CompactSummary, compactBudget))
	endpoints, err := json.Marshal([]*config.ProfileConfig{p.source.profile, p.target.profile, p.globalProfile})
	if err != nil {
		return "" // Refuse a preview when we cannot bind the exact configuration.
	}
	selections, _ := json.Marshal([]runtimeSelection{p.source.runtimeSelection, p.target.runtimeSelection})
	background, _ := json.Marshal(p.background)
	return toolDigest(nonce, operationID, current.ID, strconv.FormatUint(current.SnapshotVersion, 10), string(selections), string(endpoints), string(data), string(background))
}

func decodeHandoff(w http.ResponseWriter, r *http.Request, body any) bool {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, 405, "method not allowed")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(body) != nil || dec.Decode(new(any)) != io.EOF {
		writeAPIError(w, 400, "invalid handoff request")
		return false
	}
	return true
}

func (h *handler) handleHandoffPreview(w http.ResponseWriter, r *http.Request, id string) {
	var target runtimeSelection
	if !decodeHandoff(w, r, &target) {
		return
	}
	ctx := r.Context()
	if _, busy := h.switching.Load(id); busy {
		writeSwitchError(w, errHandoffPending)
		return
	}
	current, err := h.store.Get(ctx, id)
	if err != nil || current == nil || h.catalog == nil || h.mainDisabled(id) {
		writeAPIError(w, 409, "session unavailable")
		return
	}
	org, err := h.catalog.GetSessionOrganization(ctx, id)
	if err != nil || org.WorkspaceID == nil || org.EffectiveArchived() || current.Capabilities.ChannelRestricted() || current.Capabilities.SessionToolsVersion < 1 {
		writeAPIError(w, 409, "requires an active local workspace conversation with session history tools")
		return
	}
	// No Codex discovery, external synchronization or inference on preview.
	if target.Agent == "codex" {
		if target.Profile != "" || target.Model == "" || target.ReasoningEffort == "" {
			writeAPIError(w, 400, "choose a Codex model and reasoning effort")
			return
		}
	} else {
		dir := current.WorkingDirectory
		if id == workerbase.MainSessionID {
			dir = ""
		}
		if err := h.resolveRuntime(ctx, &target, dir); err != nil {
			writeAPIError(w, 400, err.Error())
			return
		}
	}
	items, _, err := h.items.LoadItems(ctx, id)
	if err != nil {
		writeAPIError(w, 409, "session history unavailable")
		return
	}
	plan, err := h.planHandoff(current, items, target)
	if err != nil {
		writeSwitchError(w, err)
		return
	}
	nonce, _ := h.handoffPreviews.LoadOrStore(id, sessionlog.NewID("preview"))
	op := sessionlog.NewID("switch")
	result := handoffPreview{
		Background:  plan.background,
		OperationID: op, Mode: "summary",
		Source: plan.source.runtimeSelection, Target: plan.target.runtimeSelection,
		SourceLabel: plan.source.label(), TargetLabel: plan.target.label(),
		HasExistingSummary: plan.excerpt.CompactSummary != "",
		Revision:           plan.revision(current, items, nonce.(string), op),
	}
	if result.Revision == "" {
		writeAPIError(w, 409, "cannot verify model configuration")
		return
	}
	if plan.excerpt.fitsDirectly() {
		result.Mode = "direct"
	}
	for _, item := range items {
		if _, text := handoffText(item); text != "" {
			result.VisibleMessages++
		}
	}
	writeAPIJSON(w, 200, result)
}

// A preview is single-use even if the provider times out or the client loses
// the response. Sibling previews and all previews from a prior daemon expire.
type switchOperation struct {
	choice                *handoffChoice
	nonce                 string
	mu                    sync.Mutex
	cancel                context.CancelFunc
	cancelled, committing bool
}

func (op *switchOperation) blocked(reason string, legacy error) error {
	if op.choice == nil {
		return legacy
	}
	return handoffError{"handoff_blocked", reason}
}

func (op *switchOperation) validate(h *handler, current *session.Session, items []session.DisplayItem, plan handoffPlan) error {
	c := op.choice
	// Older clients use the original automatic policy.
	if c == nil {
		return nil
	}
	if op.nonce == "" {
		nonce, ok := h.handoffPreviews.Load(current.ID)
		if !ok {
			return errHandoffChanged
		}
		op.nonce = nonce.(string)
	}
	if c.OperationID == "" || c.Revision == "" || c.Revision != plan.revision(current, items, op.nonce, c.OperationID) {
		return errHandoffChanged
	}
	switch c.Strategy {
	case "direct":
		if !plan.excerpt.fitsDirectly() {
			return errHandoffChanged
		}
	case "source", "target", "existing_context":
		if plan.excerpt.fitsDirectly() {
			return errHandoffChanged
		}
	default:
		return errors.New("invalid handoff strategy")
	}
	return nil
}

func (op *switchOperation) beginCommit(ctx context.Context) bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.cancelled || ctx.Err() != nil {
		return false
	}
	op.committing = true
	return true
}

func (op *switchOperation) requestCancel(id string) bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.committing || op.choice == nil || id == "" || op.choice.OperationID != id {
		return false
	}
	op.cancelled = true
	op.cancel()
	return true
}

func (h *handler) handleHandoffCancel(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		OperationID string `json:"operation_id"`
	}
	if !decodeHandoff(w, r, &body) {
		return
	}
	active, _ := h.switching.Load(id)
	op, ok := active.(*switchOperation)
	if !ok || !op.requestCancel(body.OperationID) {
		writeSwitchError(w, errHandoffChanged)
		return
	}
	writeAPIJSON(w, 200, map[string]bool{"cancelled": true})
}
