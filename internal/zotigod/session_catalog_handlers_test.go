package zotigod

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"

	zotigosession "github.com/jayyao97/zotigo/core/session"
	zotigoworkspace "github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestWorkspaceDeleteHidesSessionsButPreservesHistoryProjection(t *testing.T) {
	for _, parent := range []string{"workspace", "project"} {
		t.Run(parent, func(t *testing.T) {
			handler, _, catalog, workspace := newCatalogSessionFixture(t)
			sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
			created := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
			if created.Code != http.StatusCreated {
				t.Fatalf("create = %d: %s", created.Code, created.Body.String())
			}
			var session Session
			decodeCatalogData(t, created, &session)
			if _, err := catalog.SetSessionPinned(t.Context(), session.ID, true); err != nil {
				t.Fatal(err)
			}
			path, title := "/workspaces/"+workspace.ID+"/delete", workspace.Title
			if parent == "project" {
				path, title = "/projects/"+workspace.ProjectID+"/delete", "Catalog"
			}
			deleted := requestCatalog(t, handler, http.MethodPost, path, `{"confirmation":`+quotedJSON(t, title)+`}`)
			if deleted.Code != http.StatusOK {
				t.Fatalf("delete = %d: %s", deleted.Code, deleted.Body.String())
			}
			var archived struct {
				Items []zotigoworkspace.ArchiveEntry `json:"items"`
			}
			decodeCatalogData(t, requestCatalog(t, handler, http.MethodGet, "/catalog/archives", ""), &archived)
			if len(archived.Items) != 1 || !archived.Items[0].Detached || archived.Items[0].ID != session.ID {
				t.Fatalf("deleted workspace history must be identifiable: %+v", archived)
			}
			for _, query := range []string{"", "?pinned=true", "?include_archived=true"} {
				response := requestCatalog(t, handler, http.MethodGet, "/catalog/sessions"+query, "")
				if response.Code != http.StatusOK {
					t.Fatalf("list = %d: %s", response.Code, response.Body.String())
				}
				var listed catalogSessionListResponse
				decodeCatalogData(t, response, &listed)
				if query != "?include_archived=true" {
					if len(listed.Sessions) != 0 {
						t.Fatalf("active list %s contains deleted workspace sessions: %+v", query, listed.Sessions)
					}
					continue
				}
				if len(listed.Sessions) != 1 || listed.Sessions[0].Availability != "archived" || listed.Sessions[0].Runtime == nil || listed.Sessions[0].Runtime.ID != session.ID {
					t.Fatalf("archived history missing: %+v", listed.Sessions)
				}
			}
		})
	}
}

