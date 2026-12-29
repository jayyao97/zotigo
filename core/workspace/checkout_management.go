package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// RetryWorkspaceCheckout retries exactly one pinned plan. Never reprovision a
// different checkout (or a folder binding) as a side effect of a retry.
func (s *Store) RetryWorkspaceCheckout(ctx context.Context, workspaceID, sourceID string) (WorkspaceSource, error) {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	ws, checkout, err := s.managedCheckout(ctx, workspaceID, sourceID)
	if err != nil {
		return WorkspaceSource{}, err
	}
	if checkout.Status != "ready" {
		if err := s.provisionCheckout(ctx, ws, checkout); err != nil {
			_ = s.setCheckoutStatus(ctx, workspaceID, sourceID, "error", err.Error())
			return WorkspaceSource{}, err
		}
	}
	if _, err := s.liveCheckoutHead(ctx, ws, checkout); err != nil {
		return WorkspaceSource{}, err
	}
	if checkout.Status != "ready" {
		if err := s.setCheckoutStatus(ctx, workspaceID, sourceID, "ready", ""); err != nil {
			return WorkspaceSource{}, err
		}
	}
	return s.workspaceSource(ctx, ws, sourceID)
}

// WorkspaceCheckoutHead checks the current worktree independently of the saved
// provisioning status. An existing branch may have advanced past the base.
func (s *Store) WorkspaceCheckoutHead(ctx context.Context, workspaceID, sourceID string) (string, error) {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	ws, c, err := s.managedCheckout(ctx, workspaceID, sourceID)
	if err != nil {
		return "", err
	}
	return s.liveCheckoutHead(ctx, ws, c)
}

func (s *Store) liveCheckoutHead(ctx context.Context, ws Workspace, c Checkout) (string, error) {
	source, err := s.GetSource(ctx, ws.ProjectID, c.SourceID)
	if err != nil {
		return "", err
	}
	if err := verifySourceIdentity(ctx, source); err != nil {
		return "", err
	}
	// A registered path can be missing or replaced by a different repository.
	info, err := os.Lstat(c.WorktreePath)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: missing or invalid worktree directory", ErrConflict)
	}
	worktree := source
	worktree.CanonicalPath = c.WorktreePath
	if err := verifySourceIdentity(ctx, worktree); err != nil {
		return "", err
	}
	branch, err := currentCheckoutBranch(ctx, source, c)
	if err != nil {
		return "", err
	}
	if branch != c.BranchName {
		return "", fmt.Errorf("%w: worktree is on %q, expected %q", ErrConflict, branch, c.BranchName)
	}
	// A filesystem move may leave the directory pointing to another worktree
	// of the same repository, while the registration still lists this branch.
	actual, err := runGit(ctx, c.WorktreePath, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(actual) != "refs/heads/"+c.BranchName {
		return "", fmt.Errorf("%w: worktree HEAD does not match its registration", ErrConflict)
	}
	ref := checkoutOwnershipRef(ws.ID, source.SourceKey)
	owned, err := checkoutMarkerPresent(ctx, source, ref, c.BaseCommit)
	if err != nil {
		return "", err
	}
	if !owned {
		return "", fmt.Errorf("%w: workspace branch ownership is missing or changed", ErrConflict)
	}
	head, err := runGit(ctx, c.WorktreePath, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("read worktree HEAD: %w", err)
	}
	return strings.TrimSpace(head), nil
}

func checkoutMarkerPresent(ctx context.Context, source Source, ref, base string) (bool, error) {
	// for-each-ref also matches descendants. Only the exact direct ref is valid.
	row, err := runGit(ctx, source.CanonicalPath, "for-each-ref", "--format=%(refname) %(objectname) %(symref)", ref)
	if err != nil || row == "" {
		return false, err
	}
	if strings.TrimSpace(row) != ref+" "+base {
		return false, fmt.Errorf("%w: unexpected checkout ownership reference", ErrConflict)
	}
	return true, nil
}

