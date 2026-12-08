package workspace

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestMigratesV5SessionActivityTimestamp(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE schema_meta (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), version INTEGER NOT NULL CHECK(version > 0))`,
		`INSERT INTO schema_meta(singleton, version) VALUES(1, 5)`,
		`CREATE TABLE session_organization (
			session_id TEXT PRIMARY KEY, project_id TEXT, workspace_id TEXT, title TEXT,
			pinned_at INTEGER, pinned_position INTEGER, workspace_position INTEGER,
			self_archived_at INTEGER, workspace_archived_at INTEGER,
			revision INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		)`,
		`INSERT INTO session_organization(session_id, created_at, updated_at) VALUES('session-v5', 1000, 2000)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	organization, err := store.GetSessionOrganization(context.Background(), "session-v5")
	if err != nil {
		t.Fatal(err)
	}
	if got := unixMillis(organization.ActivityAt); got != 2000 {
		t.Fatalf("activity timestamp = %d, want 2000", got)
	}
}

func TestSessionOrganizationLifecycle(t *testing.T) {
	t.Parallel()
	store, workspace, _ := createGitWorkspaceFixture(t)
	ctx := context.Background()

	organization, err := store.AssignSession(ctx, "session-1", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if organization.ProjectID == nil || *organization.ProjectID != workspace.ProjectID || organization.WorkspacePosition == nil {
		t.Fatalf("organization = %+v", organization)
	}
	if _, err := store.AssignSession(ctx, "session-1", workspace.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate assignment error = %v, want conflict", err)
	}

	organization, err = store.SetSessionTitle(ctx, "session-1", "Investigation")
	if err != nil {
		t.Fatal(err)
	}
	organization, err = store.SetSessionPinned(ctx, "session-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if organization.Title == nil || *organization.Title != "Investigation" || organization.PinnedAt == nil || organization.Revision != 3 {
		t.Fatalf("updated organization = %+v", organization)
	}
	organization, err = store.SetSessionPosition(ctx, "session-1", 500)
	if err != nil || organization.WorkspacePosition == nil || *organization.WorkspacePosition != 500 {
		t.Fatalf("positioned organization = %+v, err=%v", organization, err)
	}
	organization, err = store.SetSessionPosition(ctx, "session-1", -500)
	if err != nil || organization.WorkspacePosition == nil || *organization.WorkspacePosition != -500 {
		t.Fatalf("negative positioned organization = %+v, err=%v", organization, err)
	}

	if _, err := store.ArchiveWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	organization, err = store.GetSessionOrganization(ctx, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if !organization.EffectiveArchived() || organization.WorkspaceArchivedAt == nil || organization.PinnedAt != nil {
		t.Fatalf("workspace-archived organization = %+v", organization)
	}
	if _, err := store.SetSessionPinned(ctx, "session-1", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("pin archived session error = %v, want conflict", err)
	}

	if _, err := store.UnarchiveWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	organization, err = store.SetSessionArchived(ctx, "session-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if !organization.EffectiveArchived() || organization.SelfArchivedAt == nil || organization.WorkspaceArchivedAt != nil {
		t.Fatalf("self-archived organization = %+v", organization)
	}
}

func TestRecordSessionActivityMovesWorkspaceSessionToFront(t *testing.T) {
	t.Parallel()
	store, workspace, _ := createGitWorkspaceFixture(t)
	ctx := context.Background()
	first, err := store.AssignSession(ctx, "session-1", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.AssignSession(ctx, "session-2", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.WorkspacePosition == nil || second.WorkspacePosition == nil || *second.WorkspacePosition >= *first.WorkspacePosition {
		t.Fatalf("initial positions = first:%v second:%v", first.WorkspacePosition, second.WorkspacePosition)
	}

	activityAt := time.Now().UTC().Add(time.Minute)
	second, err = store.RecordSessionActivity(ctx, "session-2", activityAt)
	if err != nil {
		t.Fatal(err)
	}
	if second.WorkspacePosition == nil || *second.WorkspacePosition >= *first.WorkspacePosition {
		t.Fatalf("active session position = %v, first = %v", second.WorkspacePosition, first.WorkspacePosition)
	}
	if !second.UpdatedAt.Equal(activityAt.Truncate(time.Millisecond)) {
		t.Fatalf("activity timestamp = %s, want %s", second.UpdatedAt, activityAt)
	}

	first, err = store.RecordSessionActivity(ctx, "session-1", activityAt.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if first.WorkspacePosition == nil || *first.WorkspacePosition >= *second.WorkspacePosition {
		t.Fatalf("next active session position = %v, previous = %v", first.WorkspacePosition, second.WorkspacePosition)
	}
}

func TestRecordSessionActivityIgnoresStaleActivity(t *testing.T) {
	t.Parallel()
	store, workspace, _ := createGitWorkspaceFixture(t)
	ctx := context.Background()
	first, err := store.AssignSession(ctx, "session-1", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.AssignSession(ctx, "session-2", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	newActivity := time.Now().UTC().Add(time.Minute)
	first, err = store.RecordSessionActivity(ctx, "session-1", newActivity)
	if err != nil {
		t.Fatal(err)
	}
	beforePosition := *first.WorkspacePosition
	beforeRevision := first.Revision
	first, err = store.RecordSessionActivity(ctx, "session-1", newActivity.Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if *first.WorkspacePosition != beforePosition || first.Revision != beforeRevision {
		t.Fatalf("stale activity changed organization: %+v", first)
	}
	if second.WorkspacePosition == nil || *first.WorkspacePosition >= *second.WorkspacePosition {
		t.Fatalf("positions = first:%v second:%v", first.WorkspacePosition, second.WorkspacePosition)
	}
}

func TestRecordSessionActivityOrderDoesNotDependOnCallOrder(t *testing.T) {
	t.Parallel()
	store, workspace, _ := createGitWorkspaceFixture(t)
	ctx := context.Background()
	if _, err := store.AssignSession(ctx, "session-newer", workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignSession(ctx, "session-older", workspace.ID); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(time.Minute)
	newer, err := store.RecordSessionActivity(ctx, "session-newer", base.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	older, err := store.RecordSessionActivity(ctx, "session-older", base)
	if err != nil {
		t.Fatal(err)
	}
	if newer.WorkspacePosition == nil || older.WorkspacePosition == nil || *newer.WorkspacePosition >= *older.WorkspacePosition {
		t.Fatalf("positions = newer:%v older:%v", newer.WorkspacePosition, older.WorkspacePosition)
	}
}

func TestDeleteWorkspaceArchivesOrganizationAndKeepsPathTombstone(t *testing.T) {
	t.Parallel()
	store, workspace, _ := createGitWorkspaceFixture(t)
	ctx := context.Background()
	if _, err := store.AssignSession(ctx, "session-1", workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSessionPinned(ctx, "session-1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSessionTitle(ctx, "session-1", "Keep my title"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignSession(ctx, "already-archived", workspace.ID); err != nil {
		t.Fatal(err)
	}
	archived, err := store.SetSessionArchived(ctx, "already-archived", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureSessionOrganization(ctx, "unrelated"); err != nil {
		t.Fatal(err)
	}
	impact, err := store.PreviewDelete(ctx, workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(impact.SessionIDs) != 2 {
		t.Fatalf("delete impact sessions = %v", impact.SessionIDs)
	}
	if err := store.DeleteWorkspace(ctx, workspace.ID, "wrong"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("incorrect confirmation = %v", err)
	}
	before, err := store.GetSessionOrganization(ctx, "session-1")
	if err != nil || before.SelfArchivedAt != nil || before.PinnedAt == nil {
		t.Fatalf("failed delete modified session: %+v, err=%v", before, err)
	}
	if err := store.DeleteWorkspace(ctx, workspace.ID, workspace.Title); err != nil {
		t.Fatal(err)
	}
	organization, err := store.EnsureSessionOrganization(ctx, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if organization.SelfArchivedAt == nil || organization.PinnedAt != nil || organization.WorkspaceID != nil || organization.ProjectID != nil || organization.Title == nil || *organization.Title != "Keep my title" {
		t.Fatalf("organization after delete = %+v", organization)
	}
	if organization.PinnedPosition != nil || organization.WorkspacePosition != nil || organization.WorkspaceArchivedAt != nil || organization.Revision != before.Revision+1 || !organization.CreatedAt.Equal(before.CreatedAt) {
		t.Fatalf("organization metadata after delete = %+v", organization)
	}
	retained, err := store.GetSessionOrganization(ctx, "already-archived")
	if err != nil || retained.SelfArchivedAt == nil || !retained.SelfArchivedAt.Equal(*archived.SelfArchivedAt) {
		t.Fatalf("archive timestamp changed: %+v, err=%v", retained, err)
	}
	unrelated, err := store.GetSessionOrganization(ctx, "unrelated")
	if err != nil || unrelated.SelfArchivedAt != nil {
		t.Fatalf("unrelated session modified: %+v, err=%v", unrelated, err)
	}
	owned, err := store.DeletedWorkspaceOwnsPath(ctx, workspace.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if !owned {
		t.Fatal("deleted workspace path tombstone is missing")
	}
}

func TestAssignSessionRejectsPositionOverflow(t *testing.T) {
	t.Parallel()
	store, workspace, _ := createGitWorkspaceFixture(t)
	ctx := t.Context()
	if _, err := store.AssignSession(ctx, "first", workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSessionPosition(ctx, "first", math.MinInt64); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignSession(ctx, "next", workspace.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("assign = %v, want conflict", err)
	}
	if _, err := store.GetSessionOrganization(ctx, "next"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unexpected partial assignment: %v", err)
	}
}

func TestAutomaticTitleNeverReplacesAnExplicitOne(t *testing.T) {
	ctx := context.Background()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const id = "session-auto"
	if state, err := store.SessionAutoTitleState(ctx, id); err != nil || !state.Replaceable || state.Stage != 0 {
		t.Fatalf("unnamed session state = %+v %v", state, err)
	}
	// First message, then the first completed turn, each name it once.
	for _, step := range []struct {
		stage int
		title string
	}{{1, "Fix the build"}, {2, "Fix the iOS release build"}} {
		if wrote, err := store.SetAutoSessionTitle(ctx, id, step.title, step.stage); err != nil || !wrote {
			t.Fatalf("stage %d: wrote=%v %v", step.stage, wrote, err)
		}
	}
	if wrote, _ := store.SetAutoSessionTitle(ctx, id, "Again", 2); wrote {
		t.Fatal("a stage must not run twice")
	}
	organization, _ := store.GetSessionOrganization(ctx, id)
	if organization.Title == nil || *organization.Title != "Fix the iOS release build" {
		t.Fatalf("title = %v", organization.Title)
	}

	// A rename between the two stages wins over the second one.
	const renamed = "session-renamed"
	if wrote, err := store.SetAutoSessionTitle(ctx, renamed, "Draft", 1); err != nil || !wrote {
		t.Fatalf("stage 1: %v %v", wrote, err)
	}
	if _, err := store.SetSessionTitle(ctx, renamed, "Mine"); err != nil {
		t.Fatal(err)
	}
	if wrote, _ := store.SetAutoSessionTitle(ctx, renamed, "Generated", 2); wrote {
		t.Fatal("an automatic title replaced a rename")
	}
	if state, err := store.SessionAutoTitleState(ctx, renamed); err != nil || state.Replaceable || state.Stage != 2 {
		t.Fatalf("a renamed session: %+v %v", state, err)
	}

	// An older daemon writes only the title; it is explicit from then on.
	const older = "session-older"
	if _, err := store.SetAutoSessionTitle(ctx, older, "Draft", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE session_organization SET title='Renamed by old daemon' WHERE session_id=?`, older); err != nil {
		t.Fatal(err)
	}
	if wrote, _ := store.SetAutoSessionTitle(ctx, older, "Generated", 2); wrote {
		t.Fatal("an automatic title replaced an older daemon's rename")
	}

	// Desktop's creation placeholder only fills an empty title.
	for name, before := range map[string]func(id string) error{
		"after a rename": func(id string) error {
			_, err := store.SetSessionTitle(ctx, id, "Mine")
			return err
		},
		"after the final title": func(id string) error {
			_, err := store.SetAutoSessionTitle(ctx, id, "Generated", 2)
			return err
		},
	} {
		id := "placeholder-" + name
		if _, err := store.EnsureSessionOrganization(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := before(id); err != nil {
			t.Fatal(err)
		}
		previous, _ := store.GetSessionOrganization(ctx, id)
		if _, err := store.SetClientSessionTitle(ctx, id, PlaceholderSessionTitle); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.GetSessionOrganization(ctx, id); *got.Title != *previous.Title {
			t.Fatalf("%s: a late placeholder replaced %q with %q", name, *previous.Title, *got.Title)
		}
	}
	const placeholder = "placeholder-first"
	if _, err := store.EnsureSessionOrganization(ctx, placeholder); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetClientSessionTitle(ctx, placeholder, PlaceholderSessionTitle); err != nil {
		t.Fatal(err)
	}
	if wrote, err := store.SetAutoSessionTitle(ctx, placeholder, "Draft", 1); err != nil || !wrote {
		t.Fatalf("the placeholder blocked naming: %v %v", wrote, err)
	}
	// A user who names a session "New session" on purpose gets exactly that.
	const chosen = "placeholder-chosen"
	if _, err := store.SetAutoSessionTitle(ctx, chosen, "Draft", 1); err != nil {
		t.Fatal(err)
	}
	if got, err := store.SetSessionTitle(ctx, chosen, PlaceholderSessionTitle); err != nil || *got.Title != PlaceholderSessionTitle {
		t.Fatalf("explicit rename: %v %v", got.Title, err)
	}
	if wrote, _ := store.SetAutoSessionTitle(ctx, chosen, "Generated", 2); wrote {
		t.Fatal("an explicit rename to the placeholder text was replaced")
	}
	// An older daemon (restored after a failed update) writes the placeholder
	// as a plain title; it still does not count as chosen.
	const restored = "placeholder-older-daemon"
	if _, err := store.EnsureSessionOrganization(ctx, restored); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE session_organization SET title=? WHERE session_id=?`, PlaceholderSessionTitle, restored); err != nil {
		t.Fatal(err)
	}
	if state, err := store.SessionAutoTitleState(ctx, restored); err != nil || !state.Replaceable {
		t.Fatalf("older placeholder: %+v %v", state, err)
	}
	if wrote, err := store.SetAutoSessionTitle(ctx, restored, "Draft", 1); err != nil || !wrote {
		t.Fatalf("an older placeholder blocked naming: %v %v", wrote, err)
	}

	// Naming can also end without a title.
	const silent = "session-silent"
	if _, err := store.EnsureSessionOrganization(ctx, silent); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishAutoSessionTitle(ctx, silent); err != nil {
		t.Fatal(err)
	}
	if wrote, _ := store.SetAutoSessionTitle(ctx, silent, "Late", 2); wrote {
		t.Fatal("a finished session was named again")
	}
}
