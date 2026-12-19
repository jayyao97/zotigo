package codexworker

import (
	"testing"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestMainContextCacheOnlyResumesMatchingTurn(t *testing.T) {
	cfg := Config{Config: workerbase.Config{SessionID: workerbase.MainSessionID}, SessionStoreRoot: t.TempDir()}
	prev := Runtime{cfg: cfg, threadID: "thread", activeTurnID: "turn", mainState: &prompt.UserContextState{Version: 1}}
	prev.saveMainContext()
	for _, tc := range []struct {
		thread, turn string
		kind         session.DisplayItemType
		restored     bool
	}{
		{"thread", "turn", session.DisplayItemTurnCompleted, true},
		{"other", "turn", session.DisplayItemTurnCompleted, false},
		{"thread", "later", session.DisplayItemTurnCompleted, false},
		{"thread", "turn", session.DisplayItemContextCompacted, false},
	} {
		next := Runtime{cfg: cfg, threadID: tc.thread}
		next.restoreMainContext([]session.DisplayItem{{Type: tc.kind, Turn: &session.DisplayTurn{ID: tc.turn}}})
		if (next.mainState != nil) != tc.restored {
			t.Fatalf("bad cache hit: %+v", tc)
		}
	}
}
