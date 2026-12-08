package zotigod

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/debug"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

// Sessions are named by the daemon, not by whichever client happens to be
// watching. A session is named twice at most: from its opening message as
// soon as it is accepted, so lists show a real name within seconds, and again
// after its first successfully completed turn, when the answer makes the
// topic clear. Neither replaces a title someone set (see SetAutoSessionTitle).
const (
	autoTitleFromMessage = 1
	autoTitleFromTurn    = 2
)

// Retries cover a provider that is briefly unavailable. Naming never blocks
// anything, and a session that could not be named keeps showing its prompt.
var autoTitleRetryDelays = []time.Duration{5 * time.Second, 20 * time.Second}

const (
	autoTitleWorkers   = 2
	autoTitleQueueSize = 256
)

// autoTitler names sessions in the background. Callers only report that a
// session changed (a message was accepted, a turn ended, history was
// imported); the job reads the session to decide what, if anything, to do.
// A session has at most one job queued, running or waiting to retry, so its
// steps and its Codex thread name are written in order and a later request
// while a job is out is folded into it.
type autoTitler struct {
	h    *handler
	ctx  context.Context
	jobs chan string
	mu   sync.Mutex
	// owned sessions have a job queued, running or waiting to retry; again
	// records a request that arrived meanwhile, to run once it finishes.
	owned map[string]bool
	again map[string]bool
	// retries carries sessions whose retry delay has passed back to the
	// workers. Unlike jobs it is never full-dropped: the timer goroutine
	// waits for a worker, so a session keeps its place and only the workers
	// ever call the model.
	retries chan string
	// retry runs a delayed attempt on its own goroutine; tests replace it.
	retry func(time.Duration, func())
	// attempts counts consecutive failures per owned session.
	attempts map[string]int
}

func newAutoTitler(h *handler, ctx context.Context) *autoTitler {
	t := &autoTitler{
		h:        h,
		ctx:      ctx,
		jobs:     make(chan string, autoTitleQueueSize),
		retries:  make(chan string),
		owned:    make(map[string]bool),
		again:    make(map[string]bool),
		attempts: make(map[string]int),
		retry:    func(delay time.Duration, run func()) { time.AfterFunc(delay, run) },
	}
	for range autoTitleWorkers {
		go t.work()
	}
	return t
}

// request never blocks the caller. A full queue drops the request; the next
// turn end asks again, and lists show the prompt meanwhile.
func (t *autoTitler) request(sessionID string) {
	if t == nil || sessionID == "" || t.ctx.Err() != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.owned[sessionID] {
		t.again[sessionID] = true
		return
	}
	select {
	case t.jobs <- sessionID:
		t.owned[sessionID] = true
	default:
	}
}

// finish ends a session's turn on a worker. It reports whether a request
// arrived while the job ran; the caller then runs it right away, holding on
// to ownership, so a full queue can never drop work already accepted (the
// final title after the first turn).
func (t *autoTitler) finish(sessionID string) (again bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.attempts, sessionID)
	if t.again[sessionID] && t.ctx.Err() == nil {
		delete(t.again, sessionID)
		return true
	}
	delete(t.again, sessionID)
	delete(t.owned, sessionID)
	return false
}

func (t *autoTitler) work() {
	for {
		select {
		case <-t.ctx.Done():
			return
		case sessionID := <-t.retries:
			t.run(sessionID)
		case sessionID := <-t.jobs:
			t.run(sessionID)
		}
	}
}

// run names one session, then any request that arrived meanwhile. A failed
// attempt frees the worker while it waits, then is handed back to a worker
// through retries, keeping the session's ownership throughout.
func (t *autoTitler) run(sessionID string) {
	for {
		err := t.h.autoTitle(t.ctx, sessionID)
		if err != nil && !errors.Is(err, errAutoTitleSkipped) && t.ctx.Err() == nil {
			t.mu.Lock()
			attempt := t.attempts[sessionID]
			t.attempts[sessionID] = attempt + 1
			t.mu.Unlock()
			if attempt < len(autoTitleRetryDelays) {
				debug.Logf("auto title session=%s attempt=%d: %v", sessionID, attempt+1, err)
				t.retry(autoTitleRetryDelays[attempt], func() {
					select {
					case t.retries <- sessionID:
					case <-t.ctx.Done():
						t.finish(sessionID)
					}
				})
				return
			}
			debug.Logf("auto title session=%s gave up: %v", sessionID, err)
		}
		if !t.finish(sessionID) {
			return
		}
	}
}

// errAutoTitleSkipped means there is nothing to do, not a failure to retry.
var errAutoTitleSkipped = errors.New("automatic title not needed")

