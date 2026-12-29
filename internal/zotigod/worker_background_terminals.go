package zotigod

import (
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

type sessionBackgroundTerminal struct {
	SessionID string
	Terminal  wire.BackgroundTerminal
}

// hasBackgroundTerminals reports whether the worker reported commands that
// must keep it alive. The worker owns liveness and bounds unverified entries,
// so the daemon mirrors its latest set. Caller must hold r.mu.
func (c *workerConnection) hasBackgroundTerminals() bool {
	return c != nil && len(c.backgroundTerminals) > 0
}

// HasBackgroundTerminals checks whether restarting the worker would
// interrupt commands that outlived their parent turn.
func (r *workerRegistry) HasBackgroundTerminals(id string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workers[id].hasBackgroundTerminals()
}

// UpdateBackgroundTerminals replaces a worker's background set. A non-empty
// set pauses idle reclaim; an empty set resumes a deferred idle transition.
func (r *workerRegistry) UpdateBackgroundTerminals(sessionID, generation string, state wire.BackgroundTerminals) {
	r.mu.Lock()
	worker := r.workers[sessionID]
	if worker == nil || worker.closing || worker.generation != generation {
		r.mu.Unlock()
		return
	}
	worker.backgroundTerminals = append([]wire.BackgroundTerminal(nil), state.Terminals...)

	if worker.hasBackgroundTerminals() {
		if worker.idleTimer != nil {
			worker.idleTimer.Stop()
			worker.idleTimer = nil
		}
	} else {
		r.resumeIdleLocked(worker)
	}
	r.mu.Unlock()
}

// AllBackgroundTerminals lists every connected worker's background commands.
// A daemon restart or upgrade ends them, so updates warn about this list.
func (r *workerRegistry) AllBackgroundTerminals() []sessionBackgroundTerminal {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []sessionBackgroundTerminal
	for sessionID, worker := range r.workers {
		if worker == nil || worker.closing {
			continue
		}
		for _, terminal := range worker.backgroundTerminals {
			out = append(out, sessionBackgroundTerminal{SessionID: sessionID, Terminal: terminal})
		}
	}
	return out
}
