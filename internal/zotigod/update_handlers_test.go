package zotigod

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"

	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/update"
)

func testUpdater(t *testing.T) *update.Manager {
	t.Helper()
	prefix := t.TempDir()
	current := filepath.Join(prefix, "daemon", "current")
	if err := os.MkdirAll(current, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, "INSTALLATION"), []byte("version=1.0.0\ncommit=test\ndirty=false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := update.New(prefix, "daemon")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(prefix, "updates", "daemon")
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"channel":"stable","phase":"waiting"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Simulate the handoff window; recovery must not treat this fixture as dead.
	if err := os.WriteFile(filepath.Join(dir, "starting"), []byte("starting"), 0600); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestUpdateDrainClosesAdmissionAndWaitsForTurns(t *testing.T) {
	for _, busy := range []bool{true, false} {
		t.Run(map[bool]string{true: "busy", false: "idle"}[busy], func(t *testing.T) {
			m := testUpdater(t)
			registry := newSessionRegistry()
			registry.Add(Session{ID: "session", State: SessionStateRunning, Working: busy})
			h := &handler{updater: m, registry: registry, items: &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}}
			rec := httptest.NewRecorder()
			h.handleUpdateDrain(rec, httptest.NewRequest("POST", "/updates/drain", nil))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), map[bool]string{true: `"data":false`, false: `"data":true`}[busy]) {
				t.Fatal(rec.Body.String())
			}
			if !m.Draining() {
				t.Fatal("admission still open")
			}
			if _, err := h.acceptSessionInputCommand(context.Background(), "session", "", "new task", nil, nil, "", false, false, nil); !errors.Is(err, errSessionUnavailable) {
				t.Fatalf("new task admitted: %v", err)
			}
			if _, err := h.ensureSessionRunningInWorkspace(context.Background(), "new-session"); !errors.Is(err, errSessionUnavailable) {
				t.Fatalf("new worker admitted: %v", err)
			}
		})
	}
}

func TestUpdateDrainWaitsForDurableHumanRequest(t *testing.T) {
	m := testUpdater(t)
	registry := newSessionRegistry()
	registry.Add(Session{ID: "session", State: SessionStateRunning})
	h := &handler{updater: m, registry: registry, items: &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{"session": {{ID: "turn", Type: zotigosession.DisplayItemTurnStarted, Turn: &zotigosession.DisplayTurn{ID: "turn"}}}}}}
	rec := httptest.NewRecorder()
	h.handleUpdateDrain(rec, httptest.NewRequest("POST", "/updates/drain", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"data":false`) {
		t.Fatal(rec.Body.String())
	}
}

func TestUpdateAPIRejectsWorkerTokenAndUnmanagedInstall(t *testing.T) {
	h := newHandler(newSessionRegistry(), &sessionlogtest.ItemSource{}, handlerOptions{publicAuthToken: "owner", workerAuthToken: "worker"})
	for token, want := range map[string]int{"worker": 401, "owner": 501} {
		req := httptest.NewRequest("GET", "/updates", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", token, rec.Code, rec.Body.String())
		}
	}
}

func TestUpdateDrainWaitsForDetachedChildAndUnreadReport(t *testing.T) {
	h := &handler{updater: testUpdater(t), registry: newSessionRegistry()}
	// The parent worker may already have been evicted.
	g := h.subagents.group("parent", true)
	defer h.subagents.stop("parent", "", "")
	check := func(want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.handleUpdateDrain(rec, httptest.NewRequest("POST", "/updates/drain", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"data":`+want) {
			t.Fatalf("expected %s: %s", want, rec.Body.String())
		}
	}
	child := &childAgent{delivery: &childDelivery{detached: true, notify: func(context.Context, childStatus) {}}}
	g.mu.Lock()
	g.active = map[*childAgent]bool{child: true}
	g.children["child"] = child
	g.mu.Unlock()
	check("false")
	g.mu.Lock()
	delete(g.active, child)
	child.delivery.result = &childStatus{Status: "completed"}
	g.mu.Unlock()
	check("false")
	g.mu.Lock()
	child.delivery.notify = nil
	g.mu.Unlock()
	check("true")
}

func TestUpdateBranchChannelAndStaleCandidate(t *testing.T) {
	manager := testUpdater(t)
	state := filepath.Join(manager.Prefix, "updates", "daemon", "status.json")
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	h := &handler{updater: manager}
	post := func(body string, code int, contains string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.handleUpdates(rec, httptest.NewRequest("POST", "/updates", strings.NewReader(body)))
		if rec.Code != code || !strings.Contains(rec.Body.String(), contains) {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	post(`{"action":"channel","channel":"branch:topic/setup"}`, 200, `"branch_updates":true`)
	post(`{"action":"channel","channel":"branch:../../other"}`, 409, "invalid update channel")
	current, err := manager.Status()
	if err != nil || current.Channel != "branch:topic/setup" || current.Target != nil {
		t.Fatalf("unexpected mutation %+v %v", current, err)
	}
	if err = os.WriteFile(state, []byte(`{"channel":"branch:topic/setup","phase":"idle","target":{"commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":"1.0.0"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	post(`{"action":"prepare"}`, 409, "target changed")
	post(`{"action":"prepare","expected_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`, 409, "target changed")
	post(`{"action":"channel","channel":"development"}`, 200, `"channel":"development"`)
}
