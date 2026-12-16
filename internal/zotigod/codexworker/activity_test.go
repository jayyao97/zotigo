package codexworker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

const webActivityJSON = `{"id":"web","type":"webSearch","query":"https://user:secret@example.org/day/4?token=secret#secret","action":{"type":"openPage","url":"https://user:secret@example.org/day/4?token=secret#secret"},"results":[{"snippet":"secret"}],"startedAtMs":1000,"completedAtMs":4200}`

func activityNotification(item string) string {
	return `{"threadId":"thr_1","turnId":"turn_1","item":` + item + `}`
}

func activityParts(t *testing.T, h *bgHarness) []session.DisplayContentPart {
	t.Helper()
	items, _, err := h.store.ListDisplayItems(t.Context(), "sess_bg")
	if err != nil {
		t.Fatal(err)
	}
	var parts []session.DisplayContentPart
	for _, item := range items {
		for _, part := range item.Content {
			if part.ToolCall != nil || part.ToolResult != nil {
				if item.Turn == nil || item.Turn.ID != "turn_1" {
					t.Fatalf("activity lost its turn: %+v", item)
				}
				parts = append(parts, part)
			}
		}
	}
	return parts
}

func TestCodexWebActivityLiveAndHistory(t *testing.T) {
	for _, order := range []string{"live", "completed-only", "history-first", "history-only"} {
		t.Run(order, func(t *testing.T) {
			h := newBGHarness(t, &fakeBGApp{})
			history := func() {
				var item ThreadItem
				if err := sonic.UnmarshalString(webActivityJSON, &item); err != nil {
					t.Fatal(err)
				}
				turns := []Turn{{ID: "turn_1", Status: "completed", Items: []ThreadItem{item}}}
				if err := SyncCompletedTurns(t.Context(), sessionlog.StoredItemSource{Store: h.store}, "sess_bg", time.Now(), turns); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(order, "history") {
				history()
			}
			if order != "history-only" {
				if order != "completed-only" {
					h.notify("item/started", activityNotification(webActivityJSON))
					if order == "live" && len(activityParts(t, h)) != 1 {
						t.Fatal("no live web activity")
					}
				}
				h.notify("item/completed", activityNotification(webActivityJSON))
				h.notify("item/completed", activityNotification(webActivityJSON))
			}
			check := func() {
				parts := activityParts(t, h)
				if len(parts) != 2 || parts[0].ToolCall == nil || parts[1].ToolResult == nil {
					t.Fatalf("expected one call and result: %+v", parts)
				}
				call, result := parts[0].ToolCall, parts[1].ToolResult
				if !call.CodexActivity || call.Name != "codex.webSearch" || call.ID != "web" || result.ToolCallID != call.ID || !strings.Contains(call.Arguments, "openPage") || !strings.Contains(call.Arguments, "https://example.org/day/4") {
					t.Fatalf("call=%+v result=%+v", call, result)
				}
				data, _ := json.Marshal(parts)
				if strings.Contains(string(data), "secret") || !strings.Contains(string(data), "3200") {
					t.Fatalf("unsafe or incomplete activity: %s", data)
				}
				if len(h.hooks.postToolUse("web")) != 0 {
					t.Fatal("display activity fired a hook")
				}
			}
			check()
			history()
			check()
		})
	}
}

func TestCodexFutureActivityIsDisplayOnly(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	for _, kind := range []string{"userMessage", "hookPrompt", "functionCallOutput", "plan", "enteredReviewMode", "exitedReviewMode", "reasoning", "contextCompaction", "agentMessage"} {
		item := activityNotification(`{"id":"` + kind + `","type":"` + kind + `"}`)
		h.notify("item/started", item)
		h.notify("item/completed", item)
	}
	if len(activityParts(t, h)) != 0 {
		t.Fatal("non-tool items became tools")
	}
	for _, item := range []string{
		`{"id":"future","type":"futureOperation","command":{"future":"shape"},"status":"failed","action":{"type":"inspect","token":"secret"},"arguments":{"credentials":"secret"},"result":"secret"}`,
		`{"id":"img","type":"imageView","path":"/secret/sample.png"}`,
		`{"id":"wait","type":"sleep","durationMs":250}`,
	} {
		h.notify("item/completed", activityNotification(item))
	}
	parts := activityParts(t, h)
	if len(parts) != 6 || !parts[1].ToolResult.IsError || !strings.Contains(parts[0].ToolCall.Name, "futureOperation") {
		t.Fatalf("missing activities: %+v", parts)
	}
	data, _ := json.Marshal(parts)
	for _, s := range []string{"inspect", "sample.png", "250"} {
		if !strings.Contains(string(data), s) {
			t.Fatalf("missing %q: %s", s, data)
		}
	}
	if strings.Contains(string(data), "secret") || len(h.hooks.postToolUse("future")) != 0 {
		t.Fatalf("activity exposed private data or fired a hook: %s", data)
	}
}

func TestActivityDetailsOnCompletion(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	h.notify("item/started", activityNotification(`{"type":"webSearch","id":"web"}`))
	h.notify("item/completed", activityNotification(webActivityJSON))
	parts := activityParts(t, h)
	if len(parts) != 2 {
		t.Fatalf("unexpected activity: %v", parts)
	}
	result := parts[1].ToolResult
	fields, ok := result.JSON.(map[string]any)
	if !ok || fields["url"] != "https://example.org/day/4" || result.Text != "" {
		t.Fatalf("detail hidden or missing: %+v", result)
	}
}

func TestWebSearchQueryBoundedAndRedacted(t *testing.T) {
	var item ThreadItem
	if err := json.Unmarshal([]byte(`{"type":"webSearch","id":"search","action":{"type":"search","query":"test token=private `+strings.Repeat("中", 800)+`"}}`), &item); err != nil {
		t.Fatal(err)
	}
	args := item.activityCall().Arguments
	if len(args) > 600 || !strings.Contains(args, "test token=***") || strings.Contains(args, "private") || !json.Valid([]byte(args)) {
		t.Fatalf("unsafe query %q", args)
	}
}

func TestCodexUnfinishedActivityDoesNotRunHooks(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		h := newBGHarness(t, &fakeBGApp{})
		h.notify("item/started", activityNotification(`{"type":"futureOperation","id":"new"}`))
		if disconnect {
			if err := h.rt.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			h.notify("turn/completed", `{"turn":{"id":"turn_1","status":"completed"}}`)
		}
		if got := strings.Join(h.toolStatuses("new"), ","); got != "exit_status_unknown" || len(h.hooks.postToolUse("new")) != 0 {
			t.Fatal("pending activity not closed cleanly")
		}
		turns := []Turn{{ID: "turn_1", Status: "completed", Items: []ThreadItem{{ID: "new", Type: "futureOperation"}}}}
		for range 2 {
			if err := SyncCompletedTurns(t.Context(), sessionlog.StoredItemSource{Store: h.store}, "sess_bg", time.Now(), turns); err != nil {
				t.Fatal(err)
			}
		}
		if got := strings.Join(h.toolStatuses("new"), ","); got != "exit_status_unknown,completed" {
			t.Fatalf("history correction: %s", got)
		}
	}
}

