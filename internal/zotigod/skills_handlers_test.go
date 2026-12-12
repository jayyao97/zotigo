package zotigod

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"

	zotigosession "github.com/jayyao97/zotigo/core/session"
)

func TestSkillsAPIListsUserAndSessionWorkspaceSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeDaemonTestSkill(t, filepath.Join(home, ".agents", "skills"), "shared", "user version", "user instructions")
	writeDaemonTestSkill(t, filepath.Join(home, ".agents", "skills"), "user-only", "user only", "user instructions")
	workspace := t.TempDir()
	writeDaemonTestSkill(t, filepath.Join(workspace, ".agents", "skills"), "shared", "workspace version", "workspace instructions")
	invalidDir := filepath.Join(workspace, ".agents", "skills", "invalid")
	if err := os.MkdirAll(invalidDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(invalidDir, "SKILL.md"), []byte("invalid"), 0644); err != nil {
		t.Fatal(err)
	}

	handler := newHandler(newSessionRegistry(), &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}})
	withoutSession := httptest.NewRecorder()
	handler.ServeHTTP(withoutSession, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if withoutSession.Code != http.StatusOK {
		t.Fatalf("GET /skills = %d: %s", withoutSession.Code, withoutSession.Body.String())
	}
	var userResult skillsResponse
	if err := decodeAPIData(t, withoutSession.Body.Bytes(), &userResult); err != nil {
		t.Fatal(err)
	}
	if skill := findPublicSkill(userResult.Skills, "user-only"); skill == nil || skill.Scope != "user" {
		t.Fatalf("user skills = %#v", userResult.Skills)
	}
	if skill := findPublicSkill(userResult.Skills, "shared"); skill == nil || skill.Description != "user version" {
		t.Fatalf("shared user skill = %#v", skill)
	}
	writeDaemonTestSkill(t, filepath.Join(home, ".agents", "skills"), "late", "late", "late instructions")
	cached := httptest.NewRecorder()
	handler.ServeHTTP(cached, httptest.NewRequest(http.MethodGet, "/skills?force_reload=false", nil))
	var cachedResult skillsResponse
	if err := decodeAPIData(t, cached.Body.Bytes(), &cachedResult); err != nil {
		t.Fatal(err)
	}
	if findPublicSkill(cachedResult.Skills, "late") != nil {
		t.Fatal("cached skills unexpectedly rescanned the filesystem")
	}
	reloaded := httptest.NewRecorder()
	handler.ServeHTTP(reloaded, httptest.NewRequest(http.MethodGet, "/skills?force_reload=true", nil))
	var reloadedResult skillsResponse
	if err := decodeAPIData(t, reloaded.Body.Bytes(), &reloadedResult); err != nil {
		t.Fatal(err)
	}
	if findPublicSkill(reloadedResult.Skills, "late") == nil {
		t.Fatal("force_reload did not rescan the filesystem")
	}

	session := createSessionWithWorkingDirectory(t, handler, workspace)
	withSession := httptest.NewRecorder()
	path := "/skills?session_id=" + session.ID + "&force_reload=true"
	handler.ServeHTTP(withSession, httptest.NewRequest(http.MethodGet, path, nil))
	if withSession.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, withSession.Code, withSession.Body.String())
	}
	var workspaceResult skillsResponse
	if err := decodeAPIData(t, withSession.Body.Bytes(), &workspaceResult); err != nil {
		t.Fatal(err)
	}
	shared := findPublicSkill(workspaceResult.Skills, "shared")
	if shared == nil || shared.Scope != "workspace" || shared.Description != "workspace version" {
		t.Fatalf("workspace override = %#v", shared)
	}
	if len(workspaceResult.Diagnostics) < 2 {
		t.Fatalf("diagnostics = %#v", workspaceResult.Diagnostics)
	}
	if strings.Contains(withSession.Body.String(), home) || strings.Contains(withSession.Body.String(), workspace) {
		t.Fatalf("skills response leaked an absolute path: %s", withSession.Body.String())
	}
}

func TestSkillsAPIMovedSkillIsRefreshedByDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workspace := t.TempDir()
	file := writeDaemonTestSkill(t, filepath.Join(home, ".agents", "skills"), "moved", "test skill", "instructions")
	handler := newHandler(newSessionRegistry(), &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}})
	session := createSessionWithWorkingDirectory(t, handler, workspace)
	path := "/skills?session_id=" + session.ID
	checkScope := func(url, want string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, url, nil))
		var result skillsResponse
		if err := decodeAPIData(t, response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		var got string
		if skill := findPublicSkill(result.Skills, "moved"); skill != nil {
			got = skill.Scope
		}
		if got != want {
			t.Errorf("%s: moved skill scope = %q, want %q", url, got, want)
		}
	}
	checkScope("/skills", "user")
	checkScope(path, "user")
	dest := filepath.Join(workspace, ".agents", "skills")
	if err := os.MkdirAll(dest, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Dir(file), filepath.Join(dest, "moved")); err != nil {
		t.Fatal(err)
	}
	checkScope("/skills", "")
	checkScope(path, "workspace")
}

