package zotigod

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"
)

func TestArchiveRestorePreservesIndependentSession(t *testing.T) {
	handler, _, _, ws := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, ws.RootPath)
	create := func() string {
		t.Helper()
		var session Session
		decodeCatalogData(t, requestCatalog(t, handler, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, ws.ID)+`}`), &session)
		return session.ID
	}
	change := func(path string) {
		t.Helper()
		rec := requestCatalog(t, handler, http.MethodPost, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	check := func(want ...string) {
		t.Helper()
		var result struct{ Items []struct{ ID string } }
		decodeCatalogData(t, requestCatalog(t, handler, http.MethodGet, "/catalog/archives", ""), &result)
		ids := map[string]bool{}
		for _, item := range result.Items {
			ids[item.ID] = true
		}
		if len(ids) != len(want) {
			t.Fatalf("got %v, want %v", ids, want)
		}
		for _, id := range want {
			if !ids[id] {
				t.Fatalf("missing %s from %v", id, ids)
			}
		}
	}
	self, inherited := create(), create()
	change("/sessions/" + self + "/archive")
	change("/projects/" + ws.ProjectID + "/archive")
	check(ws.ProjectID, ws.ID, self, inherited)
	change("/projects/" + ws.ProjectID + "/unarchive")
	check(ws.ID, self, inherited)
	change("/workspaces/" + ws.ID + "/unarchive")
	check(self)
	change("/sessions/" + self + "/unarchive")
	check()
}

func TestRecentArchives(t *testing.T) {
	h, _, store, ws := newCatalogSessionFixture(t)
	sessionlogtest.WriteProfileConfig(t, ws.RootPath)
	db, err := sql.Open("sqlite", filepath.Join(store.RootDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	for i := range 3 {
		var session Session
		decodeCatalogData(t, requestCatalog(t, h, http.MethodPost, "/sessions", `{"workspace_id":`+quotedJSON(t, ws.ID)+`}`), &session)
		exec("UPDATE sessions SET updated_at=1,last_prompt='old prompt' WHERE id=?", session.ID)
		if i == 0 {
			exec("UPDATE session_organization SET self_archived_at=1 WHERE session_id=?", session.ID)
		}
		if i == 1 {
			exec("UPDATE session_organization SET self_archived_at=? WHERE session_id=?", now, session.ID)
		}
	}
	exec("UPDATE session_organization SET workspace_archived_at=? WHERE workspace_id=?", now, ws.ID)
	exec("UPDATE workspaces SET archived_at=?,status='archived' WHERE id=?", now, ws.ID)
	exec("UPDATE projects SET archived_at=?,status='archived' WHERE id=?", now, ws.ProjectID)
	type row struct {
		Kind, ID, Name string
		Inherited      bool
		ProjectAt      int64 `json:"project_at"`
		WorkspaceAt    int64 `json:"workspace_at"`
	}
	seen := map[string]bool{}
	cursor := ""
	for range 5 {
		var result struct {
			Items []row
			Next  string `json:"next_cursor"`
		}
		rec := requestCatalog(t, h, http.MethodGet, "/catalog/archives?limit=1"+cursor, "")
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		decodeCatalogData(t, rec, &result)
		if len(result.Items) != 1 {
			t.Fatal(result)
		}
		item := result.Items[0]
		key := item.Kind
		if item.Kind == "session" {
			if item.ProjectAt != now || item.WorkspaceAt != now || item.Name != "old prompt" {
				t.Fatal(item)
			}
			if item.Inherited {
				key = "inherited"
			}
		}
		if seen[key] {
			t.Fatal("duplicate", item)
		}
		seen[key] = true
		if result.Next == "" {
			break
		}
		cursor = "&cursor=" + result.Next
	}
	for _, key := range []string{"project", "workspace", "session", "inherited"} {
		if !seen[key] {
			t.Fatal(seen)
		}
	}
	for _, q := range []string{"limit=0", "limit=201", "cursor=bad"} {
		if rec := requestCatalog(t, h, http.MethodGet, "/catalog/archives?"+q, ""); rec.Code != 400 {
			t.Fatal(q, rec.Code)
		}
	}
}
