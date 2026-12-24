package zotigod

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestConversationTracking(t *testing.T) {
	ctx := t.Context()
	const create = `TRACK {"task":0,"title":"验证发版","quote":"验证","status":"progress","summary":"待上线"}`
	const update = `TRACK {"task":1,"quote":"验证","status":"needs_user","summary":"等用户确认"}`
	const done = `TRACK {"task":1,"quote":"解决","status":"resolved","summary":"用户确认已解决"}`
	output := []string{"", create, create, update, done, update, update, "", ""}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		raw, _ := io.ReadAll(r.Body)
		if i >= len(output) {
			t.Error("extra model call")
			w.WriteHeader(400)
			return
		}
		if strings.Contains(string(raw), "TRACK {") != (output[i] != "") || strings.Contains(string(raw), `"tools":[{`) {
			t.Errorf("unexpected tracking eligibility/tools at %d", i)
		}
		if strings.Contains(string(raw), workerbase.TaskTitleGuidance) != (output[i] != "") {
			t.Errorf("unexpected task title guidance at %d", i)
		}
		if i == 2 && !strings.Contains(string(raw), "tracking_candidates") {
			t.Error("lost existing task")
		}
		text := "MEMORY\nnormal summary\n" + output[i]
		if !strings.Contains(string(raw), "First write MEMORY") {
			text = strings.TrimPrefix(text, "MEMORY\n")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", text)
	}))
	defer srv.Close()
	h, m, o := mainFixture(t, srv.URL)
	patchMain(t, h, `{"tracking_enabled":true}`, 400)
	patchMain(t, h, `{"context_enabled":true,"inbox_enabled":true,"review_enabled":false}`, 200)
	if h.mainSettings().TrackingEnabled {
		t.Fatal("implicit opt-in")
	}
	add := func(item session.DisplayItem) {
		t.Helper()
		if _, err := h.store.AppendDisplayItem(ctx, o.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	run := func(id, text string) {
		t.Helper()
		add(session.DisplayItem{Type: session.DisplayItemUserMessage, ID: id, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: text}})
		add(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: id}})
		if ok, err := h.summarizeNext(ctx, time.Now().Add(time.Minute)); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := h.summarizeNext(ctx, time.Now().Add(time.Minute)); ok || err != nil {
			t.Fatal("replay", err)
		}
		rows, err := h.catalog.MainActivity(ctx, m.SessionID, workspace.MainActivityQuery{Limit: 1})
		if err != nil || len(rows) != 1 || rows[0].Summary != "normal summary" {
			t.Fatal(rows, err)
		}
	}
	tasks := func(n int) workspace.MainTask {
		t.Helper()
		rows, err := h.catalog.ConversationTasks(ctx, m.SessionID, workspace.ConversationTaskQuery{Session: o.SessionID})
		if err != nil || len(rows) != n {
			t.Fatal("tasks", rows, err)
		}
		if n == 0 {
			return workspace.MainTask{}
		}
		return rows[0]
	}
	run("before", "验证")
	tasks(0)
	patchMain(t, h, `{"tracking_enabled":true}`, 200)
	run("u1", "上线后帮我验证")
	task := tasks(1)
	if task.Version != 1 || task.Notify || task.Conversation.Status != "progress" || task.Goal != "验证发版" {
		t.Fatal(task)
	}
	if h.validateTask(ctx, m, taskInput{TaskID: task.ID, TaskVersion: 1}) == nil {
		t.Fatal("watch attached to passive task")
	}
	run("u2", "再验证")
	if tasks(1).Version != 1 {
		t.Fatal("duplicate")
	}
	run("u3", "验证需确认")
	check := func(status string, version int, open int) {
		t.Helper()
		if task := tasks(1); task.Version != version {
			t.Fatal(task)
		}
		links, err := h.catalog.TaskMentions(ctx, m.SessionID, "验证")
		if err != nil || len(links) != 1 || links[0].Status != status {
			t.Fatal(links, err)
		}
		related, total, err := h.catalog.RelatedTasks(ctx, m.SessionID, o.SessionID, "open", 20, 0)
		if err != nil || total != open || len(related) != open || open > 0 && related[0].Status != status {
			t.Fatal(related, total, err)
		}
	}
	check("attention", 2, 1)
	overview := func(query string, count int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.handleMainAgent(w, httptest.NewRequest("GET", "/main-agent?view="+query, nil))
		var result struct {
			Data struct {
				Events []mainEvent
				Tasks  map[string][]workspace.MainTask
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Data.Events) != count || len(result.Data.Tasks) != count {
			t.Fatal(query, w.Body.String())
		}
		if count > 0 {
			e := result.Data.Events[0]
			if !e.Conversation || e.Target != o.SessionID || e.Review.TaskID != task.ID || e.Review.Notification != "" {
				t.Fatal(e)
			}
		}
	}
	window := "&since=" + time.Now().UTC().Add(-time.Hour).Format(time.RFC3339) + "&until=" + time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	overview("board"+window, 1)
	overview("board&since=2020-01-01T00:00:00Z&until=2020-01-02T00:00:00Z", 0)
	overview("usage"+window, 0)
	overview("attention", 1)
	overview("task&task_id="+task.ID, 1)
	if _, err := h.mainTaskDetails(ctx, m.SessionID, task.ID); err != nil {
		t.Fatal(err)
	}
	run("u4", "解决了")
	check("recorded", 3, 0)
	overview("attention", 0)
	if _, err := h.catalog.ManageMainTask(ctx, m.SessionID, task.ID, 3, "close"); err != nil {
		t.Fatal(err)
	}
	run("u5", "验证")
	check("closed", 4, 0)
	if _, err := h.catalog.ManageMainTask(ctx, m.SessionID, task.ID, 4, "reopen"); err != nil {
		t.Fatal(err)
	}
	check("progress", 5, 1)
	run("u6", "验证")
	check("attention", 6, 1)
	req := wire.RuntimeToolRequest{CallID: "correction", Arguments: json.RawMessage(fmt.Sprintf(`{"action":"revise","task_id":%q,"task_version":6,"task_title":"验证正式版","task_goal":"验证发布后的安装包并记录结果"}`, task.ID))}
	if _, err := h.updateMainTask(ctx, m, req); err != nil {
		t.Fatal(err)
	}
	check("progress", 7, 1)
	next := activityExcerpt{turnID: "next", localInput: true, directText: []string{"继续验证"}}
	next.ID, next.started = o.SessionID, time.Now()
	candidates := h.trackingCandidates(ctx, h.mainSettings(), next)
	if len(candidates) != 1 || candidates[0].Title != "验证正式版" {
		t.Errorf("revised candidate titles: %+v", candidates)
	}
	events, err := h.withConversationTasks(ctx, nil, "task", task.ID, time.Time{}, time.Time{})
	if err != nil || len(events) != 1 || events[0].Title != "验证正式版" {
		t.Errorf("revised conversation events: %+v, %v", events, err)
	}
	run("session_tool:test", "验证")
	patchMain(t, h, `{"tracking_enabled":false}`, 200)
	run("u7", "验证")
	check("progress", 7, 1)
	if calls.Load() != int32(len(output)) {
		t.Fatal(calls.Load())
	}
	if tr, err := h.catalog.TriggerHistory(ctx, m.SessionID, ""); err != nil || len(tr) != 0 {
		t.Fatal("real trigger", tr, err)
	}
	if _, err := h.catalog.SetSessionArchived(ctx, o.SessionID, true); err != nil {
		t.Fatal(err)
	}
	tasks(0)
	overview("board"+window, 0)
	if _, err := h.updateMainTask(ctx, m, req); err == nil {
		t.Error("archived conversation leaked through operation replay")
	}
	if _, err := h.catalog.ManageMainTask(ctx, m.SessionID, task.ID, 7, "close"); err == nil {
		t.Error("archived conversation accepted a stale user action")
	}
	if links, err := h.catalog.TaskMentions(ctx, m.SessionID, "验证"); err != nil || len(links) != 0 {
		t.Fatal(links, err)
	}
	patchMain(t, h, `{"tracking_enabled":true}`, 200)
	patchMain(t, h, `{"context_enabled":false}`, 200)
	if h.mainSettings().TrackingEnabled {
		t.Fatal("tracking stayed enabled")
	}
}

