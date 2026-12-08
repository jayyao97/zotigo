package workspace

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"
)

func (s *Store) AssignSession(ctx context.Context, sessionID string, workspaceID string) (SessionOrganization, error) {
	if sessionID == "" || workspaceID == "" {
		return SessionOrganization{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SessionOrganization{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var projectID string
	var status WorkspaceStatus
	if err := tx.QueryRowContext(ctx, `SELECT project_id, status FROM workspaces WHERE id = ?`, workspaceID).Scan(&projectID, &status); err != nil {
		if err == sql.ErrNoRows {
			return SessionOrganization{}, ErrNotFound
		}
		return SessionOrganization{}, err
	}
	if status != WorkspaceStatusReady {
		return SessionOrganization{}, fmt.Errorf("%w: workspace is not ready", ErrConflict)
	}
	var firstPosition sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MIN(workspace_position)
		FROM session_organization WHERE workspace_id = ?
	`, workspaceID).Scan(&firstPosition); err != nil {
		return SessionOrganization{}, err
	}
	now := time.Now().UTC()
	// Allocate at the front in the assignment transaction, including when existing
	// positions were manually reordered or another session was created this millisecond.
	position := -unixMillis(now)
	if firstPosition.Valid && firstPosition.Int64 <= position {
		if firstPosition.Int64 == math.MinInt64 {
			return SessionOrganization{}, fmt.Errorf("%w: session position space exhausted", ErrConflict)
		}
		position = firstPosition.Int64 - 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_organization(
			session_id, project_id, workspace_id, workspace_position,
			created_at, activity_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?)
	`, sessionID, projectID, workspaceID, position, unixMillis(now), unixMillis(now), unixMillis(now)); err != nil {
		if isConstraintError(err) {
			return SessionOrganization{}, fmt.Errorf("%w: session is already organized", ErrConflict)
		}
		return SessionOrganization{}, err
	}
	organization, err := scanOrganization(tx.QueryRowContext(ctx, organizationSelect+` WHERE session_id = ?`, sessionID))
	if err != nil {
		return SessionOrganization{}, err
	}
	if err := tx.Commit(); err != nil {
		return SessionOrganization{}, err
	}
	return organization, nil
}

func (s *Store) EnsureSessionOrganization(ctx context.Context, sessionID string) (SessionOrganization, error) {
	if organization, err := s.GetSessionOrganization(ctx, sessionID); err == nil {
		return organization, nil
	} else if err != ErrNotFound {
		return SessionOrganization{}, err
	}
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO session_organization(session_id, created_at, activity_at, updated_at)
		VALUES(?, ?, ?, ?) ON CONFLICT(session_id) DO NOTHING
	`, sessionID, unixMillis(now), unixMillis(now), unixMillis(now)); err != nil {
		return SessionOrganization{}, err
	}
	return s.GetSessionOrganization(ctx, sessionID)
}

func (s *Store) RemoveSessionOrganization(ctx context.Context, sessionID string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM session_organization WHERE session_id = ?`, sessionID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetSessionOrganization(ctx context.Context, sessionID string) (SessionOrganization, error) {
	return scanOrganization(s.db.QueryRowContext(ctx, organizationSelect+` WHERE session_id = ?`, sessionID))
}

func (s *Store) ListSessionOrganizations(ctx context.Context) ([]SessionOrganization, error) {
	rows, err := s.db.QueryContext(ctx, organizationSelect+` ORDER BY updated_at DESC, session_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list session organization: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]SessionOrganization, 0)
	for rows.Next() {
		organization, err := scanOrganization(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, organization)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// PlaceholderSessionTitle is what older Desktop builds write when they create
// a session. Sent without the explicit flag, it stays replaceable.
const PlaceholderSessionTitle = "New session"

// SetSessionTitle stores an explicit title (a user rename, a channel topic,
// a fork or schedule name). Automatic naming never replaces it.
func (s *Store) SetSessionTitle(ctx context.Context, sessionID string, title string) (SessionOrganization, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 200 {
		return SessionOrganization{}, ErrInvalid
	}
	return s.updateOrganization(ctx, sessionID, `title = ?, auto_title = NULL, auto_title_stage = 2`, title)
}

// SetClientSessionTitle stores a title sent by a client that does not say
// whether it is a rename. Older Desktop builds send the placeholder at
// creation; that only fills an empty title and stays replaceable. Clients
// that mean a rename say so and use SetSessionTitle.
func (s *Store) SetClientSessionTitle(ctx context.Context, sessionID string, title string) (SessionOrganization, error) {
	if strings.TrimSpace(title) == PlaceholderSessionTitle {
		return s.setPlaceholderTitle(ctx, sessionID)
	}
	return s.SetSessionTitle(ctx, sessionID, title)
}

// setPlaceholderTitle only fills an empty title. A placeholder arriving after
// a rename or a generated title must not replace it.
func (s *Store) setPlaceholderTitle(ctx context.Context, sessionID string) (SessionOrganization, error) {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE session_organization
		SET title = ?, auto_title = ?, revision = revision + 1, updated_at = ?
		WHERE session_id = ? AND title IS NULL
	`, PlaceholderSessionTitle, PlaceholderSessionTitle, unixMillis(time.Now().UTC()), sessionID); err != nil {
		return SessionOrganization{}, fmt.Errorf("update session organization: %w", err)
	}
	return s.GetSessionOrganization(ctx, sessionID)
}

// autoTitleReplaceable is true while the title is still automatic: empty, the
// last generated one, or the Desktop placeholder (which an older daemon,
// restored after a failed update, writes without touching auto_title). IS
// compares NULL as a value, so an explicit title yields false, not NULL.
// It takes the placeholder as its one parameter.
const autoTitleReplaceable = `(title IS NULL OR title IS auto_title OR title = ?)`

// AutoTitleState reports how far automatic naming got. The title is still
// automatic (replaceable) while it is empty or equals the last generated one;
// anything else was set explicitly, by this or an older daemon.
type AutoTitleState struct {
	Stage       int
	Replaceable bool
}

func (s *Store) SessionAutoTitleState(ctx context.Context, sessionID string) (AutoTitleState, error) {
	var stage int
	var replaceable bool
	err := s.db.QueryRowContext(ctx, `
		SELECT auto_title_stage, `+autoTitleReplaceable+`
		FROM session_organization WHERE session_id = ?
	`, PlaceholderSessionTitle, sessionID).Scan(&stage, &replaceable)
	if err == sql.ErrNoRows {
		// No row yet: nothing named this session.
		return AutoTitleState{Replaceable: true}, nil
	}
	if err != nil {
		return AutoTitleState{}, err
	}
	return AutoTitleState{Stage: stage, Replaceable: replaceable}, nil
}

// SetAutoSessionTitle stores a generated title for stage 1 (first message) or
// 2 (first completed turn). It writes only while the current title is still
// automatic and this stage has not been reached, in one statement, so a
// concurrent rename always wins. It reports whether it wrote.
func (s *Store) SetAutoSessionTitle(ctx context.Context, sessionID string, title string, stage int) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 200 || stage < 1 || stage > 2 {
		return false, ErrInvalid
	}
	if _, err := s.EnsureSessionOrganization(ctx, sessionID); err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE session_organization
		SET title = ?, auto_title = ?, auto_title_stage = ?, revision = revision + 1, updated_at = ?
		WHERE session_id = ? AND auto_title_stage < ? AND `+autoTitleReplaceable+`
	`, title, title, stage, unixMillis(time.Now().UTC()), sessionID, stage, PlaceholderSessionTitle)
	if err != nil {
		return false, fmt.Errorf("set automatic session title: %w", err)
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// FinishAutoSessionTitle records that naming is done without a new title,
// for example when the first turn has no usable text.
func (s *Store) FinishAutoSessionTitle(ctx context.Context, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE session_organization SET auto_title_stage = 2 WHERE session_id = ? AND auto_title_stage < 2
	`, sessionID)
	return err
}

func (s *Store) SetSessionPinned(ctx context.Context, sessionID string, pinned bool) (SessionOrganization, error) {
	if err := s.SetNavigationPinned(ctx, NavigationItem{Kind: "session", ID: sessionID}, pinned); err != nil {
		return SessionOrganization{}, err
	}
	return s.GetSessionOrganization(ctx, sessionID)
}

func (s *Store) SetSessionPosition(ctx context.Context, sessionID string, position int64) (SessionOrganization, error) {
	organization, err := s.GetSessionOrganization(ctx, sessionID)
	if err != nil {
		return SessionOrganization{}, err
	}
	if organization.WorkspaceID == nil {
		return SessionOrganization{}, fmt.Errorf("%w: unassigned session has no workspace position", ErrConflict)
	}
	return s.updateOrganization(ctx, sessionID, `workspace_position = ?`, position)
}

func (s *Store) RecordSessionActivity(ctx context.Context, sessionID string, activityAt time.Time) (SessionOrganization, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SessionOrganization{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var position sql.NullInt64
	var previousActivity int64
	if err := tx.QueryRowContext(ctx, `
		SELECT workspace_position, activity_at FROM session_organization WHERE session_id = ?
	`, sessionID).Scan(&position, &previousActivity); err != nil {
		if err == sql.ErrNoRows {
			return SessionOrganization{}, ErrNotFound
		}
		return SessionOrganization{}, err
	}
	activityMillis := unixMillis(activityAt)
	if activityMillis <= previousActivity {
		if err := tx.Commit(); err != nil {
			return SessionOrganization{}, err
		}
		return s.GetSessionOrganization(ctx, sessionID)
	}
	if position.Valid {
		// Positions sort ascending, so deriving the active position from its
		// timestamp makes ordering independent of refresh/caller order.
		position.Int64 = -activityMillis
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE session_organization
		SET workspace_position = ?, revision = revision + 1,
			activity_at = ?, updated_at = MAX(updated_at, ?)
		WHERE session_id = ?
	`, nullableInt64(position), activityMillis, activityMillis, sessionID)
	if err != nil {
		return SessionOrganization{}, err
	}
	if count, err := result.RowsAffected(); err != nil {
		return SessionOrganization{}, err
	} else if count == 0 {
		return SessionOrganization{}, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return SessionOrganization{}, err
	}
	return s.GetSessionOrganization(ctx, sessionID)
}

func nullableInt64(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func (s *Store) SetSessionArchived(ctx context.Context, sessionID string, archived bool) (SessionOrganization, error) {
	if archived {
		now := unixMillis(time.Now().UTC())
		return s.updateOrganization(ctx, sessionID,
			`self_archived_at = ?, pinned_at = NULL, pinned_position = NULL`, now)
	}
	return s.updateOrganization(ctx, sessionID, `self_archived_at = NULL`)
}

func (s *Store) WorkspaceSessionIDs(ctx context.Context, workspaceID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT session_id FROM session_organization WHERE workspace_id = ? ORDER BY session_id
	`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func (s *Store) DeletedWorkspaceOwnsPath(ctx context.Context, path string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM workspaces WHERE status = 'deleted' AND root_path = ?
	`, path).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) updateOrganization(ctx context.Context, sessionID string, assignment string, args ...any) (SessionOrganization, error) {
	queryArgs := append(args, unixMillis(time.Now().UTC()), sessionID)
	result, err := s.db.ExecContext(ctx, `
		UPDATE session_organization SET `+assignment+`, revision = revision + 1, updated_at = ?
		WHERE session_id = ?
	`, queryArgs...)
	if err != nil {
		return SessionOrganization{}, fmt.Errorf("update session organization: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return SessionOrganization{}, err
	}
	if count == 0 {
		return SessionOrganization{}, ErrNotFound
	}
	return s.GetSessionOrganization(ctx, sessionID)
}

const organizationSelect = `
	SELECT session_id, project_id, workspace_id, title, pinned_at,
	       pinned_position, workspace_position, self_archived_at,
	       workspace_archived_at, revision, created_at, activity_at, updated_at, COALESCE(deleted_workspace_id,'')
	FROM session_organization`

func scanOrganization(row scanner) (SessionOrganization, error) {
	var organization SessionOrganization
	var projectID, workspaceID, title sql.NullString
	var pinnedAt, pinnedPosition, workspacePosition sql.NullInt64
	var selfArchivedAt, workspaceArchivedAt sql.NullInt64
	var createdAt, activityAt, updatedAt int64
	if err := row.Scan(&organization.SessionID, &projectID, &workspaceID, &title,
		&pinnedAt, &pinnedPosition, &workspacePosition, &selfArchivedAt,
		&workspaceArchivedAt, &organization.Revision, &createdAt, &activityAt, &updatedAt, &organization.DeletedWorkspaceID); err != nil {
		return SessionOrganization{}, scanError("session organization", err)
	}
	organization.ProjectID = nullStringPointer(projectID)
	organization.WorkspaceID = nullStringPointer(workspaceID)
	organization.Title = nullStringPointer(title)
	organization.PinnedAt = nullableTime(pinnedAt)
	organization.PinnedPosition = nullIntPointer(pinnedPosition)
	organization.WorkspacePosition = nullIntPointer(workspacePosition)
	organization.SelfArchivedAt = nullableTime(selfArchivedAt)
	organization.WorkspaceArchivedAt = nullableTime(workspaceArchivedAt)
	organization.CreatedAt = fromUnixMillis(createdAt)
	organization.ActivityAt = fromUnixMillis(activityAt)
	organization.UpdatedAt = fromUnixMillis(updatedAt)
	return organization, nil
}

func nullStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	result := value.String
	return &result
}

func nullIntPointer(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	result := value.Int64
	return &result
}
