package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

type repositorySelection struct {
	RepositoryID   string `json:"repository_id,omitempty"`
	SourceID       string `json:"source_id,omitempty"`
	BranchName     string `json:"branch_name,omitempty"`
	BaseRef        string `json:"base_ref,omitempty"`
	ExpectedCommit string `json:"expected_commit,omitempty"`
}

type repositoryState struct {
	RepositoryID  string `json:"repository_id,omitempty"`
	SourceID      string `json:"source_id,omitempty"`
	Name          string `json:"name,omitempty"`
	Status        string `json:"status"`
	Error         string `json:"error,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	Branch        string `json:"branch_name,omitempty"`
	BaseRef       string `json:"base_ref,omitempty"`
	BaseCommit    string `json:"base_commit,omitempty"`
	HeadCommit    string `json:"head_commit,omitempty"`
	Worktree      string `json:"worktree_path,omitempty"`
	Cached        bool   `json:"used_cached_base,omitempty"`
}

func (h *handler) checkoutState(ctx context.Context, workspaceID string, c workspace.WorkspaceSource) repositoryState {
	state := repositoryState{RepositoryID: c.RepositoryID, SourceID: c.Source.ID, Name: filepath.Base(c.Source.CanonicalPath), Status: c.Status, Error: c.Error, Branch: c.BranchName, BaseRef: c.BaseRef, BaseCommit: c.BaseCommit, Worktree: c.WorktreePath, Cached: c.UsedCachedBase}
	if state.Status == "ready" {
		head, err := h.catalog.WorkspaceCheckoutHead(ctx, workspaceID, c.Source.ID)
		if err != nil {
			state.Status = "unavailable"
			state.Error = err.Error()
		} else {
			state.HeadCommit = head
		}
	}
	return state
}

func (h *handler) mainRepositoryTool(ctx context.Context, req wire.RuntimeToolRequest, ws workspace.Workspace) (any, error) {
	var input struct {
		ProjectID   string `json:"project_id"`
		WorkspaceID string `json:"workspace_id"`
		Action      string `json:"action"`
		repositorySelection
	}
	if err := decodeSessionToolArguments(req.Arguments, &input); err != nil {
		return nil, err
	}
	if input.WorkspaceID != "" && (ws.ID != input.WorkspaceID || ws.ProjectID != input.ProjectID) {
		return nil, errors.New("workspace_id must belong to project_id")
	}
	if input.ProjectID != "" {
		project, err := h.catalog.GetProject(ctx, input.ProjectID)
		if err != nil {
			return nil, err
		}
		if project.Status != workspace.ProjectStatusActive {
			return nil, errors.New("project is not active")
		}
	}
	if req.Name == "list_repositories" {
		if input.Action != "" || input.repositorySelection != (repositorySelection{SourceID: input.SourceID}) {
			return nil, workspace.ErrInvalid
		}
		return h.repositoryList(ctx, input.ProjectID, input.WorkspaceID, input.SourceID)
	}
	if input.ProjectID == "" {
		return nil, errors.New("project_id required")
	}
	return h.repositoryReceipt(req, input, func(begin func() error) (any, error) {
		if err := begin(); err != nil {
			return nil, err
		}
		switch input.Action {
		case "link":
			if input.WorkspaceID != "" || input.RepositoryID == "" || input.repositorySelection != (repositorySelection{RepositoryID: input.RepositoryID}) {
				return nil, workspace.ErrInvalid
			}
			source, err := h.catalog.AddRepositorySource(ctx, input.ProjectID, input.RepositoryID)
			if err != nil {
				return nil, err
			}
			return repositoryState{RepositoryID: input.RepositoryID, SourceID: source.ID, Status: "linked"}, nil
		case "unlink":
			if input.WorkspaceID != "" || input.SourceID == "" || input.repositorySelection != (repositorySelection{SourceID: input.SourceID}) {
				return nil, workspace.ErrInvalid
			}
			source, err := h.catalog.GetSource(ctx, input.ProjectID, input.SourceID)
			if err != nil {
				return nil, err
			}
			if source.Kind != workspace.SourceKindGit {
				return nil, workspace.ErrInvalid
			}
			return repositoryState{Status: "unlinked", SourceID: source.ID}, h.catalog.DeleteSource(ctx, input.ProjectID, input.SourceID)
		}
		if input.WorkspaceID == "" {
			return nil, errors.New("workspace_id required")
		}
		switch input.Action {
		case "checkout":
			if _, err := h.validateRepository(ctx, input.ProjectID, input.repositorySelection); err != nil {
				return nil, err
			}
			return h.checkoutRepository(ctx, ws, input.repositorySelection)
		case "retry":
			if input.SourceID == "" || input.repositorySelection != (repositorySelection{SourceID: input.SourceID}) {
				return nil, workspace.ErrInvalid
			}
			checkout, err := h.catalog.RetryWorkspaceCheckout(ctx, ws.ID, input.SourceID)
			if err != nil {
				return nil, err
			}
			return h.checkoutState(ctx, ws.ID, checkout), nil
		case "remove_worktree":
			if input.SourceID == "" || input.BranchName == "" || input.repositorySelection != (repositorySelection{SourceID: input.SourceID, BranchName: input.BranchName}) {
				return nil, workspace.ErrInvalid
			}
			release, blocked, err := h.lockWorkspaceSessionsForChange(ctx, ws.ID, false)
			defer release()
			if err != nil {
				return nil, err
			}
			if blocked {
				return nil, errors.New("workspace has active sessions")
			}
			return repositoryState{SourceID: input.SourceID, Status: "removed", Branch: input.BranchName}, h.catalog.RemoveWorkspaceCheckout(ctx, ws.ID, input.SourceID, input.BranchName)
		default:
			return nil, workspace.ErrInvalid
		}
	})
}

// A replay must not recreate a checkout that the user subsequently removed,
// or remove a replacement checkout. Cache the outcome, not the live inventory.
func (h *handler) repositoryReceipt(req wire.RuntimeToolRequest, input any, run func(begin func() error) (any, error)) (any, error) {
	key := toolDigest(req.TurnID, req.CallID)
	unlock := h.sessionOps.lock("main-repository:" + key)
	defer unlock()
	dir := filepath.Join(h.sessionStoreRoot(), "main-workspaces", "receipts")
	path := filepath.Join(dir, key+".json")
	var receipt struct {
		Digest string
		Result json.RawMessage `json:",omitempty"`
		Error  string          `json:",omitempty"`
	}
	normalized, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	digest := toolDigest(req.Name, string(normalized))
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &receipt) != nil || receipt.Digest != digest {
			return nil, sessionlog.ErrCommandIDConflict
		}
		if receipt.Error != "" {
			return nil, errors.New(receipt.Error)
		}
		if len(receipt.Result) == 0 {
			return nil, errors.New("repository operation outcome unknown; inspect list_repositories before taking further action")
		}
		return receipt.Result, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// The workspace reservation is recoverable. Once Git or project links
	// may have changed, a missing result must never authorize another write.
	result, err := run(func() error {
		receipt.Digest = digest
		return saveSessionToolOperation(dir, path, receipt)
	})
	if err != nil {
		if receipt.Digest != "" {
			receipt.Error = err.Error()
			if saveErr := saveSessionToolOperation(dir, path, receipt); saveErr != nil {
				return nil, errors.Join(err, saveErr)
			}
		}
		return nil, err
	}
	receipt.Digest = digest
	receipt.Result, err = json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return result, saveSessionToolOperation(dir, path, receipt)
}

func (h *handler) repositoryList(ctx context.Context, projectID, workspaceID, sourceID string) (any, error) {
	if projectID == "" {
		if sourceID != "" {
			return nil, errors.New("source_id requires project_id")
		}
		repos, err := h.catalog.ListRepositories(ctx)
		if err != nil {
			return nil, err
		}
		entries := make([]repositoryState, 0, len(repos))
		for _, repo := range repos {
			status := "ready"
			if repo.LastSyncedAt == nil {
				status = "preparing"
				if repo.LastSyncError != "" {
					status = "error"
				}
			} else if repo.LastSyncError != "" {
				status = "cached"
			}
			entries = append(entries, repositoryState{RepositoryID: repo.ID, Name: repo.Name, DefaultBranch: repo.DefaultBranch, Status: status, Error: repo.LastSyncError})
		}
		return map[string]any{"repositories": entries}, nil
	}
	sources, err := h.catalog.ListSources(ctx, projectID)
	if err != nil {
		return nil, err
	}
	entries := []repositoryState{}
	for _, s := range sources {
		if s.Kind != workspace.SourceKindGit {
			continue
		}
		entries = append(entries, repositoryState{SourceID: s.ID, RepositoryID: s.RepositoryID, Name: filepath.Base(s.CanonicalPath), Status: "linked", DefaultBranch: s.DefaultBranch, Error: s.LastSyncError})
	}
	result := map[string]any{"project_id": projectID, "sources": entries}
	if sourceID != "" {
		branches, err := h.catalog.ListSourceBranches(ctx, projectID, sourceID)
		if err != nil {
			return nil, err
		}
		result["branches"] = branches
	}
	if workspaceID != "" {
		checkouts, err := h.catalog.ListWorkspaceSources(ctx, workspaceID)
		if err != nil {
			return nil, err
		}
		rows := []repositoryState{}
		for _, c := range checkouts {
			if c.Source.Kind == workspace.SourceKindGit {
				rows = append(rows, h.checkoutState(ctx, workspaceID, c))
			}
		}
		result["workspace_id"] = workspaceID
		result["checkouts"] = rows
	}
	return result, nil
}

func (h *handler) validateRepository(ctx context.Context, projectID string, sel repositorySelection) (string, error) {
	if (sel.RepositoryID == "") == (sel.SourceID == "") {
		return "", errors.New("choose exactly one repository_id or project source_id")
	}
	for _, v := range []string{sel.RepositoryID, sel.SourceID, sel.BaseRef, sel.BranchName, sel.ExpectedCommit} {
		if len(v) > 200 || strings.TrimSpace(v) != v || strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\r\n") {
			return "", workspace.ErrInvalid
		}
	}
	if sel.RepositoryID != "" {
		repo, err := h.catalog.GetRepository(ctx, sel.RepositoryID)
		return repo.ID, err
	}
	if projectID == "" {
		return "", errors.New("new projects require repository_id")
	}
	sources, err := h.catalog.ListSources(ctx, projectID)
	if err != nil {
		return "", err
	}
	for _, s := range sources {
		if s.ID == sel.SourceID && s.Kind == workspace.SourceKindGit {
			if s.RepositoryID != "" {
				return s.RepositoryID, nil
			}
			return s.ID, nil
		}
	}
	return "", errors.New("no registered Git source with this ID in the project")
}

func (h *handler) checkoutRepository(ctx context.Context, ws workspace.Workspace, sel repositorySelection) (repositoryState, error) {
	state := repositoryState{SourceID: sel.SourceID, RepositoryID: sel.RepositoryID}
	if sel.RepositoryID != "" {
		// A registered source already has a cache. AddWorkspaceSource refreshes it.
		sources, err := h.catalog.ListSources(ctx, ws.ProjectID)
		if err != nil {
			return state, err
		}
		for _, source := range sources {
			if source.RepositoryID == sel.RepositoryID {
				state.SourceID = source.ID
				break
			}
		}
	}
	if state.SourceID == "" {
		source, err := h.catalog.AddRepositorySource(ctx, ws.ProjectID, sel.RepositoryID)
		if err != nil {
			return state, err
		}
		state.SourceID = source.ID
	}
	c, err := h.catalog.AddWorkspaceSource(ctx, ws.ID, workspace.WorkspaceSourceInput{SourceID: state.SourceID, BranchName: sel.BranchName, BaseRef: sel.BaseRef, ExpectedCommit: sel.ExpectedCommit})
	if err != nil {
		return state, fmt.Errorf("checkout failed for project source_id %s; inspect list_repositories before retrying: %w", state.SourceID, err)
	}
	return h.checkoutState(ctx, ws.ID, c), nil
}

func (h *handler) checkoutSelections(ctx context.Context, ws workspace.Workspace, selections []repositorySelection) []repositoryState {
	results := make([]repositoryState, 0, len(selections))
	for _, sel := range selections {
		state, err := h.checkoutRepository(ctx, ws, sel)
		if err != nil {
			state.Status = "error"
			state.Error = err.Error()
		}
		results = append(results, state)
	}
	return results
}