func TestActivityWebTargets(t *testing.T) {
	for _, tc := range []struct{ action, key, want string }{
		{`{"type":"findInPage","url":"https://example.org/day?a=secret","pattern":"hello token=secret"}`, "pattern", "hello token=***"},
		{`{"type":"search","queries":["hello","world"]}`, "query", "hello · world"},
	} {
		var item ThreadItem
		if err := json.Unmarshal([]byte(`{"type":"webSearch","id":"web","action":`+tc.action+`}`), &item); err != nil {
			t.Fatal(err)
		}
		if item.activityArgs[tc.key] != tc.want || strings.Contains(item.activityCall().Arguments, "secret") {
			t.Fatalf("unexpected activity: %+v", item.activityArgs)
		}
	}
}

func TestActivitySecretValues(t *testing.T) {
	for _, text := range []string{`password="alpha beta gamma"`, `"token": "alpha \" beta gamma"`, `api_key='alpha beta gamma'`, `password="alpha beta gamma`} {
		if got := activityText(text); !strings.Contains(got, "***") || strings.Contains(got, "gamma") {
			t.Errorf("unsafe quoted text: %q", got)
		}
	}
}

func TestActivityUncertainHistory(t *testing.T) {
	for _, status := range []string{"unknown", "inProgress", "futureState", ""} {
		h := newBGHarness(t, &fakeBGApp{})
		turns := []Turn{{ID: "turn_1", Status: "interrupted", Items: []ThreadItem{{ID: "new", Type: "future", Status: status}}}}
		syncTurn := func() {
			if err := SyncCompletedTurns(t.Context(), sessionlog.StoredItemSource{Store: h.store}, "sess_bg", time.Now(), turns); err != nil {
				t.Fatal(err)
			}
		}
		syncTurn()
		syncTurn()
		if got := strings.Join(h.toolStatuses("new"), ","); got != "exit_status_unknown" {
			t.Errorf("status=%q got=%q", status, got)
		}
		turns[0].Items[0].Status = "completed"
		syncTurn()
		syncTurn()
		if got := strings.Join(h.toolStatuses("new"), ","); got != "exit_status_unknown,completed" {
			t.Fatalf("wrong correction: %s", got)
		}
		items, _, _ := h.store.ListDisplayItems(t.Context(), "sess_bg")
		ids := map[string]bool{}
		for _, item := range items {
			if ids[item.ID] {
				t.Fatalf("duplicate ID %v", item.ID)
			}
			ids[item.ID] = true
		}
	}
}