func TestTaskTitlePreservesCompleteText(t *testing.T) {
	const title = "为什么我明明是在当前对话里点了添加引用，回头一看，刚刚选中的那几条消息却全都跑到主助手的草稿里去了，原来的对话里一条也没有？"
	if !(taskInput{TaskTitle: title}).validPresentation() {
		t.Fatal("rejected a complete title")
	}
	a := activityExcerpt{Tracking: []trackingCandidate{}, directText: []string{"验证一下"}}
	_, task := parseTracking(a, "memory\nTRACK "+fmt.Sprintf(`{"task":0,"title":%q,"quote":"验证","status":"progress","summary":"待回归"}`, title))
	if task == nil || task.Goal != title {
		t.Fatalf("lost tracked title: %+v", task)
	}
}

func TestInvalidConversationSuggestion(t *testing.T) {
	a := activityExcerpt{Tracking: []trackingCandidate{}, directText: []string{"验证一下"}}
	for _, raw := range []string{`{}`, `not json`, `{"task":1,"quote":"验证","status":"progress","summary":"x"}`,
		`{"task":0,"title":"x","quote":"验证","status":"resolved","summary":"x"}`,
		`{"task":0,"title":"x","quote":"unrelated","status":"progress","summary":"x"}`,
		`{"task":0,"title":"x","quote":"验证","status":"progress","summary":"x","session_id":"other"}`,
		`{"task":0,"title":"x","quote":"验证","status":"verified","summary":"x"}`} {
		if body, task := parseTracking(a, "memory\nTRACK "+raw); body != "memory" || task != nil {
			t.Fatal(body, task)
		}
	}
}

