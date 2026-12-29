package zotigod

import (
	"encoding/json"
	"errors"
	"io"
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
	for _, name := range []string{"create_workspace", "manage_repository", "create_session", "send_session_message", "create_schedule"} {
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
				"manage_repository":    map[string]string{"action": "link", "project_id": "test", "repository_id": "repo"},
				"create_schedule":      map[string]string{"title": "test", "prompt": "check", "at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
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

func TestMainDisableWhileReadingQueueBody(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	r, w := io.Pipe()
	t.Cleanup(func() { _ = r.Close() })
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = r.Close() }()
		h.handleInputQueue(rec, httptest.NewRequest("POST", "/", r), main.SessionID)
	}()
	if _, err := io.WriteString(w, `{"text":`); err != nil {
		t.Fatal(err)
	}
	settings := httptest.NewRecorder()
	h.handleMainSettings(settings, httptest.NewRequest("PATCH", "/", strings.NewReader(`{"enabled":false}`)))
	_, _ = io.WriteString(w, `"late"}`)
	_ = w.Close()
	<-done
	rows, err := h.catalog.QueuedInputs(t.Context(), main.SessionID)
	if settings.Code != 200 || rec.Code != 409 || err != nil || len(rows) > 0 {
		t.Fatalf("settings=%d queue=%d rows=%d err=%v", settings.Code, rec.Code, len(rows), err)
	}
}

func TestMainDisableWhileInputWaitsForSession(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	id := main.SessionID
	// PATCH holds sessionOps until the new settings are visible.
	unlock := h.sessionOps.lock(id)
	done := make(chan error, 1)
	go func() {
		_, err := h.acceptSessionInputCommand(t.Context(), id, "direct", "late", nil, nil, "", false, false, nil)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.sessionOps.mu.Lock()
		waiting := h.sessionOps.entries[id].refs > 1
		h.sessionOps.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("input did not reach session lock")
		}
		time.Sleep(time.Millisecond)
	}
	h.main.mu.Lock()
	h.main.settings.Enabled = false
	h.main.mu.Unlock()
	unlock()
	if err := <-done; !errors.Is(err, errSessionUnavailable) {
		t.Fatalf("input escaped disable: %v", err)
	}
}
