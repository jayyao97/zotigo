package zotigod

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/core/workspace"
)

const choiceCodex = `{"agent":"codex","model":"gpt-5.6-luna","reasoning_effort":"medium"}`

func TestHandoffNativeSingleRequest(t *testing.T) {
	for _, status := range []int{503, 307} {
		var count atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if count.Add(1) == 1 {
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(status)
				return
			}
			w.WriteHeader(401)
		}))
		t.Cleanup(server.Close)
		h, m, _ := mainFixture(t, server.URL)
		h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
		h.compactRuntime = nil
		id := m.SessionID
		appendChoiceMessage(t, h, id, strings.Repeat("x", 1500))
		p := requestPreview(t, h, id, choiceCodex)
		r := applyChoice(h, id, p, "source")
		if r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_failed") || count.Load() != 1 {
			t.Errorf("HTTP %d: %d requests, %s", status, count.Load(), r.Body)
		}
	}
}

func choiceFixture(t *testing.T, main bool) (*handler, string) {
	t.Helper()
	h, m, ordinary := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	id := ordinary.SessionID
	if main {
		id = m.SessionID
	}
	h.workers.Detach(id)
	if !main {
		if _, err := h.store.AppendDisplayItem(t.Context(), id, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.store.(*session.FileStore).UpdateProfile(t.Context(), id, "local", time.Now()); err != nil {
		t.Fatal(err)
	}
	appendChoiceMessage(t, h, id, strings.Repeat("甲", 501)+"long-tail")
	return h, id
}

func appendChoiceMessage(t *testing.T, h *handler, id, text string) {
	t.Helper()
	_, err := h.store.AppendDisplayItem(t.Context(), id, session.DisplayItem{Type: session.DisplayItemUserMessage, Role: "user", Content: []session.DisplayContentPart{{Type: "text", Text: text}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeHandoffTargetChoice(t *testing.T) {
	h, id := choiceFixture(t, false)
	calls := 0
	h.compactRuntime = func(_ context.Context, m mainInference, _, data string) workspace.TriggerReview {
		calls++
		if m.Agent != "codex" || !strings.Contains(data, "long-tail") {
			t.Errorf("unexpected destination or history %s", m.Agent)
		}
		return workspace.TriggerReview{Summary: `{"summary":"from target"}`}
	}
	rec := httptest.NewRecorder()
	h.handleRuntimeSwitch(rec, httptest.NewRequest("POST", "/sessions/"+id+"/runtime", strings.NewReader(strings.TrimSuffix(choiceCodex, "}")+`,"handoff":{"strategy":"target"}}`)), id)
	if rec.Code != 409 || calls != 0 {
		t.Fatalf("unconfirmed target must require a preview: %d %s", rec.Code, rec.Body)
	}
	p := requestPreview(t, h, id, choiceCodex)
	if p.Mode != "summary" || !strings.Contains(p.SourceLabel, "127.0.0.1") || p.VisibleMessages < 1 || calls != 0 {
		t.Fatalf("bad local preview %+v", p)
	}
	if r := applyChoice(h, id, p, "target"); r.Code != 200 || calls != 1 {
		t.Fatalf("switch %d %s calls %d", r.Code, r.Body, calls)
	}
	stored, _ := h.store.Get(t.Context(), id)
	if stored.Agent != "codex" || !strings.Contains(stored.RuntimeHandoff, "from target") || strings.Contains(stored.RuntimeHandoff, "long-tail") {
		t.Fatal(stored.RuntimeHandoff)
	}
	// Back again, without either provider. The last summary and bookmark survive.
	p = requestPreview(t, h, id, choiceNative)
	if !p.HasExistingSummary {
		t.Fatal("missing summary")
	}
	if r := applyChoice(h, id, p, "existing_context"); r.Code != 200 || calls != 1 {
		t.Fatal(r.Body)
	}
	stored, _ = h.store.Get(t.Context(), id)
	if stored.Agent != "zotigo" || !strings.Contains(stored.RuntimeHandoff, "from target") || !strings.Contains(stored.RuntimeHandoff, id) {
		t.Fatal(stored.RuntimeHandoff)
	}
}

const choiceNative = `{"agent":"zotigo","profile":"local"}`

type interruptedHandoff struct {
	providers.Provider
	drained chan struct{}
}

func (p interruptedHandoff) StreamChat(ctx context.Context, _ []protocol.Message, _ []tools.Tool, _ ...providers.StreamChatOption) (<-chan protocol.Event, error) {
	events := make(chan protocol.Event)
	go func() {
		defer close(events)
		events <- protocol.Event{MissingTerminal: true}
		<-ctx.Done()
		events <- protocol.NewErrorEvent(ctx.Err())
		close(p.drained)
	}()
	return events, nil
}

func TestHandoffDrainsInterruptedStream(t *testing.T) {
	p := interruptedHandoff{drained: make(chan struct{})}
	h := &handler{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := h.runMainInference(ctx, mainInference{provider: p}, "", "")
	if result.Error != "stream_interrupted" || ctx.Err() != nil {
		t.Fatal(result.Error)
	}
	select {
	case <-p.drained:
	default:
		t.Fatal("producer still blocked")
	}
}

func TestHandoffBlockedAndInvalidRevision(t *testing.T) {
	h, id := choiceFixture(t, false)
	p := requestPreview(t, h, id, choiceCodex)
	if _, err := h.store.AppendDisplayItem(t.Context(), id, session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "busy"}}); err != nil {
		t.Fatal(err)
	}
	if r := applyChoice(h, id, p, "target"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_blocked: busy") {
		t.Fatal(r.Body)
	}
	plan := handoffPlan{target: handoffModel{profile: &config.ProfileConfig{Params: map[string]any{"invalid": make(chan int)}}}}
	if plan.revision(&session.Session{}, nil, "a", "b") != "" {
		t.Fatal("unbound model configuration")
	}
}

func requestPreview(t *testing.T, h *handler, id, target string) handoffPreview {
	t.Helper()
	rec := httptest.NewRecorder()
	h.handleHandoffPreview(rec, httptest.NewRequest("POST", "/sessions/"+id+"/runtime/preview", strings.NewReader(target)), id)
	var p handoffPreview
	if rec.Code != 200 || decodeAPIData(t, rec.Body.Bytes(), &p) != nil || p.Revision == "" || p.OperationID == "" || strings.Contains(rec.Body.String(), "long-tail") || strings.Contains(rec.Body.String(), "sensitive") {
		t.Fatalf("invalid or unsafe preview %d %s", rec.Code, rec.Body)
	}
	return p
}

func applyChoice(h *handler, id string, p handoffPreview, strategy string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(switchRequest{runtimeSelection: p.Target, Handoff: &handoffChoice{Strategy: strategy, Revision: p.Revision, OperationID: p.OperationID}})
	if id == "sess_main_agent" {
		h.handleMainSettings(rec, httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(`{"switch_runtime":`+string(body)+"}")))
	} else {
		h.handleRuntimeSwitch(rec, httptest.NewRequest("POST", "/sessions/"+id+"/runtime", strings.NewReader(string(body))), id)
	}
	return rec
}

func TestHandoffSummaryFailureRecovery(t *testing.T) {
	for _, main := range []bool{false, true} {
		h, id := choiceFixture(t, main)
		initial, _ := h.store.Get(t.Context(), id)
		var calls []string
		h.compactRuntime = func(_ context.Context, m mainInference, _, _ string) workspace.TriggerReview {
			calls = append(calls, m.Agent)
			if m.Agent == "zotigo" {
				return workspace.TriggerReview{Error: "401 sensitive token"}
			}
			return workspace.TriggerReview{Summary: `{"summary":"recovered"}`}
		}
		p := requestPreview(t, h, id, choiceCodex)
		other := requestPreview(t, h, id, choiceCodex)
		r := applyChoice(h, id, p, "source")
		if r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_failed: provider") || strings.Contains(r.Body.String(), "sensitive") {
			t.Fatal(r.Body)
		}
		for _, stale := range []handoffPreview{p, other} {
			if r = applyChoice(h, id, stale, "target"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_changed") {
				t.Fatal(r.Body)
			}
		}
		stored, _ := h.store.Get(t.Context(), id)
		if stored.Agent != initial.Agent || stored.RuntimeHandoff != initial.RuntimeHandoff || stored.SnapshotVersion != initial.SnapshotVersion || len(calls) != 1 {
			t.Fatal("failed summary changed source or ran fallback", calls)
		}
		if r = applyChoice(h, id, requestPreview(t, h, id, choiceCodex), "target"); r.Code != 200 || strings.Join(calls, ",") != "zotigo,codex" {
			t.Fatal(r.Body, calls)
		}
		if main && !strings.Contains(r.Body.String(), `"runtime_handoff_choice":true`) {
			t.Fatal(r.Body)
		}
		if r = applyChoice(h, id, requestPreview(t, h, id, choiceNative), "target"); r.Code != 409 || strings.Join(calls, ",") != "zotigo,codex,zotigo" {
			t.Fatal(r.Body, calls)
		}
		stored, _ = h.store.Get(t.Context(), id)
		if stored.Agent != "codex" || !strings.Contains(stored.RuntimeHandoff, "recovered") {
			t.Fatal("failed target changed runtime")
		}
	}
}

func TestHandoffPreviewGuards(t *testing.T) {
	h, id := choiceFixture(t, false)
	h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview {
		t.Fatal("unexpected summary")
		return workspace.TriggerReview{}
	}
	p := requestPreview(t, h, id, choiceCodex)
	for _, bad := range []string{"", "direct", "bogus"} {
		if r := applyChoice(h, id, p, bad); r.Code != 409 {
			t.Fatal(r.Body)
		}
	}
	changed := p
	changed.OperationID = "other"
	if r := applyChoice(h, id, changed, "target"); r.Code != 409 {
		t.Fatal(r.Body)
	}
	appendChoiceMessage(t, h, id, "new message")
	if r := applyChoice(h, id, p, "target"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_changed") {
		t.Fatal(r.Body)
	}
	path := filepath.Join(os.Getenv("HOME"), ".zotigo", "config.yaml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p = requestPreview(t, h, id, choiceCodex)
	if err = os.WriteFile(path, []byte(strings.Replace(string(config), "127.0.0.1:1", "sensitive@new.example.net:123/sensitive", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if r := applyChoice(h, id, p, "source"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_changed") {
		t.Fatal(r.Body)
	}
	p = requestPreview(t, h, id, choiceCodex)
	if !strings.Contains(p.SourceLabel, "new.example.net") {
		t.Fatal(p.SourceLabel)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	p = requestPreview(t, h, id, choiceCodex)
	if r := applyChoice(h, id, p, "source"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_failed: unavailable") {
		t.Fatal(r.Body)
	}
	if r := applyChoice(h, id, requestPreview(t, h, id, choiceCodex), "existing_context"); r.Code != 200 {
		t.Fatal(r.Body)
	}
}

func TestMainHandoffBindsBackgroundScope(t *testing.T) {
	h, id := choiceFixture(t, true)
	calls := 0
	h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview {
		calls++
		return workspace.TriggerReview{Summary: `{"summary":"fixture"}`}
	}
	patchMain(t, h, `{"review_profile":"local"}`, 200)
	for _, change := range []string{`{"review_profile":""}`, `{"context_enabled":true}`, `{"inbox_enabled":true}`} {
		p := requestPreview(t, h, id, choiceCodex)
		patchMain(t, h, change, 200)
		if r := applyChoice(h, id, p, "source"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_changed") || calls != 0 {
			t.Fatalf("stale confirmation accepted after %s: %s calls=%d", change, r.Body, calls)
		}
	}
	p := requestPreview(t, h, id, choiceCodex)
	if bg := p.Background; bg == nil || !bg.Summaries || !bg.Reviews || !bg.Reminders || !strings.Contains(bg.Label, "Codex") {
		t.Fatal(bg)
	}
	if r := applyChoice(h, id, p, "existing_context"); r.Code != 200 {
		t.Fatal(r.Body)
	}
	current, err := h.store.Get(t.Context(), id)
	if err != nil || current == nil || current.WorkingDirectory == "" {
		t.Fatal("missing fixture workspace", err)
	}
	override := []byte("profiles:\n  local:\n    base_url: https://workspace.example.test/v1\n")
	if err := os.WriteFile(filepath.Join(current.WorkingDirectory, config.ProjectConfig), override, 0600); err != nil {
		t.Fatal(err)
	}
	p = requestPreview(t, h, id, choiceNative)
	if !strings.Contains(p.TargetLabel, "workspace.example.test") || p.Background == nil || !strings.Contains(p.Background.Label, "127.0.0.1") {
		t.Fatal(p.TargetLabel, p.Background)
	}
	global := filepath.Join(os.Getenv("HOME"), ".zotigo", "config.yaml")
	cfg, err := os.ReadFile(global)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(global, []byte(strings.Replace(string(cfg), "127.0.0.1:1", "new.example.test", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if r := applyChoice(h, id, p, "existing_context"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_changed") || calls != 0 {
		t.Fatal(r.Body, calls)
	}
}

func TestHandoffCancelDuringInference(t *testing.T) {
	h, id := choiceFixture(t, true)
	p := requestPreview(t, h, id, choiceCodex)
	started := make(chan struct{})
	h.compactRuntime = func(ctx context.Context, _ mainInference, _, _ string) workspace.TriggerReview {
		close(started)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Error("not cancelled")
		}
		return workspace.TriggerReview{Summary: `{"summary":"too late"}`}
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- applyChoice(h, id, p, "source") }()
	select {
	case <-started:
	case r := <-done:
		t.Fatal(r.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("did not start")
	}
	cancel := func(op string, want int) {
		r := httptest.NewRecorder()
		h.handleHandoffCancel(r, httptest.NewRequest("POST", "/", strings.NewReader(`{"operation_id":"`+op+`"}`)), id)
		if r.Code != want {
			t.Fatal(r.Body)
		}
	}
	cancel("wrong", 409)
	if r := applyChoice(h, id, p, "target"); r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_pending") {
		t.Fatal(r.Body)
	}
	cancel(p.OperationID, 200)
	r := <-done
	if r.Code != 409 || !strings.Contains(r.Body.String(), "handoff_cancelled") {
		t.Fatal(r.Body)
	}
	cancel(p.OperationID, 409)
	stored, _ := h.store.Get(t.Context(), id)
	if stored.Agent == "codex" || stored.RuntimeHandoff != "" {
		t.Fatal("committed cancelled operation")
	}
}

func TestHandoffShortDirectOnly(t *testing.T) {
	h, m, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	h.compactRuntime = func(context.Context, mainInference, string, string) workspace.TriggerReview {
		t.Fatal("short dialogue billed")
		return workspace.TriggerReview{}
	}
	id := m.SessionID
	appendChoiceMessage(t, h, id, "你好")
	p := requestPreview(t, h, id, choiceCodex)
	if p.Mode != "direct" || p.VisibleMessages != 1 || p.HasExistingSummary {
		t.Fatal(p)
	}
	if r := applyChoice(h, id, p, "target"); r.Code != 409 {
		t.Fatal(r.Body)
	}
	if r := applyChoice(h, id, p, "direct"); r.Code != 200 {
		t.Fatal(r.Body)
	}
	stored, _ := h.store.Get(t.Context(), id)
	if !strings.Contains(stored.RuntimeHandoff, "你好") {
		t.Fatal(stored.RuntimeHandoff)
	}
}

func TestHandoffRevisionIgnoresProfileLabel(t *testing.T) {
	profile := &config.ProfileConfig{Provider: "openai", Model: "one"}
	plan := handoffPlan{globalProfile: profile}
	plan.source.profile, plan.target.profile = profile, profile
	current := &session.Session{}
	revision := func() string { return plan.revision(current, nil, "nonce", "operation") }
	before := revision()
	profile.DisplayName = "Work"
	if before == "" || revision() != before {
		t.Fatal("label changed handoff revision")
	}
	profile.Model = "two"
	if revision() == before {
		t.Fatal("model change did not invalidate handoff")
	}
}
