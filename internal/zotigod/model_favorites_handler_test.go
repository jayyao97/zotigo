package zotigod

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jayyao97/zotigo/core/config"
)

func TestModelFavoritesAPI(t *testing.T) {
	t.Setenv(config.StateDirEnv, t.TempDir())
	const route = "/config/models/favorites"
	call := func(body string, status int) []config.ModelFavorite {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "PUT"
		}
		rec := httptest.NewRecorder()
		newTestHandler().ServeHTTP(rec, httptest.NewRequest(method, route, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if status != 200 {
			return nil
		}
		var result struct {
			Data struct {
				Items []config.ModelFavorite `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.Data.Items == nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
		return result.Data.Items
	}
	const a = `{"agent":"zotigo","profile":"project"}`
	const b = `{"agent":"codex","model":"gpt","reasoningEffort":"high"}`
	const c = `{"agent":"codex","model":"gpt","reasoningEffort":"low"}`
	change := func(action string, items ...string) []config.ModelFavorite {
		return call(`{"action":"`+action+`","items":[`+strings.Join(items, ",")+`]}`, 200)
	}
	if len(call("", 200)) != 0 {
		t.Fatal("nonempty initial list")
	}
	change("add", a)
	change("add", b)
	change("add", b)
	before := change("add", c)
	if len(before) != 3 || before[0].Profile != "project" || before[1].ReasoningEffort != "high" || before[2].ReasoningEffort != "low" {
		t.Fatal(before)
	}
	change("remove", b)
	change("remove", b)
	if got := call("", 200); len(got) != 2 || got[1] != before[2] {
		t.Fatal(got)
	}
	after := change("add", b)
	if len(after) != 3 || after[2] != before[1] {
		t.Fatal(after)
	}
	for _, bad := range []string{
		`{"action":"toggle","items":[` + a + `]}`,
		`{"action":"add","items":[{"agent":"codex","profile":"x"}]}`,
		`{"action":"remove","items":[]}`,
		`{"action":"import","items":[` + a + `]}`,
		`{"action":"add","items":[` + a + `,` + b + `]}`,
		`{"action":"add","items":[` + a + `]}{}`,
	} {
		call(bad, 400)
	}
	if got := call("", 200); !slices.Equal(got, after) {
		t.Fatal(got)
	}
	t.Setenv(config.StateDirEnv, t.TempDir())
	if len(call("", 200)) != 0 {
		t.Fatal("shared across state directories")
	}
}

func TestModelFavoritesConcurrentWrites(t *testing.T) {
	t.Setenv(config.StateDirEnv, t.TempDir())
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			_, err := config.ModelFavorites(&config.ModelFavoritesChange{Action: "add", Items: []config.ModelFavorite{{Agent: "zotigo", Profile: fmt.Sprint(i)}}})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if items, err := config.ModelFavorites(nil); err != nil || len(items) != 12 {
		t.Fatal(items, err)
	}
}