func TestAssignedSessionOrganizationAndAvailability(t *testing.T) {
	handler, registry, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)

	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create assigned session status = %d: %s", create.Code, create.Body.String())
	}
	var session Session
	decodeCatalogData(t, create, &session)
	if session.WorkingDirectory != workspace.RootPath {
		t.Fatalf("session cwd = %q, want %q", session.WorkingDirectory, workspace.RootPath)
	}
	organization, err := catalog.GetSessionOrganization(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if organization.WorkspaceID == nil || *organization.WorkspaceID != workspace.ID {
		t.Fatalf("organization = %+v", organization)
	}
	organization, err = catalog.RecordSessionActivity(context.Background(), session.ID, time.Now().UTC().Add(time.Minute))
	if err != nil || organization.WorkspacePosition == nil || *organization.WorkspacePosition >= 0 {
		t.Fatalf("activity organization = %+v, err=%v", organization, err)
	}
	position := requestCatalog(t, handler, http.MethodPut, "/sessions/"+session.ID+"/position", fmt.Sprintf(`{"position":%d}`, *organization.WorkspacePosition+1))
	if position.Code != http.StatusOK {
		t.Fatalf("set signed position status = %d: %s", position.Code, position.Body.String())
	}

	conflict := requestCatalog(t, handler, http.MethodPost, "/sessions",
		`{"workspace_id":`+quotedJSON(t, workspace.ID)+`,"working_directory":`+quotedJSON(t, filepath.Dir(workspace.RootPath))+`}`)
	if conflict.Code != http.StatusBadRequest {
		t.Fatalf("conflicting cwd status = %d: %s", conflict.Code, conflict.Body.String())
	}

	title := requestCatalog(t, handler, http.MethodPut, "/sessions/"+session.ID+"/title", `{"title":"Catalog work"}`)
	if title.Code != http.StatusOK {
		t.Fatalf("set title status = %d: %s", title.Code, title.Body.String())
	}
	list := requestCatalog(t, handler, http.MethodGet, "/catalog/sessions?workspace_id="+workspace.ID, "")
	if list.Code != http.StatusOK {
		t.Fatalf("catalog session list status = %d: %s", list.Code, list.Body.String())
	}
	var listed struct {
		Sessions []sessionProjection `json:"sessions"`
	}
	decodeCatalogData(t, list, &listed)
	if len(listed.Sessions) != 1 || listed.Sessions[0].Availability != "ready" || listed.Sessions[0].Organization.Title == nil || *listed.Sessions[0].Organization.Title != "Catalog work" {
		t.Fatalf("catalog sessions = %+v", listed.Sessions)
	}
	// An older Desktop's creation placeholder never replaces a title; a rename
	// that says it is one does, even to the same text.
	titleOf := func(body string) string {
		t.Helper()
		rec := requestCatalog(t, handler, http.MethodPut, "/sessions/"+session.ID+"/title", body)
		var projection sessionProjection
		decodeCatalogData(t, rec, &projection)
		if rec.Code != http.StatusOK || projection.Organization == nil || projection.Organization.Title == nil {
			t.Fatalf("set title %s: %d %s", body, rec.Code, rec.Body.String())
		}
		return *projection.Organization.Title
	}
	if got := titleOf(`{"title":"New session"}`); got != "Catalog work" {
		t.Fatalf("placeholder replaced the title: %q", got)
	}
	if got := titleOf(`{"title":"New session","explicit":true}`); got != "New session" {
		t.Fatalf("explicit rename = %q", got)
	}
	// A client suggestion meant for an older daemon is not stored: this daemon
	// names sessions, and storing it would make it explicit for good.
	if got := titleOf(`{"title":"Client suggestion","suggested":true}`); got != "New session" {
		t.Fatalf("a client suggestion was stored: %q", got)
	}
	if state, err := catalog.SessionAutoTitleState(context.Background(), session.ID); err != nil || state.Stage != 2 {
		t.Fatalf("state after a suggestion = %+v %v", state, err)
	}
	for _, path := range []string{
		"/catalog/sessions/" + session.ID + "/",
		"/projects/" + workspace.ProjectID + "/",
		"/workspaces/" + workspace.ID + "/",
	} {
		response := requestCatalog(t, handler, http.MethodGet, path, "")
		if response.Code != http.StatusOK {
			t.Fatalf("trailing-slash route %q status = %d: %s", path, response.Code, response.Body.String())
		}
	}

	if _, err := registry.Start(session.ID); err != nil {
		t.Fatal(err)
	}
	archiveBlocked := requestCatalog(t, handler, http.MethodPost, "/workspaces/"+workspace.ID+"/archive", "")
	if archiveBlocked.Code != http.StatusConflict {
		t.Fatalf("active workspace archive status = %d: %s", archiveBlocked.Code, archiveBlocked.Body.String())
	}
	projectArchiveBlocked := requestCatalog(t, handler, http.MethodPost, "/projects/"+workspace.ProjectID+"/archive", "")
	if projectArchiveBlocked.Code != http.StatusConflict {
		t.Fatalf("active project archive status = %d: %s", projectArchiveBlocked.Code, projectArchiveBlocked.Body.String())
	}
}