func TestSessionMessageValidatesAndPersistsSelectedSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workspace := t.TempDir()
	writeDaemonTestSkill(t, filepath.Join(workspace, ".agents", "skills"), "review-taste", "review", "review carefully")
	source := &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}
	handler := newHandler(newSessionRegistry(), source)
	server := httptest.NewServer(handler)
	defer server.Close()
	session := createSessionWithWorkingDirectory(t, handler, workspace)
	startSession(t, handler, session.ID)
	worker := dialWorker(t, server, session.ID)
	defer worker.Close()
	requests := serveTestWorkerInputs(t, worker, source, session.ID)

	recorder := httptest.NewRecorder()
	body := `{"text":"review this","skills":["review-taste","review-taste"]}`
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/sessions/"+session.ID+"/messages", strings.NewReader(body)))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("message = %d: %s", recorder.Code, recorder.Body.String())
	}
	request := <-requests
	if request.Command.Message == nil || len(request.Command.Message.Skills) != 1 || request.Command.Message.Skills[0] != "review-taste" {
		t.Fatalf("worker input = %#v", request)
	}
	replayed := getCommands(t, handler, "/internal/sessions/"+session.ID+"/commands?after=0")
	if len(replayed.Commands) != 1 || len(replayed.Commands[0].Message.Skills) != 1 || replayed.Commands[0].Message.Skills[0] != "review-taste" {
		t.Fatalf("replayed commands = %#v", replayed)
	}
}

func TestSessionMessageRejectsUnknownSkillAndPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	handler := newHandler(newSessionRegistry(), &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}})
	session := createSession(t, handler)

	unknown := httptest.NewRecorder()
	handler.ServeHTTP(unknown, httptest.NewRequest(http.MethodPost, "/sessions/"+session.ID+"/messages", strings.NewReader(`{"text":"review","skills":["missing"]}`)))
	assertAPIError(t, unknown, http.StatusBadRequest, "skill_not_found", "missing")

	pathRequest := httptest.NewRecorder()
	handler.ServeHTTP(pathRequest, httptest.NewRequest(http.MethodPost, "/sessions/"+session.ID+"/messages", strings.NewReader(`{"text":"review","path":"/etc/passwd"}`)))
	assertAPIError(t, pathRequest, http.StatusBadRequest, "invalid_request", "path is not accepted")
}

func TestSessionMessageReloadsSkillsBeforeValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".agents", "skills")
	path := writeDaemonTestSkill(t, root, "review-taste", "review", "review carefully")
	handler := newHandler(newSessionRegistry(), &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}})
	session := createSession(t, handler)

	prime := httptest.NewRecorder()
	handler.ServeHTTP(prime, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if prime.Code != http.StatusOK {
		t.Fatalf("prime skills cache = %d: %s", prime.Code, prime.Body.String())
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/sessions/"+session.ID+"/messages", strings.NewReader(`{"text":"review","skills":["review-taste"]}`)))
	assertAPIError(t, recorder, http.StatusBadRequest, "skill_invalid", "review-taste")
}

func TestSkillsAPIRejectsUnsafeSessionID(t *testing.T) {
	handler := newHandler(newSessionRegistry(), &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/skills?session_id=../registry", nil))
	assertAPIError(t, recorder, http.StatusBadRequest, "invalid_request", "invalid session_id")
}

func TestSkillsAPIDoesNotExposeStoreErrors(t *testing.T) {
	secretPath := "/Users/example/.zotigo/sessions/secret.json"
	store := unavailableSessionStore{err: &os.PathError{Op: "open", Path: secretPath, Err: os.ErrPermission}}
	handler := newHandler(newSessionRegistry(), nil, handlerOptions{store: store})

	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/skills?session_id=sess_safe", nil),
		httptest.NewRequest(http.MethodPost, "/sessions/sess_safe/messages", strings.NewReader(`{"text":"review","skills":["review-taste"]}`)),
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("%s %s = %d: %s", request.Method, request.URL.Path, recorder.Code, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), secretPath) {
			t.Fatalf("response leaked absolute path: %s", recorder.Body.String())
		}
	}
}

func findPublicSkill(all []publicSkill, name string) *publicSkill {
	for index := range all {
		if all[index].Name == name {
			return &all[index]
		}
	}
	return nil
}

func writeDaemonTestSkill(t *testing.T, root, name, description, instructions string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "SKILL.md")
	content := "---\nname: " + name + "\ndescription: " + description + "\n---\n" + instructions + "\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}