func TestActivityTurnSnapshot(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	h.notify("item/started", activityNotification(`{"type":"webSearch","id":"web"}`))
	h.notify("turn/completed", `{"turn":{"id":"turn_1","status":"completed","items":[`+webActivityJSON+`,{"type":"sleep","durationMs":50,"id":"sleep"}]}}`)
	if parts := activityParts(t, h); len(parts) != 4 || parts[1].ToolResult.JSON.(map[string]any)["status"] != "completed" {
		t.Fatalf("unexpected snapshot: %+v", parts)
	}
}

func TestActivitySnapshotForEphemeralChild(t *testing.T) {
	tracker := make(activityTracker)
	started := ThreadItem{ID: "one", Type: "webSearch"}
	if got := tracker.observe(started, false); len(got) != 1 {
		t.Fatal(got)
	}
	turn := Turn{Status: "completed", Items: []ThreadItem{started, {ID: "two", Type: "sleep"}, {ID: "msg", Type: "agentMessage"}}}
	parts := tracker.snapshot(turn)
	if len(parts) != 3 || parts[0].ToolResult.ToolCallID != "one" || !parts[1].ToolCall.CodexActivity || parts[2].ToolResult.ToolCallID != "two" {
		t.Fatalf("child activity parts: %+v", parts)
	}
	if len(tracker.snapshot(turn))+len(tracker.pending()) != 0 {
		t.Fatal("duplicate activity result")
	}
}

type activityRaceStore struct {
	*session.FileStore
	reads    int
	conflict bool
}

func (s *activityRaceStore) ListDisplayItemsFromOffset(ctx context.Context, id string, offset int64, limit int) ([]session.DisplayItem, bool, int64, error) {
	items, ok, next, err := s.FileStore.ListDisplayItemsFromOffset(ctx, id, offset, limit)
	s.reads += len(items)
	return items, ok, next, err
}
func (s *activityRaceStore) AppendDisplayItemsAfter(ctx context.Context, id string, seq uint64, items []session.DisplayItem) ([]session.DisplayItem, error) {
	if !s.conflict {
		s.conflict = true
		if _, err := s.AppendDisplayItems(ctx, id, items); err != nil {
			return nil, err
		}
	}
	return s.FileStore.AppendDisplayItemsAfter(ctx, id, seq, items)
}

