package zotigod

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestMainWorkspaceCheckpointFailure(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	org, err := h.catalog.GetSessionOrganization(ctx, main.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, existing := range []string{"", *org.ProjectID} {
		// An unavailable checkpoint directory must fail before any catalog writes.
		dir := filepath.Join(t.TempDir(), "operations")
		if err := os.WriteFile(dir, nil, 0600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "home.json")
		home := mainHome{ProjectID: existing}
		if _, err := h.provisionMainWorkspace(ctx, path, home, "New", "Task"); err == nil {
			t.Fatal("missing checkpoint failure")
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		ws, err := h.provisionMainWorkspace(ctx, path, home, "New", "Task")
		if err != nil {
			t.Fatal(err)
		}
		projects, err := h.catalog.ListProjects(ctx)
		if err != nil || len(projects) != 3 {
			t.Fatalf("expected only one new project, got %d, err=%v", len(projects), err)
		}
		spaces, err := h.catalog.ListWorkspaces(ctx, ws.ProjectID, true)
		want := 1
		if existing != "" {
			want++
		}
		if err != nil || len(spaces) != want {
			t.Fatalf("expected %d workspaces, got %d, err=%v", want, len(spaces), err)
		}
	}
}

func TestMainWorkspaceInterruptedAfterCatalogWrite(t *testing.T) {
	h, _ := newSessionToolFixture(t)
	ctx := t.Context()
	dir := h.sessionStoreRoot()
	path := filepath.Join(dir, "main-agent.json")
	pending := mainHome{Reservation: uuid.New()}
	if err := saveSessionToolOperation(dir, path, pending); err != nil {
		t.Fatal(err)
	}
	ws, err := h.catalog.CreateReservedWorkspace(ctx, pending.Reservation, "", "Main Agent", "Main Agent")
	if err != nil {
		t.Fatal(err)
	}
	// The daemon stopped before saving the final IDs. Both resources are
	// already reserved and must survive deletion attempts before reopening.
	if !h.protectMainHome(httptest.NewRecorder(), ws.ProjectID, "") || !h.protectMainHome(httptest.NewRecorder(), "", ws.ID) {
		t.Fatal("reserved resources lost deletion protection")
	}
	recovered, err := h.provisionMainWorkspace(ctx, path, pending, "Main Agent", "Main Agent")
	if err != nil || recovered.ID != ws.ID || recovered.ProjectID != ws.ProjectID {
		t.Fatalf("recovered workspace %+v, err=%v", recovered, err)
	}
	data, err := os.ReadFile(path)
	var home mainHome
	if err != nil || json.Unmarshal(data, &home) != nil || home != (mainHome{ProjectID: ws.ProjectID, WorkspaceID: ws.ID}) {
		t.Fatalf("unexpected final checkpoint %s, err=%v", data, err)
	}
}
