package zotigod

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/update"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func dialTestWorkerWS(t *testing.T, workers *workerRegistry, sessionID, generation string) *websocket.Conn {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		workers.Register(sessionID, generation, conn)
	}))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if workers.Matches(sessionID, generation) {
			return conn
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not register in time")
	return nil
}

func TestWorkerIdleReclaimWaitsForReportedBackgroundTerminals(t *testing.T) {
	workers := newWorkerRegistry()
	_ = dialTestWorkerWS(t, workers, "sess_bg", "gen_1")

	// Unverified entries protect the worker exactly like verified ones; the
	// worker bounds how long they stay in the set.
	workers.UpdateBackgroundTerminals("sess_bg", "gen_1", wire.BackgroundTerminals{
		Terminals: []wire.BackgroundTerminal{{ItemID: "exec-1", Verified: false}},
	})
	if !workers.CloseWhenIdle("sess_bg", "gen_1", wire.Idle{CommandSequence: 1}, 20*time.Millisecond) {
		t.Fatal("CloseWhenIdle returned false")
	}
	time.Sleep(80 * time.Millisecond)
	if !workers.Has("sess_bg") {
		t.Fatal("worker reclaimed while an unverified background command was reported")
	}

	workers.UpdateBackgroundTerminals("sess_bg", "gen_1", wire.BackgroundTerminals{
		Terminals: []wire.BackgroundTerminal{{ItemID: "exec-1", ProcessID: "9001", Verified: true}},
	})
	time.Sleep(80 * time.Millisecond)
	if !workers.Has("sess_bg") {
		t.Fatal("worker reclaimed while a background command was running")
	}

	// An empty set resumes the deferred idle transition.
	workers.UpdateBackgroundTerminals("sess_bg", "gen_1", wire.BackgroundTerminals{})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && workers.Has("sess_bg") {
		time.Sleep(10 * time.Millisecond)
	}
	if workers.Has("sess_bg") {
		t.Fatal("worker was not reclaimed after its background commands ended")
	}
}

func TestDaemonApplyRequiresAcknowledgingBackgroundCommands(t *testing.T) {
	prefix := t.TempDir()
	if err := os.MkdirAll(prefix+"/daemon/current", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefix+"/daemon/current/INSTALLATION", []byte("version=1.0.0\ncommit=abc123\ndirty=false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := update.New(prefix, "daemon")
	if err != nil {
		t.Fatal(err)
	}
	workers := newWorkerRegistry()
	_ = dialTestWorkerWS(t, workers, "sess_upd", "gen_upd")
	h := &handler{registry: newSessionRegistry(), workers: workers, updater: mgr}

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.handleUpdates(rec, httptest.NewRequest("POST", "/updates", strings.NewReader(body)))
		return rec
	}

	// Without background commands apply is not gated (it fails later only
	// because no update is prepared in this fixture).
	if rec := post(`{"action":"apply"}`); strings.Contains(rec.Body.String(), "background_tasks_active") {
		t.Fatalf("apply gated without background commands: %s", rec.Body.String())
	}

	workers.UpdateBackgroundTerminals("sess_upd", "gen_upd", wire.BackgroundTerminals{
		Terminals: []wire.BackgroundTerminal{{ItemID: "exec-9", ProcessID: "5555", Verified: true}},
	})

	rec := httptest.NewRecorder()
	h.handleUpdates(rec, httptest.NewRequest("GET", "/updates", nil))
	var status struct {
		Data struct {
			Phase string `json:"phase"`
			Tasks []struct {
				SessionID string `json:"session_id"`
				ItemID    string `json:"item_id"`
			} `json:"affected_background_tasks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Data.Phase == "" || len(status.Data.Tasks) != 1 || status.Data.Tasks[0].SessionID != "sess_upd" || status.Data.Tasks[0].ItemID != "exec-9" {
		t.Fatalf("GET /updates = %s, want status plus exec-9", rec.Body.String())
	}

	rec = post(`{"action":"apply"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"background_tasks_active"`) {
		t.Fatalf("unacknowledged apply = %d %s, want 409 background_tasks_active", rec.Code, rec.Body.String())
	}
	rec = post(`{"action":"apply","interrupt_background_tasks":true}`)
	if strings.Contains(rec.Body.String(), "background_tasks_active") {
		t.Fatalf("acknowledged apply still gated: %s", rec.Body.String())
	}
	// Prepare is never gated: it does not restart the daemon.
	if rec := post(`{"action":"prepare"}`); strings.Contains(rec.Body.String(), "background_tasks_active") {
		t.Fatalf("prepare gated by background commands: %s", rec.Body.String())
	}
	if !workers.Has("sess_upd") {
		t.Fatal("update request must not close workers")
	}
}

func TestCompletionTriggerCallbackState(t *testing.T) {
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	catalog, err := workspace.Open(store.RootDir())
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	ctx := context.Background()
	create := func(id string) {
		t.Helper()
		if _, _, err := catalog.CreateCompletionTrigger(ctx, workspace.CompletionTrigger{
			ID: id, SessionID: "sess_cb", WorkspaceID: "ws_1", Title: id, OnFire: "go", TTL: 3600,
			ExpiresAt: time.Now().UTC().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	fire := func(id string) *workspace.QueuedInput {
		t.Helper()
		if _, err := catalog.FireCompletionTrigger(ctx, id, "ok", []byte(`{"id":"completion:`+id+`"}`)); err != nil {
			t.Fatal(err)
		}
		row, err := catalog.QueuedInputByID(ctx, "sess_cb", "completion:"+id)
		if err != nil || row == nil {
			t.Fatalf("queued callback for %s: %v %v", id, row, err)
		}
		return row
	}

	create("cb_waiting")
	create("cb_queued")
	fire("cb_queued")
	create("cb_queue_removed")
	row := fire("cb_queue_removed")
	if err := catalog.UpdateQueuedInput(ctx, "sess_cb", "completion:cb_queue_removed", row.Revision, nil, true); err != nil {
		t.Fatal(err)
	}
	create("cb_cancelled")
	if err := catalog.CancelCompletionTrigger(ctx, "sess_cb", "cb_cancelled"); err != nil {
		t.Fatal(err)
	}

	h := &handler{registry: newSessionRegistry(), items: sessionlog.StoredItemSource{Store: store}, store: store, catalog: catalog}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sessions/{id}/completion-triggers", h.handleCompletionTriggers)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/sessions/sess_cb/completion-triggers?include_history=true", nil))
	if rec.Code != 200 {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, item := range body.Data.Items {
		got[item["id"].(string)] = item["callback_state"]
		for _, removed := range []string{"listener_state", "can_stop_listener", "listener_item_id", "listener_process_id"} {
			if _, ok := item[removed]; ok {
				t.Fatalf("trigger item still exposes %s: %v", removed, item)
			}
		}
	}
	want := map[string]string{
		"cb_waiting":       "waiting",
		"cb_queued":        "queued",
		"cb_queue_removed": "cancelled",
		"cb_cancelled":     "cancelled",
	}
	for id, state := range want {
		if got[id] != state {
			t.Fatalf("%s callback_state = %v, want %s (all: %v)", id, got[id], state, got)
		}
	}
}
