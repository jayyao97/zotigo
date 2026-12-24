package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func managedCheckoutFixture(t *testing.T) (*Store, string, Workspace, Source, WorkspaceSource) {
	t.Helper()
	ctx := t.Context()
	s, remote := repositoryFixture(t)
	repo, err := createReadyRepository(s, ctx, remote, "app")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject(ctx, "Project")
	if err != nil {
		t.Fatal(err)
	}
	source, err := s.AddRepositorySource(ctx, project.ID, repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := s.CreateWorkspace(ctx, project.ID, "Workspace")
	if err != nil {
		t.Fatal(err)
	}
	ws, err = s.ProvisionWorkspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.AddWorkspaceSource(ctx, ws.ID, WorkspaceSourceInput{SourceID: source.ID})
	if err != nil {
		t.Fatal(err)
	}
	return s, remote, ws, source, c
}

func TestRemovalRejectsHiddenChangesAndIndirectOwner(t *testing.T) {
	for _, mode := range []string{"assume-unchanged", "skip-worktree", "symbolic"} {
		t.Run(mode, func(t *testing.T) {
			s, _, ws, source, c := managedCheckoutFixture(t)
			tracked := filepath.Join(c.WorktreePath, "file")
			if mode == "symbolic" {
				runGitProvisionCommand(t, c.WorktreePath, "symbolic-ref", checkoutOwnershipRef(ws.ID, source.SourceKey), "refs/heads/"+c.BranchName)
			} else {
				if err := os.WriteFile(tracked, []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
				runGitProvisionCommand(t, c.WorktreePath, "add", "file")
				runGitProvisionCommand(t, c.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "tracked")
				runGitProvisionCommand(t, c.WorktreePath, "update-index", "--"+mode, "file")
				if err := os.WriteFile(tracked, []byte("hidden change"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.RemoveWorkspaceCheckout(t.Context(), ws.ID, source.ID, c.BranchName); !errors.Is(err, ErrConflict) {
				t.Fatalf("unsafe removal: %v", err)
			}
			runGitProvisionCommand(t, c.WorktreePath, "show-ref", "--verify", "refs/heads/"+c.BranchName)
			if mode != "symbolic" {
				if data, err := os.ReadFile(tracked); err != nil || string(data) != "hidden change" {
					t.Fatalf("lost change: %v", err)
				}
			}
		})
	}
}

func TestRetryAndRemoveSingleCheckout(t *testing.T) {
	ctx := t.Context()
	s, remote, ws, source, c := managedCheckoutFixture(t)
	// Simulate a failure after worktree creation, before status persistence.
	if err := s.setCheckoutStatus(ctx, ws.ID, source.ID, "error", "interrupted"); err != nil {
		t.Fatal(err)
	}
	runGitProvisionCommand(t, remote, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "new base")
	retried, err := s.RetryWorkspaceCheckout(ctx, ws.ID, source.ID)
	if err != nil || retried.Status != "ready" || retried.BaseCommit != c.BaseCommit || retried.WorktreePath != c.WorktreePath || retried.Error != "" {
		t.Fatal(retried, err)
	}
	if err := s.RemoveWorkspaceCheckout(ctx, ws.ID, source.ID, "other"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	remove := func() error { return s.RemoveWorkspaceCheckout(ctx, ws.ID, source.ID, c.BranchName) }
	runGitProvisionCommand(t, c.WorktreePath, "config", "core.excludesFile", filepath.Join(remote, "ignore"))
	if err := os.WriteFile(filepath.Join(remote, "ignore"), []byte("ignored.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ignored := filepath.Join(c.WorktreePath, "ignored.txt")
	if err := os.WriteFile(ignored, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := remove(); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := os.Remove(ignored); err != nil {
		t.Fatal(err)
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption immediately before deleting the checkout row.
	if _, err := s.db.ExecContext(ctx, "INSERT INTO workspace_checkouts(workspace_id,source_id,worktree_path,base_ref,base_commit,branch_name,owned_head,status) VALUES(?,?,?,?,?,?,?,'ready')", ws.ID, source.ID, c.WorktreePath, c.BaseRef, c.BaseCommit, c.BranchName, c.BaseCommit); err != nil {
		t.Fatal(err)
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
}

func TestCheckoutIdentityDrift(t *testing.T) {
	for _, mode := range []string{"backup", "swapped"} {
		t.Run(mode, func(t *testing.T) {
			s, _, ws, source, c := managedCheckoutFixture(t)
			if mode == "backup" {
				ref := checkoutOwnershipRef(ws.ID, source.SourceKey)
				runGitProvisionCommand(t, c.WorktreePath, "update-ref", "-d", ref)
				runGitProvisionCommand(t, c.WorktreePath, "update-ref", ref+"/backup", c.BaseCommit)
			} else {
				other := filepath.Join(ws.RootPath, "code", "other")
				runGitProvisionCommand(t, c.WorktreePath, "worktree", "add", "-b", "other", other)
				for _, step := range [][2]string{{other, other + ".tmp"}, {c.WorktreePath, other}, {other + ".tmp", c.WorktreePath}} {
					if err := os.Rename(step[0], step[1]); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := s.WorkspaceCheckoutHead(t.Context(), ws.ID, source.ID); err == nil {
				t.Error("incorrectly reported ready")
			}
			if err := s.RemoveWorkspaceCheckout(t.Context(), ws.ID, source.ID, c.BranchName); !errors.Is(err, ErrConflict) {
				t.Errorf("unsafe removal: %v", err)
			}
			if _, err := os.Stat(c.WorktreePath); err != nil {
				t.Fatal(err)
			}
		})
	}
}
