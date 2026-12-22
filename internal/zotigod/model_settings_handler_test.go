package zotigod

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/tools"
)

func TestModelSettingsAPI(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestHandler()
	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest("GET", "/config/models", nil))
	if get.Code != 200 {
		t.Fatal(get.Body.String())
	}
	var response struct {
		Data config.ModelSettings `json:"data"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	snapshot := response.Data
	for _, provider := range []string{"deepseek", "tavily"} {
		t.Setenv(strings.ToUpper(provider)+"_API_KEY", "")
		change := config.ModelSettingsChange{Revision: snapshot.Revision, Action: "web_search", Search: &config.SearchSettingsChange{Provider: provider}}
		body, _ := json.Marshal(change)
		put := httptest.NewRecorder()
		h.ServeHTTP(put, httptest.NewRequest("PUT", "/config/models", bytes.NewReader(body)))
		if put.Code != http.StatusBadRequest || !strings.Contains(put.Body.String(), `"code":"search_api_key_required"`) {
			t.Fatalf("missing %s key: %d %s", provider, put.Code, put.Body)
		}
	}
	key := "test-secret"
	change := config.ModelSettingsChange{Revision: snapshot.Revision, Action: "create", Profile: config.ModelSettingsProfile{Name: "test", Provider: "openai", Model: "test-model"}, APIKey: &key}
	body, _ := json.Marshal(change)
	put := httptest.NewRecorder()
	h.ServeHTTP(put, httptest.NewRequest("PUT", "/config/models", bytes.NewReader(body)))
	if put.Code != 200 {
		t.Fatal(put.Body.String())
	}
	if strings.Contains(put.Body.String(), key) || !strings.Contains(put.Body.String(), `"has_api_key":true`) {
		t.Fatal("secret projection incorrect")
	}
	stale := httptest.NewRecorder()
	h.ServeHTTP(stale, httptest.NewRequest("PUT", "/config/models", bytes.NewReader(body)))
	if stale.Code != 409 {
		t.Fatalf("stale update: %d", stale.Code)
	}
	profiles := httptest.NewRecorder()
	h.ServeHTTP(profiles, httptest.NewRequest("GET", "/config/profiles?scope=global", nil))
	if profiles.Code != 200 || !strings.Contains(profiles.Body.String(), "test-model") {
		t.Fatalf("saved model not visible: %s", profiles.Body.String())
	}
}

func TestModelConnectionTestDoesNotSaveOrLeakProviderBody(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing credential")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"message":"secret-in-error","type":"authentication_error"}}`))
	}))
	defer server.Close()
	snapshot, err := config.NewManager().ReadModelSettings()
	if err != nil {
		t.Fatal(err)
	}
	key := "test-key"
	change := config.ModelSettingsChange{Revision: snapshot.Revision, Action: "create", Profile: config.ModelSettingsProfile{Name: "test", Provider: "openai", Model: "example", BaseURL: server.URL, Mode: "chat"}, APIKey: &key}
	body, _ := json.Marshal(change)
	recorder := httptest.NewRecorder()
	newTestHandler().ServeHTTP(recorder, httptest.NewRequest("POST", "/config/models/test", bytes.NewReader(body)))
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), `"authentication"`) || strings.Contains(recorder.Body.String(), "secret-in-error") {
		t.Fatalf("unexpected test response: %d %s", recorder.Code, recorder.Body.String())
	}
	after, err := config.NewManager().ReadModelSettings()
	if err != nil || len(after.Profiles) != 0 {
		t.Fatal("connection test persisted configuration")
	}
}

type cleanupModelTestProvider struct {
	started chan struct{}
	exited  chan struct{}
	finish  bool
}

func (*cleanupModelTestProvider) Name() string { return "cleanup-test" }
func (p *cleanupModelTestProvider) StreamChat(ctx context.Context, _ []protocol.Message, _ []tools.Tool, _ ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	events := make(chan protocol.Event)
	go func() {
		defer close(p.exited)
		defer close(events)
		close(p.started)
		if p.finish {
			events <- protocol.NewFinishEvent(protocol.FinishReasonStop)
		}
		<-ctx.Done()
		events <- protocol.NewErrorEvent(ctx.Err())
	}()
	return events, nil
}
func TestModelConnectionDrainsProviderOnSuccessAndCancellation(t *testing.T) {
	for _, finish := range []bool{false, true} {
		t.Run(fmt.Sprint(finish), func(t *testing.T) {
			p := &cleanupModelTestProvider{started: make(chan struct{}), exited: make(chan struct{}), finish: finish}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- testModelConnection(ctx, p) }()
			<-p.started
			if !finish {
				cancel()
			}
			select {
			case err := <-result:
				if finish && err != nil {
					t.Fatal(err)
				}
				if !finish && !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("model test did not finish")
			}
			select {
			case <-p.exited:
			case <-time.After(2 * time.Second):
				t.Fatal("provider sender leaked")
			}
		})
	}
}

func TestModelDisplayName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestHandler()
	request := func(method, url, body string, status int) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, url, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, url, rec.Code, rec.Body.String())
		}
		var reply struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Data
	}
	const path = "/config/models"
	current := request("GET", path, "", 200)
	if current["supports_display_name"] != true {
		t.Fatal("empty catalog must advertise display name support")
	}
	update := func(action, model, extra string, status int) {
		t.Helper()
		body := fmt.Sprintf(`{"revision":%q,"action":%q,"profile":{"name":"main","model":%q,"provider":"anthropic"%s}}`, current["revision"], action, model, extra)
		result := request("PUT", path, body, status)
		if status == 200 {
			current = result
		}
	}
	check := func(label, model string) {
		t.Helper()
		for _, data := range []map[string]any{current, request("GET", "/config/profiles?scope=global", "", 200)} {
			profiles := data["profiles"].([]any)
			p := profiles[0].(map[string]any)
			if len(profiles) != 1 || data["default_profile"] != "main" || p["name"] != "main" || p["display_name"] != label || p["model"] != model {
				t.Fatalf("wrong profile: %v", data)
			}
		}
	}
	update("create", "old", "", 200)
	check("main", "old")
	update("save", "old", `,"display_name":"  工作模型  "`, 200)
	check("工作模型", "old")
	update("save", "new", "", 200) // Older clients omit the field.
	check("工作模型", "new")
	update("save", "new", `,"display_name":"bad\nname"`, 400)
	update("save", "new", `,"display_name":""`, 200)
	check("main", "new")
}