// autoTitle runs whichever step the session is ready for: the final title
// once its first turn has completed successfully, otherwise a first title
// from its opening message. It then mirrors the stored title onto the Codex
// thread (best effort: a failed mirror is not retried).
func (h *handler) autoTitle(ctx context.Context, sessionID string) error {
	if h.catalog == nil {
		return errAutoTitleSkipped
	}
	state, err := h.catalog.SessionAutoTitleState(ctx, sessionID)
	if err != nil {
		return err
	}
	if !state.Replaceable || state.Stage >= autoTitleFromTurn {
		return errAutoTitleSkipped
	}
	items, exists, err := h.items.LoadItems(ctx, sessionID)
	if err != nil {
		return err
	}
	if !exists {
		return errAutoTitleSkipped
	}
	stage := autoTitleFromTurn
	userMessage, assistantMessage, err := firstCompletedTurnTitleSource(items)
	switch {
	case errors.Is(err, errTitleSourceNotReady):
		if state.Stage >= autoTitleFromMessage {
			return errAutoTitleSkipped
		}
		stage, userMessage, assistantMessage = autoTitleFromMessage, firstUserMessageText(items), ""
	case err != nil:
		// The first completed turn has no text to name it by; a later
		// turn would describe something else, so naming stops here.
		return errors.Join(errAutoTitleSkipped, h.catalog.FinishAutoSessionTitle(ctx, sessionID))
	}
	if userMessage == "" && assistantMessage == "" {
		return errAutoTitleSkipped
	}
	session, ok, err := h.sessionForTitleSuggestion(ctx, sessionID)
	if err != nil {
		return err
	}
	if !ok {
		return errAutoTitleSkipped
	}
	profile, err := h.titleProfile()
	if err != nil {
		// Nothing to name with (say, a Codex-only host); lists show the prompt.
		debug.Logf("auto title session=%s: %v", sessionID, err)
		return errAutoTitleSkipped
	}
	titleCtx, cancel := context.WithTimeout(ctx, h.titleTimeout)
	title, err := h.titleSuggestion(titleCtx, profile, userMessage, assistantMessage)
	cancel()
	if err != nil {
		return err
	}
	written, err := h.catalog.SetAutoSessionTitle(ctx, sessionID, title, stage)
	if err != nil {
		return err
	}
	if written {
		h.registry.NotifyCatalogChanged()
	}
	if session.Agent == "codex" {
		h.mirrorCodexThreadName(ctx, sessionID)
	}
	return nil
}

// firstUserMessageText is the session's opening prompt. Turn-tagged messages
// (imported Codex history) count as well as accepted ones.
func firstUserMessageText(items []zotigosession.DisplayItem) string {
	for _, item := range items {
		if item.Type == zotigosession.DisplayItemUserMessage {
			if text := displayText(item.Content); text != "" {
				return text
			}
		}
	}
	return ""
}

// titleProfile resolves title_profile, falling back to the default profile,
// from the host's global configuration only. Naming runs in the background
// for every session, including history synchronized from Codex, so a
// repository's project configuration must not choose where its prompts and
// answers are sent, nor pair the user's API keys with its own base_url.
func (h *handler) titleProfile() (config.ProfileConfig, error) {
	appConfig, err := config.NewManager().LoadForDir("")
	if err != nil {
		return config.ProfileConfig{}, fmt.Errorf("load title profile configuration: %w", err)
	}
	_, profile, err := appConfig.ResolveTitleProfile()
	if err != nil {
		return config.ProfileConfig{}, fmt.Errorf("resolve title profile: %w", err)
	}
	return profile, nil
}

// mirrorCodexThreadName sets the session's current title on its Codex thread
// so Codex's own apps show the same name. It reads the title when it runs:
// jobs for one session never overlap, so the last write is the newest title.
// It is best effort: the title is already stored, and a failure is only
// logged, so the Codex thread can keep an older name.
func (h *handler) mirrorCodexThreadName(ctx context.Context, sessionID string) {
	if h.codexSync == nil || h.codexSync.host == nil || h.store == nil {
		return
	}
	stored, err := h.store.Get(ctx, sessionID)
	if err != nil || stored == nil || stored.ConversationID == "" {
		return
	}
	organization, err := h.catalog.GetSessionOrganization(ctx, sessionID)
	if err != nil || organization.Title == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lease, err := h.codexSync.host.Acquire(callCtx)
	if err != nil {
		debug.Logf("auto title codex thread=%s: %v", stored.ConversationID, err)
		return
	}
	defer func() { _ = lease.Release() }()
	params := map[string]any{"threadId": stored.ConversationID, "name": *organization.Title}
	if err := lease.RPC.Call(callCtx, "thread/name/set", params, nil); err != nil {
		debug.Logf("auto title codex thread=%s: %v", stored.ConversationID, err)
	}
}

// requestAutoTitle asks for a session to be named. It is cheap and never
// reads the session, so every way of adding input can call it.
func (h *handler) requestAutoTitle(sessionID string) {
	if h.titleRequests != nil {
		select {
		case h.titleRequests <- sessionID:
		default:
		}
	}
	if h.titles == nil {
		return
	}
	h.titles.request(sessionID)
}

// requestAutoTitleForCommand is called once input is durably accepted, for
// direct sends and queued batches alike. Steering joins a running turn and
// never starts a session, so it is not a reason to name one.
func (h *handler) requestAutoTitleForCommand(sessionID string, command wire.Command) {
	if command.Type == wire.CommandMessage {
		h.requestAutoTitle(sessionID)
	}
}