func TestIdleRunningSessionCanBeArchivedAndRestarted(t *testing.T) {
	handler, registry, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	var session Session
	decodeCatalogData(t, create, &session)
	if _, err := registry.Start(session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.MarkRunning(session.ID); err != nil {
		t.Fatal(err)
	}

	archive := requestCatalog(t, handler, http.MethodPost, "/sessions/"+session.ID+"/archive", "")
	if archive.Code != http.StatusOK {
		t.Fatalf("idle session archive status = %d: %s", archive.Code, archive.Body.String())
	}
	if runtime, _ := registry.Get(session.ID); runtime.State != SessionStateCreated {
		t.Fatalf("released session state = %q, want %q", runtime.State, SessionStateCreated)
	}
	organization, err := catalog.GetSessionOrganization(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if organization.SelfArchivedAt == nil {
		t.Fatal("session was not archived")
	}

	unarchive := requestCatalog(t, handler, http.MethodPost, "/sessions/"+session.ID+"/unarchive", "")
	if unarchive.Code != http.StatusOK {
		t.Fatalf("session unarchive status = %d: %s", unarchive.Code, unarchive.Body.String())
	}
	if _, err := registry.Start(session.ID); err != nil {
		t.Fatalf("restart unarchived session: %v", err)
	}
}

func TestMessageAppendSerializesWithSessionArchive(t *testing.T) {
	source := &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}
	workers := newWorkerRegistry()
	handler, registry, _, workspace := newCatalogSessionFixtureWithRuntime(t, newSessionOperationLocks(), source, workers)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	var session Session
	decodeCatalogData(t, create, &session)
	if _, err := registry.Start(session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.MarkRunning(session.ID); err != nil {
		t.Fatal(err)
	}
	connection := newWorkerConnection(session.ID, "generation-1", nil, workers)
	workers.workers[session.ID] = connection
	serveTestWorkerConnectionInputs(connection, source, session.ID)
	appendStarted := make(chan struct{})
	releaseAppend := make(chan struct{})
	source.AppendHook = func(sessionID string, item zotigosession.DisplayItem) {
		if sessionID == session.ID && item.Command != nil && item.Command.Type == wire.CommandMessage {
			close(appendStarted)
			<-releaseAppend
		}
	}

	messageDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		messageDone <- requestCatalog(t, handler, http.MethodPost, "/sessions/"+session.ID+"/messages", `{"text":"pending"}`)
	}()
	<-appendStarted
	archiveDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		archiveDone <- requestCatalog(t, handler, http.MethodPost, "/sessions/"+session.ID+"/archive", "")
	}()
	select {
	case archive := <-archiveDone:
		close(releaseAppend)
		t.Fatalf("archive bypassed message append lock: %d: %s", archive.Code, archive.Body.String())
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseAppend)
	message := <-messageDone
	if message.Code != http.StatusCreated {
		t.Fatalf("message status = %d: %s", message.Code, message.Body.String())
	}
	archive := <-archiveDone
	if archive.Code != http.StatusConflict {
		t.Fatalf("pending-message archive status = %d: %s", archive.Code, archive.Body.String())
	}
}