func TestActivityConcurrentHistoryAppend(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	s := &activityRaceStore{FileStore: h.store.(*session.FileStore)}
	h.rt.store = s
	history := make([]session.DisplayItem, 600)
	for i := range history {
		history[i].Type = session.DisplayItemAssistantMessage
	}
	if _, err := s.AppendDisplayItems(t.Context(), "sess_bg", history); err != nil {
		t.Fatal(err)
	}
	h.notify("item/completed", activityNotification(webActivityJSON))
	h.notify("item/completed", activityNotification(`{"type":"sleep","id":"wait"}`))
	if !s.conflict || s.reads < 600 || s.reads > 604 || len(activityParts(t, h)) != 4 {
		t.Fatalf("concurrent append=%t, read %d rows", s.conflict, s.reads)
	}
}

func BenchmarkActivityLongHistory(b *testing.B) {
	store, err := session.NewFileStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	if err := store.Put(b.Context(), &session.Session{Metadata: session.Metadata{ID: "bench", Agent: "codex"}}); err != nil {
		b.Fatal(err)
	}
	history := make([]session.DisplayItem, 10000)
	for i := range history {
		history[i].Type = session.DisplayItemAssistantMessage
	}
	if _, err := store.AppendDisplayItems(b.Context(), "bench", history); err != nil {
		b.Fatal(err)
	}
	rt := Runtime{store: store, activeTurnID: "turn"}
	rt.cfg.SessionID = "bench"
	for i := -1; i < b.N; i++ {
		if i == 0 {
			b.ResetTimer()
		}
		if err := rt.recordActivity(b.Context(), ThreadItem{ID: fmt.Sprint(i), Type: "webSearch"}, true); err != nil {
			b.Fatal(err)
		}
	}
}

func TestActivityAuthorization(t *testing.T) {
	for _, scheme := range []string{"Token", "Bearer", "Basic", "Custom-Scheme", `Digest username="user", response=`} {
		if got := activityText("Authorization: " + scheme + " ghp_abcdef"); strings.Contains(got, "ghp_abcdef") {
			t.Errorf("leaked: %s", got)
		}
	}
}

func TestActivityUnknownRetainsCompletionDetails(t *testing.T) {
	var item ThreadItem
	if err := json.Unmarshal([]byte(strings.Replace(webActivityJSON, `"id":"web"`, `"id":"web","status":"unknown"`, 1)), &item); err != nil {
		t.Fatal(err)
	}
	tracker := make(activityTracker)
	tracker.observe(ThreadItem{ID: "web", Type: "webSearch"}, false)
	tracker.observe(item, true)
	tracker.snapshot(Turn{Status: "interrupted", Items: []ThreadItem{{ID: "web", Type: "webSearch"}}})
	for _, result := range []*session.DisplayToolResult{item.activityResult(), tracker.pending()[0].ToolResult} {
		data := result.JSON.(map[string]any)
		if data["url"] != "https://example.org/day/4" || data["duration_ms"] != int64(3200) || !provisionalToolResult(result) {
			t.Fatalf("missing provisional details: %+v", data)
		}
	}
}

func TestActivityAuthorizationParameters(t *testing.T) {
	for _, value := range []string{`Token token="abc123"`, `Token realm="example", token="abc123"`, `Bearer token="abc123"`, `Custom key abc123`, `Basic key=value, second=abc123`} {
		if got := activityText("Authorization: " + value); strings.Contains(got, "abc123") {
			t.Errorf("unmasked: %q", got)
		}
	}
}
