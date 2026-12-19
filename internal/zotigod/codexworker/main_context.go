package codexworker

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// Codex workers are reclaimed between turns. Cache only digests, bound to the
// exact completed turn and provider thread. On any gap, resend full context.
type mainContextCache struct {
	Thread string                   `json:"thread"`
	Turn   string                   `json:"turn"`
	State  *prompt.UserContextState `json:"state"`
}

func (r *Runtime) contextCachePath() string {
	if r.cfg.SessionID == workerbase.MainSessionID {
		return filepath.Join(r.cfg.SessionStoreRoot, "main-agent-codex-context.json")
	}
	return filepath.Join(r.cfg.SessionStoreRoot, "sessions", filepath.Base(r.cfg.SessionID)+".codex-context")
}

func (r *Runtime) restoreMainContext(items []session.DisplayItem) {
	if r.cfg.SessionStoreRoot == "" || r.threadID == "" {
		return
	}
	data, err := os.ReadFile(r.contextCachePath())
	var cache mainContextCache
	if err != nil || json.Unmarshal(data, &cache) != nil || cache.Thread != r.threadID || cache.Turn == "" {
		return
	}
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Subagent != nil || item.Turn == nil {
			continue
		}
		if item.Type == session.DisplayItemTurnCompleted && item.Turn.ID == cache.Turn {
			r.mainState = cache.State
		}
		return
	}
}

func (r *Runtime) saveMainContext() {
	if r.cfg.SessionStoreRoot == "" || r.mainState == nil {
		return
	}
	data, err := json.Marshal(mainContextCache{r.threadID, r.activeTurnID, r.mainState})
	if err != nil {
		return
	}
	file, err := os.CreateTemp(r.cfg.SessionStoreRoot, ".codex-context-*")
	if err != nil {
		return
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil && closeErr == nil {
		_ = os.Rename(file.Name(), r.contextCachePath())
	}
}