func TestIdleSessionArchiveFailurePreservesRunningState(t *testing.T) {
	handler, registry, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	var session Session
	decodeCatalogData(t, create, &session)
	if _, err := registry.Start(session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.MarkRunning(session.ID); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Close(); err != nil {
		t.Fatal(err)
	}

	archive := requestCatalog(t, handler, http.MethodPost, "/sessions/"+session.ID+"/archive", "")
	if archive.Code != http.StatusInternalServerError {
		t.Fatalf("archive status = %d, want %d: %s", archive.Code, http.StatusInternalServerError, archive.Body.String())
	}
	if runtime, _ := registry.Get(session.ID); runtime.State != SessionStateRunning {
		t.Fatalf("failed archive changed session state to %q", runtime.State)
	}
}

func TestDetachedWorkerCannotUnregisterReplacement(t *testing.T) {
	workers := newWorkerRegistry()
	old := newWorkerConnection("session-1", "old", nil, workers)
	workers.workers[old.sessionID] = old

	detached := workers.Detach(old.sessionID)
	if detached != old || !old.closing {
		t.Fatalf("detached worker = %#v, old closing = %v", detached, old.closing)
	}
	replacement := newWorkerConnection(old.sessionID, "replacement", nil, workers)
	workers.workers[old.sessionID] = replacement
	workers.unregister(old.sessionID, old)
	if got := workers.workers[old.sessionID]; got != replacement {
		t.Fatalf("old worker unregister removed replacement: %#v", got)
	}
}

func TestAssignedSessionCreationUsesWorkspaceLifecycleLock(t *testing.T) {
	workspaceOps := newSessionOperationLocks()
	handler, _, _, workspace := newCatalogSessionFixtureWithWorkspaceOps(t, workspaceOps)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	unlock := workspaceOps.lock(workspace.ID)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	}()
	select {
	case response := <-done:
		unlock()
		t.Fatalf("assigned creation bypassed workspace lock: %d", response.Code)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	response := <-done
	if response.Code != http.StatusCreated {
		t.Fatalf("assigned creation status = %d: %s", response.Code, response.Body.String())
	}
}

func TestAssignedSessionCreationUsesProjectLifecycleLock(t *testing.T) {
	workspaceOps := newSessionOperationLocks()
	handler, _, _, workspace := newCatalogSessionFixtureWithWorkspaceOps(t, workspaceOps)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	unlock := workspaceOps.lock(projectOperationLockKey(workspace.ProjectID))
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	}()
	select {
	case response := <-done:
		unlock()
		t.Fatalf("assigned creation bypassed project lock: %d", response.Code)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	response := <-done
	if response.Code != http.StatusCreated {
		t.Fatalf("assigned creation status = %d: %s", response.Code, response.Body.String())
	}
}

func TestArchivedWorkspaceBlocksSessionActivation(t *testing.T) {
	handler, _, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	var session Session
	decodeCatalogData(t, create, &session)

	if _, err := catalog.ArchiveWorkspace(context.Background(), workspace.ID); err != nil {
		t.Fatal(err)
	}
	start := requestCatalog(t, handler, http.MethodPost, "/sessions/"+session.ID+"/start", "")
	if start.Code != http.StatusConflict {
		t.Fatalf("archived session start status = %d: %s", start.Code, start.Body.String())
	}
}

func TestProjectDeletePreservesRuntimeSessionAndArchivesOrganization(t *testing.T) {
	handler, registry, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create assigned session status = %d: %s", create.Code, create.Body.String())
	}
	var session Session
	decodeCatalogData(t, create, &session)
	deleted := requestCatalog(t, handler, http.MethodPost, "/projects/"+workspace.ProjectID+"/delete", `{"confirmation":"Catalog"}`)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete project status = %d: %s", deleted.Code, deleted.Body.String())
	}
	if _, ok := registry.Get(session.ID); !ok {
		t.Fatal("runtime session was removed")
	}
	organization, err := catalog.GetSessionOrganization(context.Background(), session.ID)
	if err != nil || organization.SelfArchivedAt == nil {
		t.Fatalf("session organization = %+v, err=%v", organization, err)
	}
}

func newCatalogSessionFixture(t *testing.T) (http.Handler, *sessionRegistry, *zotigoworkspace.Store, zotigoworkspace.Workspace) {
	return newCatalogSessionFixtureWithWorkspaceOps(t, newSessionOperationLocks())
}

func newCatalogSessionFixtureWithWorkspaceOps(t *testing.T, workspaceOps *sessionOperationLocks) (http.Handler, *sessionRegistry, *zotigoworkspace.Store, zotigoworkspace.Workspace) {
	return newCatalogSessionFixtureWithRuntime(t, workspaceOps, nil, nil)
}

func newCatalogSessionFixtureWithRuntime(t *testing.T, workspaceOps *sessionOperationLocks, items sessionlog.ItemSource, workers *workerRegistry) (http.Handler, *sessionRegistry, *zotigoworkspace.Store, zotigoworkspace.Workspace) {
	t.Helper()
	root := newTestStoreRoot(t)
	store, err := zotigosession.NewFileStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	catalog, err := zotigoworkspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })
	project, err := catalog.CreateProject(context.Background(), "Catalog")
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := catalog.CreateWorkspacePlan(context.Background(), project.ID, "Workspace", nil)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err = catalog.ProvisionWorkspace(context.Background(), workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	registry := newSessionRegistry()
	if items == nil {
		items = sessionlog.StoredItemSource{Store: store}
	}
	handler := newHandler(registry, items, handlerOptions{store: store, catalog: catalog, workspaceOps: workspaceOps, workers: workers})
	return handler, registry, catalog, workspace
}

