package zotigod

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestMainRepositoryTools(t *testing.T) {
	ctx := t.Context()
	h, main, ordinary := mainFixture(t, "http://127.0.0.1:1")
	h.workers.workers[main.SessionID] = newWorkerConnection(main.SessionID, main.Generation, nil, h.workers)
	for _, item := range []session.DisplayItem{
		{ID: "local", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "Set up both repositories"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: main.TurnID}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, main.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	type args = map[string]any
	call := func(c sessionToolCaller, id, name string, input args) (string, error) {
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return h.executeRuntimeTool(ctx, c.SessionID, c.Generation, wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, TurnID: c.TurnID, CallID: id, Arguments: raw})
	}
	must := func(id, name string, input args) string {
		t.Helper()
		out, err := call(main, id, name, input)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return out
	}
	for _, name := range []string{"list_repositories", "manage_repository"} {
		if _, err := call(ordinary, "denied", name, args{}); err == nil || !strings.Contains(err.Error(), "unknown session tool") {
			t.Fatalf("ordinary %s %v", name, err)
		}
	}
	pending, err := h.catalog.CreateRepository(ctx, filepath.Join(t.TempDir(), "not-yet-available"), "offline")
	if err != nil {
		t.Fatal(err)
	}
	if out := must("preparing", "list_repositories", args{}); !strings.Contains(out, "preparing") || !strings.Contains(out, pending.ID) {
		t.Fatal(out)
	}
	h.catalog.StartRepositoryMaintenance(ctx, func(error) {})
	repo := func() string {
		dir := t.TempDir()
		runCatalogGit(t, dir, "init", "-b", "main")
		runCatalogGit(t, dir, "-c", "user.name=Test", "-c", "user.email=local@example.com", "commit", "--allow-empty", "-m", "base")
		r, err := h.catalog.CreateRepository(ctx, dir, "same-name")
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			r, err = h.catalog.GetRepository(ctx, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if r.LastSyncedAt != nil {
				return r.ID
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("repo not ready: %s", r.LastSyncError)
		return ""
	}
	a, b := repo(), repo()
	listing := must("repos", "list_repositories", args{})
	if !strings.Contains(listing, a) || !strings.Contains(listing, b) || strings.Count(listing, "same-name") != 2 {
		t.Fatal(listing)
	}
	for _, invalid := range []any{[]args{{"name": "same-name"}}, []args{{"repository_id": a}, {"repository_id": a}}, []args{{"source_id": "other"}}, []args{{"repository_id": a, "worktree_path": "/tmp"}}} {
		if _, err := call(main, "bad", "create_workspace", args{"new_project_name": "No", "title": "No", "repositories": invalid}); err == nil {
			t.Fatal(invalid)
		}
	}
	type created struct {
		Project   string            `json:"project_id"`
		Workspace string            `json:"workspace_id"`
		Checkouts []repositoryState `json:"checkouts"`
	}
	create := func(id string, input args) created {
		t.Helper()
		out := must(id, "create_workspace", input)
		if replay := must(id, "create_workspace", input); out != replay {
			t.Fatal(replay)
		}
		var result created
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.Workspace == "" || len(result.Checkouts) != 2 {
			t.Fatal(out)
		}
		return result
	}
	first := create("new", args{"new_project_name": "Example", "title": "Review", "repositories": []args{{"repository_id": a, "base_ref": "main", "branch_name": "feature/first"}, {"repository_id": b, "branch_name": "feature/second"}}})
	for _, c := range first.Checkouts {
		if c.Status != "ready" || c.BaseCommit == "" || c.Worktree == "" {
			t.Fatalf("%+v", c)
		}
		runCatalogGit(t, c.Worktree, "status", "--short")
	}
	c := first.Checkouts[0]
	if c.Branch != "feature/first" || c.Worktree == first.Checkouts[1].Worktree {
		t.Fatal(first)
	}
	scope := args{"project_id": first.Project, "workspace_id": first.Workspace, "source_id": c.SourceID}
	inventory := must("inventory", "list_repositories", scope)
	if !strings.Contains(inventory, c.Worktree) || !strings.Contains(inventory, "branches") || !strings.Contains(inventory, "head_commit") {
		t.Error(inventory)
	}
	runCatalogGit(t, c.Worktree, "switch", "-c", "user-branch")
	if out := must("switched", "list_repositories", scope); !strings.Contains(out, "unavailable") {
		t.Error("branch switch still ready")
	}
	runCatalogGit(t, c.Worktree, "switch", c.Branch)
	if err := os.Rename(c.Worktree, c.Worktree+"-moved"); err != nil {
		t.Fatal(err)
	}
	if out := must("missing", "list_repositories", scope); !strings.Contains(out, "unavailable") {
		t.Error("missing still ready")
	}
	if _, err := call(main, "missing-retry", "manage_repository", args{"project_id": first.Project, "workspace_id": first.Workspace, "action": "retry", "source_id": c.SourceID}); err == nil {
		t.Error("retry accepted missing worktree")
	}
	if err := os.Rename(c.Worktree+"-moved", c.Worktree); err != nil {
		t.Fatal(err)
	}
	if _, err := call(main, "duplicate", "create_workspace", args{"project_id": first.Project, "title": "duplicate", "repositories": []args{{"repository_id": a}, {"source_id": c.SourceID}}}); err == nil {
		t.Fatal("duplicate across source and repository IDs")
	}
	second := create("existing", args{"project_id": first.Project, "title": "Retry", "repositories": []args{{"source_id": c.SourceID, "branch_name": "test/retry"}, {"repository_id": b, "base_ref": "missing"}}})
	if second.Checkouts[0].Status != "ready" || second.Checkouts[1].Status != "error" || second.Checkouts[1].Error == "" {
		t.Fatal(second)
	}
	add := args{"action": "checkout", "project_id": first.Project, "workspace_id": second.Workspace, "repository_id": b, "base_ref": "main", "branch_name": "feature/recovered"}
	add["expected_commit"] = strings.Repeat("0", 40)
	if _, err := call(main, "stale", "manage_repository", add); err == nil || !strings.Contains(err.Error(), "expected base commit changed") || !strings.Contains(err.Error(), second.Checkouts[1].SourceID) {
		t.Errorf("missing checkout recovery: %v", err)
	}
	add["expected_commit"] = first.Checkouts[1].BaseCommit
	if out := must("retry", "manage_repository", add); !strings.Contains(out, "feature/recovered") || out != must("retry", "manage_repository", add) {
		t.Fatal(out)
	}
	if rows, err := h.catalog.ListWorkspaceSources(ctx, second.Workspace); err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if _, err := call(main, "wrong", "list_repositories", args{"workspace_id": second.Workspace, "project_id": ordinary.Stored.ID}); err == nil {
		t.Fatal("mismatched project")
	}
	remove := args{"action": "remove_worktree", "project_id": first.Project, "workspace_id": first.Workspace, "source_id": c.SourceID, "branch_name": c.Branch}
	// A single checkout removal must not detach a session to make it idle.
	ws, err := h.catalog.GetWorkspace(ctx, first.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	target := newSession(ws.RootPath, main.Stored.ProfileName)
	target.State = SessionStateRunning
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, first.Workspace); err != nil {
		t.Fatal(err)
	}
	h.registry.Add(target)
	if _, err := call(main, "live", "manage_repository", remove); err == nil || !strings.Contains(err.Error(), "active sessions") {
		t.Fatal(err)
	}
	if _, err := h.registry.ReleaseIdleWorker(target.ID); err != nil {
		t.Fatal(err)
	}
	dirty := filepath.Join(c.Worktree, "local.txt")
	if err := os.WriteFile(dirty, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := call(main, "dirty", "manage_repository", remove); err == nil || !strings.Contains(err.Error(), "changes") {
		t.Fatal(err)
	}
	unlink := args{"action": "unlink", "project_id": first.Project, "source_id": c.SourceID}
	must("unlink", "manage_repository", unlink)
	if data, err := os.ReadFile(dirty); err != nil || string(data) != "keep" {
		t.Fatal("lost edits", err)
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	must("remove", "manage_repository", remove)
	if _, err := os.Stat(c.Worktree); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	r, err := h.catalog.GetRepository(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	runCatalogGit(t, r.CanonicalPath, "show-ref", "--verify", "refs/heads/"+c.Branch)
	must("link", "manage_repository", args{"action": "link", "project_id": first.Project, "repository_id": a})
	must("unlink", "manage_repository", unlink)
	sources, err := h.catalog.ListSources(ctx, first.Project)
	if err != nil || len(sources) != 2 {
		t.Fatal("stale replay unlinked source", err)
	}
	if _, err := call(main, "unlink", "manage_repository", remove); err == nil {
		t.Fatal("call ID reuse")
	}
}

func TestInterruptedRepositoryWriteIsNotReplayed(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	req := wire.RuntimeToolRequest{Name: "manage_repository", TurnID: main.TurnID, CallID: "removal"}
	count := 0
	run := func(begin func() error) (any, error) {
		if err := begin(); err != nil {
			return nil, err
		}
		count++
		// Force receipt encoding to fail after the side effect.
		return make(chan int), nil
	}
	for range 2 {
		if _, err := h.repositoryReceipt(req, map[string]string{"action": "remove_worktree"}, run); err == nil {
			t.Fatal("expected uncertain receipt")
		}
	}
	if count != 1 {
		t.Fatalf("repeated removal %d times", count)
	}
}
