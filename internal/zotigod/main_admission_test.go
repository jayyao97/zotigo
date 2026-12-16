package zotigod

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestMainDisableWhileWaitingForWorkspace(t *testing.T) {
	for _, name := range []string{"create_workspace", "create_session", "send_session_message"} {
		t.Run(name, func(t *testing.T) {
			h, main, ordinary := mainFixture(t, "http://127.0.0.1:1")
			ctx := t.Context()
			h.workers.workers[main.SessionID] = newWorkerConnection(main.SessionID, main.Generation, nil, h.workers)
			for _, item := range []session.DisplayItem{
				{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "help"}},
				{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: main.TurnID}},
			} {
				if _, err := h.store.AppendDisplayItem(ctx, main.SessionID, item); err != nil {
					t.Fatal(err)
				}
			}
			inputs := map[string]any{
				"create_workspace":     map[string]string{"title": "Test", "new_project_name": "New"},
				"create_session":       map[string]string{"workspace_id": ordinary.WorkspaceID, "initial_message": "go"},
				"send_session_message": map[string]string{"session_id": ordinary.SessionID, "text": "go"},
			}
			args, _ := json.Marshal(inputs[name])
			request := wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, CallID: "blocked", TurnID: main.TurnID, Arguments: args}
			unlock := h.workspaceOps.lock(main.WorkspaceID)
			done := make(chan error, 1)
			go func() {
				_, err := h.executeRuntimeTool(ctx, main.SessionID, main.Generation, request)
				done <- err
			}()
			deadline := time.Now().Add(5 * time.Second)
			for {
				h.workspaceOps.mu.Lock()
				waiting := h.workspaceOps.entries[main.WorkspaceID].refs > 1
				h.workspaceOps.mu.Unlock()
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					unlock()
					t.Fatal("tool did not reach the workspace lock")
				}
				time.Sleep(time.Millisecond)
			}
			rec := httptest.NewRecorder()
			h.handleMainSettings(rec, httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(`{"enabled":false}`)))
			unlock()
			err := <-done
			if rec.Code != 200 || err == nil || !strings.Contains(err.Error(), "main agent is disabled") {
				t.Fatalf("disable HTTP %d, tool error %v", rec.Code, err)
			}
			for _, dir := range []string{"main-workspaces", "runtime-tool-operations"} {
				if _, err := os.Stat(filepath.Join(h.sessionStoreRoot(), dir)); !os.IsNotExist(err) {
					t.Fatalf("%s mutated after disabling: %v", dir, err)
				}
			}
		})
	}
}
