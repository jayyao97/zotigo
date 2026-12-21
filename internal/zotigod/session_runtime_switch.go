package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type runtimeSelection struct {
	Agent           string `json:"agent"`
	Profile         string `json:"profile,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

func (r runtimeSelection) storedProfile() string {
	if r.Agent == "codex" {
		return codexProfile
	}
	return r.Profile
}

func (r runtimeSelection) displayRuntime() session.DisplayRuntime {
	return session.DisplayRuntime{Agent: r.Agent, ProfileName: r.Profile, Model: r.Model, ReasoningEffort: r.ReasoningEffort}
}

func (r runtimeSelection) displayName() string {
	if r.Agent == "codex" {
		return "Codex · " + r.Model + " · " + r.ReasoningEffort
	}
	return r.Profile
}

func initialMainRuntime(s mainSettings) runtimeSelection {
	if s.InitialCodex != nil {
		return codexMainRuntime(s.InitialCodex)
	}
	return runtimeSelection{Agent: "zotigo", Profile: s.InitialProfile}
}

func codexMainRuntime(c *codexSettingsRequest) runtimeSelection {
	return runtimeSelection{Agent: "codex", Model: c.Model, ReasoningEffort: c.ReasoningEffort}
}

func storedRuntime(stored *session.Session) runtimeSelection {
	if stored.Agent == "codex" {
		return runtimeSelection{Agent: "codex", Model: stored.Model, ReasoningEffort: stored.ReasoningEffort}
	}
	return runtimeSelection{Agent: "zotigo", Profile: stored.ProfileName}
}

func (h *handler) resolveMainRuntime(ctx context.Context, target *runtimeSelection) error {
	return h.resolveRuntime(ctx, target, "")
}

func (h *handler) resolveRuntime(ctx context.Context, target *runtimeSelection, dir string) error {
	switch target.Agent {
	case "codex":
		if target.Profile != "" || target.Model == "" || target.ReasoningEffort == "" {
			return errors.New("choose a Codex model and reasoning effort")
		}
		if err := h.validateCodexSettings(ctx, target.Model, target.ReasoningEffort); err != nil {
			return errors.New("requested Codex model or effort unavailable on this host")
		}
	case "zotigo":
		if target.Model != "" || target.ReasoningEffort != "" {
			return errors.New("choose a Zotigo profile")
		}
		cfg, err := config.NewManager().LoadForDir(dir)
		if err != nil {
			return errors.New("cannot load profiles")
		}
		profile, _, err := cfg.ResolveProfile(target.Profile)
		if err != nil {
			return errors.New("configure a valid Zotigo profile first")
		}
		target.Profile = profile
	default:
		return errors.New("unknown runtime")
	}
	return nil
}

func (h *handler) handleRuntimeSwitch(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	var target switchRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&target) != nil || dec.Decode(new(any)) != io.EOF || target.Agent == "" {
		writeAPIError(w, 400, "invalid runtime selection")
		return
	}
	if err := h.switchRuntime(r.Context(), id, target.runtimeSelection, target.Handoff); err != nil {
		writeSwitchError(w, err)
		return
	}
	h.writeCurrentSession(w, r, id)
}

func (h *handler) switchRuntime(ctx context.Context, id string, target runtimeSelection, choice *handoffChoice) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	op := &switchOperation{choice: choice, cancel: cancel}
	if _, busy := h.switching.LoadOrStore(id, op); busy {
		return errHandoffPending
	}
	defer func() {
		op.mu.Lock()
		op.committing = true
		if op.cancelled {
			err = handoffError{"handoff_cancelled", "runtime unchanged"}
		} else if err != nil && choice != nil {
			var known handoffError
			if !errors.As(err, &known) {
				err = handoffError{"handoff_blocked", "session"}
			}
		}
		op.mu.Unlock()
		h.switching.Delete(id)
		if id == workerbase.MainSessionID {
			h.wakeMainAgent()
		}
	}()
	if h.catalog == nil {
		return errors.New("workspace catalog unavailable")
	}
	initial, err := h.store.Get(ctx, id)
	if err != nil || initial == nil {
		return errors.New("session not found")
	}
	dir := initial.WorkingDirectory
	if id == workerbase.MainSessionID {
		dir = ""
	}
	if err := h.resolveRuntime(ctx, &target, dir); err != nil {
		return op.blocked("destination", err)
	}
	return h.switchRuntimeChecked(ctx, id, target, op, nil)
}

type switchSnapshot struct {
	metadata  session.Metadata
	version   uint64
	workspace string
	through   uint64
	handoff   string
}

// Validate twice. Inference runs without any session or queue locks. Never
// apply a summary if another client changed the conversation meanwhile.
func (h *handler) switchRuntimeChecked(ctx context.Context, id string, target runtimeSelection, op *switchOperation, ready *switchSnapshot) error {
	store, ok := h.store.(*session.FileStore)
	if !ok {
		return errors.New("switching requires persistent session storage")
	}
	// Same lock order as queue dispatch. Do not hold these during model discovery.
	releaseQueue := h.queueOps.lock(id)

	unlock := h.sessionOps.lock(id)
	defer func() {
		if unlock != nil {
			unlock()
			releaseQueue()
		}
	}()
	if h.mainDisabled(id) {
		return errors.New("enable Main Agent first")
	}
	current, err := store.Get(ctx, id)
	if err != nil || current == nil {
		return errors.New("session unavailable")
	}
	if current.Agent != "" && current.Agent != "zotigo" && current.Agent != "codex" {
		return errors.New("unsupported source runtime")
	}
	org, err := h.catalog.GetSessionOrganization(ctx, id)
	if err != nil || org.WorkspaceID == nil || org.EffectiveArchived() || current.Capabilities.ChannelRestricted() || current.Capabilities.SessionToolsVersion < 1 {
		return errors.New("requires an active local workspace conversation with session history tools")
	}
	if id != workerbase.MainSessionID {
		if unavailable, err := h.ensureSessionActivatable(ctx, id); err != nil || unavailable != "" {
			return errors.New("workspace unavailable")
		}
		if triggers, err := h.catalog.ListTriggers(ctx, id); err != nil || len(triggers) > 0 {
			return op.blocked("watches", errors.New("finish pending callbacks and watches before switching"))
		}
		if schedules, err := h.catalog.ListSchedules(ctx, workspace.ScheduleFilter{SessionID: id}); err != nil || len(schedules) > 0 {
			return op.blocked("schedules", errors.New("remove session schedules before switching"))
		}
	}
	if storedRuntime(current).Agent == target.Agent {
		return errors.New("runtime already selected, refresh settings")
	}
	live, registered := h.registry.Get(id)
	busy := op.blocked("busy", errors.New("finish pending turns, approvals, queued input and background terminals before switching"))
	if registered && (live.Working || (live.State != SessionStateRunning && live.State != SessionStateCreated && live.State != SessionStateFailed)) {
		return busy
	}
	queue, err := h.catalog.QueuedInputs(ctx, id)
	if err != nil || len(queue) > 0 || h.subagents.busy(id) || h.workers.HasBackgroundTerminals(id) {
		return busy
	}
	if current.Agent == "codex" && current.ConversationID != "" {
		if err := h.codexSync.syncForSwitch(ctx, store, current.Metadata); err != nil {
			return op.blocked("codex_history", errors.New("cannot verify idle Codex history, finish external turns and retry"))
		}
	}
	items, _, err := h.items.LoadItems(ctx, id)
	if err != nil || requireIdleSession(items) != nil || sessionlog.HasPendingHumanRequest(items) {
		return busy
	}
	// The destination worker rebuilds its command cursor from this same log.
	// It must never replay an outstanding command from a different runtime.
	if workerbase.RecoverAppliedCommandSequence(items) != workerbase.LatestCommandSequence(items) {
		return op.blocked("busy", errors.New("wait for pending commands to finish before switching"))
	}
	if _, _, pending := pendingApprovalPolicyIntent(items); pending {
		return busy
	}
	if wal, err := store.LoadRuntimeWAL(ctx, id); err != nil || wal != nil {
		return busy
	}
	if current.AgentSnapshot.State == agent.StatePaused || len(current.AgentSnapshot.PendingActions) > 0 || len(current.AgentSnapshot.DeferredActions) > 0 {
		return busy
	}
	snapshot := switchSnapshot{metadata: current.Metadata, version: current.SnapshotVersion, workspace: *org.WorkspaceID}
	if len(items) > 0 {
		snapshot.through = items[len(items)-1].Sequence
	}
	plan, err := h.planHandoff(current, items, target)
	if err != nil {
		return err
	}
	if err := op.validate(h, current, items, plan); err != nil {
		return err
	}
	if ready == nil {
		strategy := "source"
		if op.choice != nil {
			strategy = op.choice.Strategy
			if !h.handoffPreviews.CompareAndDelete(id, op.nonce) {
				return errHandoffChanged
			}
		} else {
			h.handoffPreviews.Delete(id)
		}
		unlock()
		releaseQueue()
		unlock = nil
		// Validate the destination before charging for a summary.
		if target.Agent == "codex" && h.subagents.codex != nil {
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cfg := codexworker.Config{
				Config: workerbase.Config{SessionID: id}, WorkspaceID: *org.WorkspaceID,
				WorkingDirectory: current.WorkingDirectory, Model: target.Model, ReasoningEffort: target.ReasoningEffort,
				ApprovalPolicy: string(current.ApprovalPolicy), SessionToolsVersion: current.Capabilities.SessionToolsVersion,
			}
			if err := codexworker.ProbeRuntimeThread(probe, h.subagents.codex, cfg); err != nil {
				return op.blocked("destination", errors.New("cannot prepare Codex thread"))
			}
		} else if target.Agent == "zotigo" {
			if _, err := plan.target.prepare(); err != nil {
				return op.blocked("destination", errors.New("cannot prepare Zotigo provider"))
			}
		}
		handoff, err := h.compactForSwitch(ctx, current, items, plan, strategy)
		if err != nil {
			return err
		}
		snapshot.handoff = handoff
		return h.switchRuntimeChecked(ctx, id, target, op, &snapshot)
	}
	if ctx.Err() != nil || ready.metadata != snapshot.metadata || ready.version != snapshot.version || ready.workspace != snapshot.workspace || ready.through != snapshot.through {
		return errors.New("session changed during compaction, switch cancelled")
	}
	if !op.beginCommit(ctx) {
		return errHandoffChanged
	}
	if h.workers.Has(id) {
		stopper, ok := h.launcher.(workerStopper)
		if !ok {
			return errors.New("wait for the idle worker to exit")
		}
		stop, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := stopper.Stop(stop, id); err != nil {
			return errors.New("cannot stop idle worker")
		}
		closeDetachedWorker(h.workers.Detach(id))
	}
	if err := store.Lock(ctx, id); err != nil {
		return busy
	}
	defer func() { _ = store.Unlock(context.Background(), id) }()
	profile := target.storedProfile()
	if err := store.SwitchRuntime(ctx, id, target.Agent, profile, target.Model, target.ReasoningEffort, ready.handoff); err != nil {
		return op.blocked("storage", errors.New("cannot save runtime switch"))
	}
	if registered {
		meta := current.Metadata
		meta.Agent, meta.ProfileName, meta.Model, meta.ReasoningEffort = target.Agent, profile, target.Model, target.ReasoningEffort
		meta.ConversationID = ""
		next := sessionFromMetadata(meta, SessionStateCreated, true)
		next.workerActivation = live.workerActivation + 1
		h.registry.Add(next)
	}
	// The authoritative boundary is committed with the runtime. A missing
	// timeline separator must never cause a second switch or undo that commit.
	previous := storedRuntime(current)
	publish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := h.items.AppendItem(publish, id, session.DisplayItem{
		Type: session.DisplayItemProfileChanged,
		Profile: &session.DisplayProfileChange{
			CommandID: sessionlog.NewID("runtime"), From: previous.displayName(), To: target.displayName(),
			RuntimeChange: &session.DisplayRuntimeChange{From: previous.displayRuntime(), To: target.displayRuntime()},
		},
	}); err != nil {
		log.Printf("session: runtime switched but could not append display marker: %v", err)
	}
	return nil
}