func TestCreateSessionStartsAtFrontWithoutClientReorder(t *testing.T) {
	handler, _, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	var previousID string
	var previousPosition int64
	for i := 0; i < 3; i++ {
		response := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`)
		if response.Code != http.StatusCreated {
			t.Fatalf("create = %d: %s", response.Code, response.Body.String())
		}
		var session struct {
			Session
			WorkspacePosition *int64 `json:"workspace_position"`
		}
		decodeCatalogData(t, response, &session)
		org, err := catalog.GetSessionOrganization(t.Context(), session.ID)
		if err != nil {
			t.Fatal(err)
		}
		if org.WorkspacePosition == nil || session.WorkspacePosition == nil || *org.WorkspacePosition != *session.WorkspacePosition {
			t.Fatal("missing or inconsistent creation position")
		}
		if i > 0 {
			if *org.WorkspacePosition >= previousPosition {
				t.Fatalf("new position %d is not before %d", *org.WorkspacePosition, previousPosition)
			}
			previous, err := catalog.GetSessionOrganization(t.Context(), previousID)
			if err != nil {
				t.Fatal(err)
			}
			if *previous.WorkspacePosition != previousPosition {
				t.Fatal("creation changed existing position")
			}
		}
		// Include manually positioned sessions ahead of the clock-derived position.
		previousPosition = *org.WorkspacePosition - 1000000
		if _, err := catalog.SetSessionPosition(t.Context(), session.ID, previousPosition); err != nil {
			t.Fatal(err)
		}
		previousID = session.ID
	}
}

// A suggestion this daemon ignores changes nothing, not even by creating an
// organization row (which would stamp the session's activity time).
func TestIgnoredSuggestedTitleWritesNothing(t *testing.T) {
	handler, _, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	outside := t.TempDir()
	sessionlogtest.WriteProfileConfig(t, outside)
	create := requestCatalog(t, handler, http.MethodPost, "/sessions", `{"working_directory":`+quotedJSON(t, outside)+`}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", create.Code, create.Body.String())
	}
	var session Session
	decodeCatalogData(t, create, &session)
	if _, err := catalog.GetSessionOrganization(context.Background(), session.ID); !errors.Is(err, zotigoworkspace.ErrNotFound) {
		t.Fatalf("a directory session starts without an organization row: %v", err)
	}
	rec := requestCatalog(t, handler, http.MethodPut, "/sessions/"+session.ID+"/title", `{"title":"Client suggestion","suggested":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("suggested: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := catalog.GetSessionOrganization(context.Background(), session.ID); !errors.Is(err, zotigoworkspace.ErrNotFound) {
		t.Fatalf("an ignored suggestion created an organization row: %v", err)
	}
}

type cancelAfterPutStore struct {
	zotigosession.Store
	cancel context.CancelFunc
	id     string
}

func (s *cancelAfterPutStore) Put(ctx context.Context, session *zotigosession.Session) error {
	if err := s.Store.Put(ctx, session); err != nil {
		return err
	}
	s.id = session.ID
	s.cancel()
	return nil
}

func TestCanceledWorkspaceAssignmentCleansUpPersistedSession(t *testing.T) {
	_, _, catalog, workspace := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, workspace.RootPath)
	store, err := zotigosession.NewFileStore(catalog.RootDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrapped := &cancelAfterPutStore{Store: store, cancel: cancel}
	h := newHandler(newSessionRegistry(), sessionlog.StoredItemSource{Store: store}, handlerOptions{store: wrapped, catalog: catalog})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sessions", strings.NewReader(`{"workspace_id":`+quotedJSON(t, workspace.ID)+`}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if wrapped.id == "" || rec.Code < 400 {
		t.Fatalf("assignment not interrupted: %d %s", rec.Code, rec.Body.String())
	}
	rows, err := store.List(t.Context(), zotigosession.ListFilter{})
	if err != nil || len(rows) != 0 {
		t.Fatalf("remaining sessions = %d: %v", len(rows), err)
	}
}
