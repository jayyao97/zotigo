package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrNotFound    = errors.New("workspace catalog record not found")
	ErrConflict    = errors.New("workspace catalog conflict")
	ErrInvalid     = errors.New("invalid workspace catalog input")
	ErrSourceInUse = errors.New("workspace source is in use")
)

func (s *Store) CreateProject(ctx context.Context, name string) (Project, error) {
	return s.createProject(ctx, "project_"+uuid.NewString(), name)
}

func (s *Store) createProject(ctx context.Context, id, name string) (Project, error) {
	name, err := normalizeProjectName(name)
	if err != nil {
		return Project{}, err
	}
	now := time.Now().UTC()
	project := Project{
		ID:        id,
		Name:      name,
		Status:    ProjectStatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	project.storageName = projectStorageName(project.Name, project.ID)
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO projects(id, name, storage_name, status, created_at, updated_at) VALUES(?, ?, ?, ?, ?, ?)
	`, project.ID, project.Name, project.storageName, project.Status, unixMillis(now), unixMillis(now))
	if err != nil {
		return Project{}, fmt.Errorf("create project: %w", err)
	}
	return project, nil
}

func (s *Store) RenameProject(ctx context.Context, id string, name string) (Project, error) {
	name, err := normalizeProjectName(name)
	if err != nil {
		return Project{}, err
	}
	project, err := s.GetProject(ctx, id)
	if err != nil {
		return Project{}, err
	}
	if project.Status == ProjectStatusDeleting {
		return Project{}, fmt.Errorf("%w: project is deleting", ErrConflict)
	}
	now := time.Now().UTC()
	result, err := s.db.ExecContext(ctx, `
		UPDATE projects SET name = ?, updated_at = ? WHERE id = ?
	`, name, unixMillis(now), id)
	if err != nil {
		return Project{}, fmt.Errorf("rename project: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Project{}, fmt.Errorf("rename project affected rows: %w", err)
	}
	if affected == 0 {
		return Project{}, ErrNotFound
	}
	return s.GetProject(ctx, id)
}

func normalizeProjectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return "", ErrInvalid
	}
	return name, nil
}

func (s *Store) GetProject(ctx context.Context, id string) (Project, error) {
	return scanProject(s.db.QueryRowContext(ctx, `
		SELECT id, name, storage_name, status, archived_at, created_at, updated_at FROM projects WHERE id = ?
	`, id))
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	status := ProjectStatusActive
	return s.listProjects(ctx, &status)
}

func (s *Store) ListArchivedProjects(ctx context.Context) ([]Project, error) {
	status := ProjectStatusArchived
	return s.listProjects(ctx, &status)
}

func (s *Store) ListAllProjects(ctx context.Context) ([]Project, error) {
	return s.listProjects(ctx, nil)
}

func (s *Store) listProjects(ctx context.Context, status *ProjectStatus) ([]Project, error) {
	query := `
		SELECT id, name, storage_name, status, archived_at, created_at, updated_at
		FROM projects`
	args := make([]any, 0, 1)
	if status != nil {
		query += ` WHERE status = ?`
		args = append(args, *status)
	}
	query += ` ORDER BY updated_at DESC, id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	projects := make([]Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	return projects, nil
}

func (s *Store) AddSource(ctx context.Context, projectID string, input SourceInput) (Source, error) {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	if err := validateSourceInput(input); err != nil {
		return Source{}, err
	}
	if err := s.requireActiveProject(ctx, projectID); err != nil {
		return Source{}, err
	}
	now := time.Now().UTC()
	source := Source{
		ID:              "source_" + uuid.NewString(),
		ProjectID:       projectID,
		Kind:            input.Kind,
		CanonicalPath:   input.CanonicalPath,
		GitCommonDir:    input.GitCommonDir,
		GitObjectFormat: input.GitObjectFormat,
		FolderMode:      input.FolderMode,
		SourceKey:       input.SourceKey,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	row := s.db.QueryRowContext(ctx, `
		INSERT INTO sources(
			id, project_id, kind, canonical_path, git_common_dir,
			git_object_format, folder_mode, source_key, created_at, updated_at
		) VALUES(?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)
		ON CONFLICT(project_id, canonical_path) DO UPDATE SET registered = 1, updated_at = excluded.updated_at
		WHERE sources.registered = 0 AND sources.kind = excluded.kind
			AND sources.git_common_dir IS excluded.git_common_dir
			AND sources.git_object_format IS excluded.git_object_format
			AND sources.folder_mode IS excluded.folder_mode AND sources.source_key = excluded.source_key
		RETURNING id, project_id, kind, canonical_path, git_common_dir,
			git_object_format, folder_mode, source_key, created_at, updated_at
	`, source.ID, source.ProjectID, source.Kind, source.CanonicalPath,
		source.GitCommonDir, source.GitObjectFormat, source.FolderMode,
		source.SourceKey, unixMillis(now), unixMillis(now))
	// Re-registration preserves the identity used by existing workspace bindings.
	source, err := scanSource(row)
	if err != nil {
		if isConstraintError(err) || errors.Is(err, ErrNotFound) {
			return Source{}, fmt.Errorf("%w: source already registered or project missing", ErrConflict)
		}
		return Source{}, fmt.Errorf("add source: %w", err)
	}
	// Re-adding an already migrated path keeps its established managed identity;
	// a new path is left local until background preparation succeeds.
	var replacement sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT replacement_source_id FROM source_repositories WHERE source_id=?`, source.ID).Scan(&replacement)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Source{}, err
	}
	if replacement.Valid {
		if _, err := s.db.ExecContext(ctx, `UPDATE sources SET registered=CASE WHEN id=? THEN 1 ELSE 0 END WHERE id IN (?,?)`, replacement.String, replacement.String, source.ID); err != nil {
			return Source{}, err
		}
		return s.GetSource(ctx, projectID, replacement.String)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM source_repository_migrations WHERE source_id=? AND status='local'`, source.ID); err != nil {
		return Source{}, err
	}
	s.wakeRepositoryMigration()
	return s.sourceRepository(ctx, source)
}

func (s *Store) GetSource(ctx context.Context, projectID string, sourceID string) (Source, error) {
	source, err := scanSource(s.db.QueryRowContext(ctx, `
		SELECT id, project_id, kind, canonical_path, git_common_dir,
		       git_object_format, folder_mode, source_key, created_at, updated_at
		FROM sources WHERE id = ? AND project_id = ?
	`, sourceID, projectID))
	if err != nil {
		return Source{}, err
	}
	return s.sourceRepository(ctx, source)
}

func (s *Store) ListSources(ctx context.Context, projectID string) ([]Source, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, project_id, kind, canonical_path, git_common_dir,
		       git_object_format, folder_mode, source_key, created_at, updated_at
		FROM sources WHERE project_id = ? AND registered = 1 ORDER BY source_key ASC, id ASC
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sources := make([]Source, 0)
	for rows.Next() {
		source, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	_ = rows.Close()
	for index := range sources {
		source, err := s.sourceRepository(ctx, sources[index])
		if err != nil {
			return nil, err
		}
		sources[index] = source
	}
	return sources, nil
}

func (s *Store) DeleteSource(ctx context.Context, projectID string, sourceID string) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	if err := s.requireActiveProject(ctx, projectID); err != nil {
		return err
	}
	// A client can still hold the original ID after background migration has
	// switched the project registration. Remove the current project reference.
	var currentID string
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN s.registered=1 THEN s.id ELSE COALESCE(sr.replacement_source_id,s.id) END
	 FROM sources s LEFT JOIN source_repositories sr ON sr.source_id=s.id
	 WHERE s.id=? AND s.project_id=?`, sourceID, projectID).Scan(&currentID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("resolve source for deletion: %w", err)
	}
	// Existing bindings still need this metadata for restore and deletion.
	result, err := s.db.ExecContext(ctx, `UPDATE sources SET registered = 0, updated_at = ? WHERE id = ? AND project_id = ?`, unixMillis(time.Now().UTC()), currentID, projectID)
	if err != nil {
		return fmt.Errorf("delete source: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete source result: %w", err)
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CreateWorkspace(ctx context.Context, projectID string, title string) (Workspace, error) {
	return s.CreateWorkspacePlan(ctx, projectID, title, nil)
}

// ReservedWorkspaceIDs lets the daemon protect a reserved home even if the
// process stopped between a catalog insert and its final checkpoint.
func ReservedWorkspaceIDs(reservation uuid.UUID, projectID string) (string, string) {
	if projectID == "" {
		projectID = "project_" + reservation.String()
	}
	return projectID, "workspace_" + reservation.String()
}

// CreateReservedWorkspace resumes an empty workspace plan after interruption.
// The caller serializes retries and persists a fresh reservation before the
// first attempt. A supplied project ID always refers to an existing project.
func (s *Store) CreateReservedWorkspace(ctx context.Context, reservation uuid.UUID, projectID, projectName, title string) (Workspace, error) {
	if reservation == uuid.Nil {
		return Workspace{}, ErrInvalid
	}
	newProject := projectID == ""
	projectID, id := ReservedWorkspaceIDs(reservation, projectID)
	if newProject {
		_, err := s.GetProject(ctx, projectID)
		if errors.Is(err, ErrNotFound) {
			_, err = s.createProject(ctx, projectID, projectName)
		}
		if err != nil {
			return Workspace{}, err
		}
	}
	ws, err := s.GetWorkspace(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return s.createWorkspacePlan(ctx, id, projectID, title, nil)
	}
	if err == nil && ws.ProjectID != projectID {
		return Workspace{}, ErrConflict
	}
	return ws, err
}

func (s *Store) RenameWorkspace(ctx context.Context, id string, title string) (Workspace, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 200 {
		return Workspace{}, ErrInvalid
	}
	workspace, err := s.GetWorkspace(ctx, id)
	if err != nil {
		return Workspace{}, err
	}
	if workspace.Status == WorkspaceStatusDeleting {
		return Workspace{}, fmt.Errorf("%w: workspace is deleting", ErrConflict)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE workspaces SET title = ?, updated_at = ? WHERE id = ? AND status != 'deleted'
	`, title, unixMillis(time.Now().UTC()), id)
	if err != nil {
		return Workspace{}, fmt.Errorf("rename workspace: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Workspace{}, fmt.Errorf("rename workspace affected rows: %w", err)
	}
	if affected == 0 {
		return Workspace{}, ErrNotFound
	}
	return s.GetWorkspace(ctx, id)
}

func (s *Store) CreateWorkspacePlan(ctx context.Context, projectID string, title string, selections []WorkspaceSourceInput) (Workspace, error) {
	return s.createWorkspacePlan(ctx, "workspace_"+uuid.NewString(), projectID, title, selections)
}

func (s *Store) createWorkspacePlan(ctx context.Context, id, projectID, title string, selections []WorkspaceSourceInput) (Workspace, error) {
	releaseCache := s.holdDefaultCacheRefs(ctx)
	defer releaseCache()
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 200 {
		return Workspace{}, ErrInvalid
	}
	project, err := s.GetProject(ctx, projectID)
	if err != nil {
		return Workspace{}, err
	}
	if project.Status != ProjectStatusActive {
		return Workspace{}, fmt.Errorf("%w: project is %s", ErrConflict, project.Status)
	}
	prepared := make([]WorkspaceSourceInput, len(selections))
	for index, selection := range selections {
		prepared[index], err = s.prepareRepositorySelection(ctx, projectID, selection)
		if err != nil {
			return Workspace{}, err
		}
	}
	selections = prepared
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	if err := s.requireActiveProject(ctx, projectID); err != nil {
		return Workspace{}, err
	}
	storageName := workspaceStorageName(title, id)
	rootPath := filepath.Join(s.rootDir, "projects", project.storageName, "workspaces", storageName)
	now := time.Now().UTC()
	workspace := Workspace{
		ID:          id,
		ProjectID:   projectID,
		Title:       title,
		RootPath:    rootPath,
		Status:      WorkspaceStatusProvisioning,
		CreatedAt:   now,
		UpdatedAt:   now,
		storageName: storageName,
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Workspace{}, fmt.Errorf("begin workspace plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO workspaces(
			id, project_id, title, storage_name, root_path, owner_nonce, status, created_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, workspace.ID, workspace.ProjectID, workspace.Title, workspace.storageName,
		workspace.RootPath, uuid.NewString(), workspace.Status, unixMillis(now), unixMillis(now)); err != nil {
		if isConstraintError(err) {
			return Workspace{}, fmt.Errorf("%w: project missing or workspace path reserved", ErrConflict)
		}
		return Workspace{}, fmt.Errorf("create workspace: %w", err)
	}
	seen := make(map[string]struct{}, len(selections))
	for _, selection := range selections {
		if selection.SourceID == "" {
			return Workspace{}, ErrInvalid
		}
		if _, exists := seen[selection.SourceID]; exists {
			return Workspace{}, fmt.Errorf("%w: duplicate workspace source", ErrInvalid)
		}
		seen[selection.SourceID] = struct{}{}
		if err := s.planWorkspaceSource(ctx, tx, workspace, selection); err != nil {
			return Workspace{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Workspace{}, fmt.Errorf("commit workspace plan: %w", err)
	}
	return workspace, nil
}

func (s *Store) GetWorkspace(ctx context.Context, id string) (Workspace, error) {
	return scanWorkspace(s.db.QueryRowContext(ctx, `
		SELECT id, project_id, title, storage_name, root_path, status, error,
		       archived_at, deleted_at, created_at, updated_at
		FROM workspaces WHERE id = ? AND status != 'deleted'
	`, id))
}

func (s *Store) ListWorkspaces(ctx context.Context, projectID string, includeArchived bool) ([]Workspace, error) {
	query := `
		SELECT id, project_id, title, storage_name, root_path, status, error,
		       archived_at, deleted_at, created_at, updated_at
		FROM workspaces WHERE project_id = ? AND status != 'deleted'`
	if !includeArchived {
		query += ` AND status NOT IN ('archiving', 'archived', 'deleting')`
	}
	query += ` ORDER BY updated_at DESC, id ASC`
	rows, err := s.db.QueryContext(ctx, query, projectID)
	if err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	defer func() { _ = rows.Close() }()

	workspaces := make([]Workspace, 0)
	for rows.Next() {
		workspace, err := scanWorkspace(rows)
		if err != nil {
			return nil, err
		}
		workspaces = append(workspaces, workspace)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	return workspaces, nil
}

func (s *Store) workspaceWithNonce(ctx context.Context, id string) (Workspace, string, error) {
	workspace, err := s.GetWorkspace(ctx, id)
	if err != nil {
		return Workspace{}, "", err
	}
	var nonce string
	if err := s.db.QueryRowContext(ctx, `SELECT owner_nonce FROM workspaces WHERE id = ?`, id).Scan(&nonce); err != nil {
		return Workspace{}, "", scanError("workspace owner", err)
	}
	return workspace, nonce, nil
}

func (s *Store) setWorkspaceStatus(ctx context.Context, id string, status WorkspaceStatus, errorText string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE workspaces
		SET status = ?, error = NULLIF(?, ''), updated_at = ?
		WHERE id = ? AND status != 'deleted'
	`, status, errorText, unixMillis(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("update workspace status: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update workspace status result: %w", err)
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) workspaceBindings(ctx context.Context, workspaceID string) ([]Checkout, []FolderBinding, error) {
	checkoutRows, err := s.db.QueryContext(ctx, `
		SELECT workspace_id, source_id, worktree_path, base_ref, base_commit,
		       branch_name, owned_head, status, error, used_cached_base, base_synced_at
		FROM workspace_checkouts WHERE workspace_id = ? ORDER BY source_id
	`, workspaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("list workspace checkouts: %w", err)
	}
	checkouts := make([]Checkout, 0)
	for checkoutRows.Next() {
		var checkout Checkout
		var errorText sql.NullString
		var synced sql.NullInt64
		if err := checkoutRows.Scan(&checkout.WorkspaceID, &checkout.SourceID,
			&checkout.WorktreePath, &checkout.BaseRef, &checkout.BaseCommit,
			&checkout.BranchName, &checkout.OwnedHead, &checkout.Status, &errorText, &checkout.UsedCachedBase, &synced); err != nil {
			_ = checkoutRows.Close()
			return nil, nil, fmt.Errorf("scan workspace checkout: %w", err)
		}
		checkout.Error = errorText.String
		if synced.Valid {
			value := fromUnixMillis(synced.Int64)
			checkout.BaseSyncedAt = &value
		}
		checkouts = append(checkouts, checkout)
	}
	if err := checkoutRows.Err(); err != nil {
		_ = checkoutRows.Close()
		return nil, nil, fmt.Errorf("list workspace checkouts: %w", err)
	}
	if err := checkoutRows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close workspace checkouts: %w", err)
	}

	folderRows, err := s.db.QueryContext(ctx, `
		SELECT workspace_id, source_id, mode, target_path, status, error
		FROM workspace_folders WHERE workspace_id = ? ORDER BY source_id
	`, workspaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("list workspace folders: %w", err)
	}
	defer func() { _ = folderRows.Close() }()
	folders := make([]FolderBinding, 0)
	for folderRows.Next() {
		var folder FolderBinding
		var errorText sql.NullString
		if err := folderRows.Scan(&folder.WorkspaceID, &folder.SourceID, &folder.Mode,
			&folder.TargetPath, &folder.Status, &errorText); err != nil {
			return nil, nil, fmt.Errorf("scan workspace folder: %w", err)
		}
		folder.Error = errorText.String
		folders = append(folders, folder)
	}
	if err := folderRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("list workspace folders: %w", err)
	}
	return checkouts, folders, nil
}

func (s *Store) setCheckoutBranchAndOwnedHead(ctx context.Context, workspaceID string, sourceID string, branchName string, head string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE workspace_checkouts SET branch_name = ?, owned_head = ?
		WHERE workspace_id = ? AND source_id = ?
	`, branchName, head, workspaceID, sourceID)
	if err != nil {
		return fmt.Errorf("update workspace checkout branch: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) setCheckoutStatus(ctx context.Context, workspaceID string, sourceID string, status string, errorText string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE workspace_checkouts SET status = ?, error = NULLIF(?, '')
		WHERE workspace_id = ? AND source_id = ?
	`, status, errorText, workspaceID, sourceID)
	if err != nil {
		return fmt.Errorf("update workspace checkout: %w", err)
	}
	return nil
}

func (s *Store) setFolderStatus(ctx context.Context, workspaceID string, sourceID string, status string, errorText string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE workspace_folders SET status = ?, error = NULLIF(?, '')
		WHERE workspace_id = ? AND source_id = ?
	`, status, errorText, workspaceID, sourceID)
	if err != nil {
		return fmt.Errorf("update workspace folder: %w", err)
	}
	return nil
}

func validateSourceInput(input SourceInput) error {
	if input.CanonicalPath == "" || !filepath.IsAbs(input.CanonicalPath) || input.SourceKey == "" {
		return ErrInvalid
	}
	switch input.Kind {
	case SourceKindGit:
		if input.GitCommonDir == "" || !filepath.IsAbs(input.GitCommonDir) ||
			(input.GitObjectFormat != "sha1" && input.GitObjectFormat != "sha256") || input.FolderMode != "" {
			return ErrInvalid
		}
	case SourceKindFolder:
		if input.GitCommonDir != "" || input.GitObjectFormat != "" ||
			(input.FolderMode != FolderModeDirect && input.FolderMode != FolderModeReference && input.FolderMode != FolderModeCopy) {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanProject(row scanner) (Project, error) {
	var project Project
	var archivedAt sql.NullInt64
	var createdAt, updatedAt int64
	if err := row.Scan(&project.ID, &project.Name, &project.storageName, &project.Status, &archivedAt, &createdAt, &updatedAt); err != nil {
		return Project{}, scanError("project", err)
	}
	project.ArchivedAt = nullableTime(archivedAt)
	project.CreatedAt = fromUnixMillis(createdAt)
	project.UpdatedAt = fromUnixMillis(updatedAt)
	return project, nil
}

func (s *Store) requireActiveProject(ctx context.Context, projectID string) error {
	project, err := s.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	if project.Status != ProjectStatusActive {
		return fmt.Errorf("%w: project is %s", ErrConflict, project.Status)
	}
	return nil
}

func scanSource(row scanner) (Source, error) {
	var source Source
	var gitCommonDir, gitObjectFormat, folderMode sql.NullString
	var createdAt, updatedAt int64
	if err := row.Scan(&source.ID, &source.ProjectID, &source.Kind,
		&source.CanonicalPath, &gitCommonDir, &gitObjectFormat, &folderMode,
		&source.SourceKey, &createdAt, &updatedAt); err != nil {
		return Source{}, scanError("source", err)
	}
	source.GitCommonDir = gitCommonDir.String
	source.GitObjectFormat = gitObjectFormat.String
	source.FolderMode = FolderMode(folderMode.String)
	source.CreatedAt = fromUnixMillis(createdAt)
	source.UpdatedAt = fromUnixMillis(updatedAt)
	return source, nil
}

func scanWorkspace(row scanner) (Workspace, error) {
	var workspace Workspace
	var errorText sql.NullString
	var archivedAt, deletedAt sql.NullInt64
	var createdAt, updatedAt int64
	if err := row.Scan(&workspace.ID, &workspace.ProjectID, &workspace.Title, &workspace.storageName,
		&workspace.RootPath, &workspace.Status, &errorText, &archivedAt, &deletedAt,
		&createdAt, &updatedAt); err != nil {
		return Workspace{}, scanError("workspace", err)
	}
	workspace.Error = errorText.String
	workspace.ArchivedAt = nullableTime(archivedAt)
	workspace.DeletedAt = nullableTime(deletedAt)
	workspace.CreatedAt = fromUnixMillis(createdAt)
	workspace.UpdatedAt = fromUnixMillis(updatedAt)
	return workspace, nil
}

func scanError(kind string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return fmt.Errorf("scan %s: %w", kind, err)
}

func unixMillis(value time.Time) int64 {
	return value.UnixMilli()
}

func fromUnixMillis(value int64) time.Time {
	return time.UnixMilli(value).UTC()
}

func nullableTime(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	timestamp := fromUnixMillis(value.Int64)
	return &timestamp
}

func isConstraintError(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "constraint failed")
}