// Exercise publication races against the real SQLite transaction using a
// paused local model response. The ordinary memory still has to be saved.
func TestConversationTrackingPublication(t *testing.T) {
	for _, mode := range []string{"disabled", "new-input", "dispatch", "close", "already-delegated", "no-inbox"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			var beforeReply func()
			var result string
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "TRACK {") == (mode == "already-delegated") {
					t.Error("wrong tracking eligibility")
				}
				n := calls.Add(1)
				if n == 1 && mode == "close" {
					result = `TRACK {"task":0,"title":"Fix bug","status":"progress","quote":"Fix","summary":"Pending"}`
				} else {
					if beforeReply != nil {
						beforeReply()
					}
					if mode == "close" {
						result = `TRACK {"task":1,"status":"resolved","quote":"Fix","summary":"All done"}`
					} else {
						result = `TRACK {"task":0,"title":"Fix bug","status":"progress","quote":"Fix","summary":"Pending"}`
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "memory\n"+result)
			}))
			defer srv.Close()
			h, m, o := mainFixture(t, srv.URL)
			patchMain(t, h, `{"context_enabled":true,"tracking_enabled":true}`, 200)
			watch := func() {
				_, _, err := h.catalog.CreateTrigger(ctx, workspace.Trigger{ID: "test-watch", SessionID: m.SessionID, WatchSessionID: o.SessionID, ExpiresAt: time.Now().Add(time.Hour)})
				if err != nil {
					t.Error(err)
				}
			}
			add := func(item session.DisplayItem) {
				if _, err := h.store.AppendDisplayItem(ctx, o.SessionID, item); err != nil {
					t.Error(err)
				}
			}
			send := func(id string) {
				t.Helper()
				add(session.DisplayItem{Type: session.DisplayItemUserMessage, ID: id, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "Fix after release"}})
				add(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: id}})
				if ok, err := h.summarizeNext(ctx, time.Now().Add(time.Minute)); !ok || err != nil {
					t.Fatal(ok, err)
				}
			}
			switch mode {
			case "already-delegated":
				watch()
			case "dispatch":
				beforeReply = watch
			case "disabled":
				beforeReply = func() {
					w := httptest.NewRecorder()
					h.handleMainSettings(w, httptest.NewRequest("PATCH", "/main-agent/settings", strings.NewReader(`{"tracking_enabled":false}`)))
					if w.Code != 200 {
						t.Error(w.Code)
					}
				}
			case "new-input":
				beforeReply = func() {
					add(session.DisplayItem{Type: session.DisplayItemUserMessage, ID: "new", Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "wait"}})
				}
			case "close":
				beforeReply = func() {
					_, err := h.catalog.ManageMainTask(ctx, m.SessionID, "task_chat_"+toolDigest(o.SessionID, "first")[:24], 1, "close")
					if err != nil {
						t.Error(err)
					}
				}
				send("first")
			}
			send("final")
			runs, err := h.catalog.ContextUsage(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			if err != nil || len(runs) != int(calls.Load()) || len(runs) == 0 {
				t.Fatal(runs, err)
			}
			rows, err := h.catalog.ConversationTasks(ctx, m.SessionID, workspace.ConversationTaskQuery{Session: o.SessionID})
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "no-inbox":
				if len(rows) != 1 || rows[0].Notify {
					t.Fatal(rows)
				}
			case "close":
				if len(rows) != 1 || rows[0].State != "closed" || rows[0].Version != 2 {
					t.Fatal(rows)
				}
			default:
				if len(rows) != 0 {
					t.Fatal(rows)
				}
			}
		})
	}
}