func (s *Store) managedCheckout(ctx context.Context, workspaceID, sourceID string) (Workspace, Checkout, error) {
	ws, nonce, err := s.workspaceWithNonce(ctx, workspaceID)
	var empty Checkout
	if err != nil {
		return ws, empty, err
	}
	if ws.Status != WorkspaceStatusReady {
		return ws, empty, ErrConflict
	}
	if err := s.requireActiveProject(ctx, ws.ProjectID); err != nil {
		return ws, empty, err
	}
	if err := validateOwnerMarker(ws.RootPath, ws.ProjectID, ws.ID, nonce); err != nil {
		return ws, empty, err
	}
	checkouts, _, err := s.workspaceBindings(ctx, ws.ID)
	if err != nil {
		return ws, empty, err
	}
	for _, c := range checkouts {
		if c.SourceID == sourceID {
			return ws, c, s.validateWorkspaceBindingTarget(ctx, ws, c.WorktreePath)
		}
	}
	return ws, empty, ErrNotFound
}

// RemoveWorkspaceCheckout only removes a confirmed, clean, owned Git worktree.
// Keep both the branch and project registration. Never force removal.
func (s *Store) RemoveWorkspaceCheckout(ctx context.Context, workspaceID, sourceID, branch string) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	ws, c, err := s.managedCheckout(ctx, workspaceID, sourceID)
	if err != nil {
		return err
	}
	if c.BranchName != branch || branch == "" || c.Status != "ready" {
		return fmt.Errorf("%w: confirm the ready checkout's branch", ErrConflict)
	}
	source, err := s.GetSource(ctx, ws.ProjectID, sourceID)
	if err != nil {
		return err
	}
	ref := checkoutOwnershipRef(ws.ID, source.SourceKey)
	_, err = os.Lstat(c.WorktreePath)
	if err == nil {
		if _, err := s.liveCheckoutHead(ctx, ws, c); err != nil {
			return err
		}
		if err := checkVisibleIndex(ctx, c.WorktreePath); err != nil {
			return err
		}
		// git worktree remove can discard ignored files even without --force.
		changes, err := runGitMutation(ctx, c.WorktreePath, "status", "--porcelain", "--untracked-files=all", "--ignored", "--ignore-submodules=none", "-z")
		if err != nil {
			return err
		}
		if changes != "" {
			return fmt.Errorf("%w: worktree contains changes, untracked or ignored files", ErrConflict)
		}
		if err := removeCheckout(ctx, source, c, false); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err := verifySourceIdentity(ctx, source); err != nil {
		return err
	}
	if err := verifyCheckoutRemoved(ctx, source, c); err != nil {
		return err
	}
	// If interrupted before the catalog write, the same removal can finish
	// with the worktree already gone. Never remove the user's branch ref.
	owned, err := checkoutMarkerPresent(ctx, source, ref, c.BaseCommit)
	if err != nil {
		return err
	}
	if owned {
		if _, err := runGitMutation(ctx, source.CanonicalPath, "update-ref", "--no-deref", "-d", ref, c.BaseCommit); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM workspace_checkouts WHERE workspace_id=? AND source_id=?", ws.ID, sourceID)
	return err
}

// Both status and worktree remove can overlook edits hidden by index flags.
// Stream the index so large repositories do not hit the Git output limit.
func checkVisibleIndex(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "ls-files", "-v")
	cmd.Env = sanitizedGitEnvironment(os.Environ())
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(out)
	for scanner.Scan() {
		// Without -z, Git quotes any embedded newline in a path.
		if line := scanner.Bytes(); len(line) == 0 || line[0] != 'H' {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("%w: worktree index contains hidden or unmerged entries", ErrConflict)
		}
	}
	if err := scanner.Err(); err != nil {
		cancel()
		_ = cmd.Wait()
		return err
	}
	return cmd.Wait()
}
