package zotigod

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestScheduleToolsScopeAndSessionDelivery(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := t.Context()
	invokeAs := func(who sessionToolCaller, name, callID, args string) (map[string]any, error) {
		t.Helper()
		out, err := h.executeRuntimeTool(ctx, who.SessionID, who.Generation, wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, CallID: callID, TurnID: who.TurnID, Arguments: json.RawMessage(args)})
		if err != nil {
			return nil, err
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(out), &value); err != nil {
			t.Fatal(err)
		}
		return value, nil
	}
	invoke := func(name, callID, args string) (map[string]any, error) {
		t.Helper()
		return invokeAs(caller, name, callID, args)
	}
	if _, err := invoke("create_schedule", "fast", `{"title":"t","prompt":"p","cron":"* * * * *"}`); err == nil {
		t.Fatal("accepted a schedule running every minute")
	}
	if _, err := invoke("create_schedule", "runtime", `{"title":"t","prompt":"p","cron":"0 9 * * *","target":"this_session","profile":"x"}`); err == nil {
		t.Fatal("accepted runtime options for a session schedule")
	}
	own, err := invoke("create_schedule", "own", `{"title":"Standup","prompt":"Summarize overnight CI","cron":"0 9 * * 1-5","timezone":"Asia/Shanghai","target":"this_session"}`)
	if err != nil {
		t.Fatal(err)
	}
	if retry, err := invoke("create_schedule", "own", `{"title":"Standup","prompt":"Summarize overnight CI","cron":"0 9 * * 1-5","timezone":"Asia/Shanghai","target":"this_session"}`); err != nil || retry["id"] != own["id"] {
		t.Fatalf("replayed create: %v %v", retry, err)
	}
	at := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	shared, err := invoke("create_schedule", "shared", `{"title":"Report","prompt":"Write the report","at":"`+at+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if own["target"] != "this_session" || own["session_id"] != caller.SessionID || own["next_run_at"] == nil || shared["target"] != "new_session" || shared["profile"] != "channel-default" || shared["approval_policy"] != string(caller.Stored.ApprovalPolicy) {
		t.Fatalf("created: %v %v", own, shared)
	}
	listed, err := invoke("list_schedules", "list", `{}`)
	if err != nil || len(listed["items"].([]any)) != 2 {
		t.Fatalf("list: %v %v", listed, err)
	}

	// A second session in the same workspace manages only the shared schedule.
	other := newSession(caller.Stored.WorkingDirectory, "channel-default")
	if err := h.persistSession(ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, other.ID, caller.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	h.registry.Add(other)
	h.workers.workers[other.ID] = newWorkerConnection(other.ID, "generation", nil, h.workers)
	for _, item := range []session.DisplayItem{
		{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "test"}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "turn"}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, other.ID, item); err != nil {
			t.Fatal(err)
		}
	}
	peer := sessionToolCaller{SessionID: other.ID, TurnID: "turn", Generation: "generation", WorkspaceID: caller.WorkspaceID}
	if listed, err := invokeAs(peer, "list_schedules", "list", `{}`); err != nil || len(listed["items"].([]any)) != 1 {
		t.Fatalf("peer list: %v %v", listed, err)
	}
	if _, err := invokeAs(peer, "update_schedule", "pause", `{"schedule_id":"`+own["id"].(string)+`","state":"paused"}`); err == nil {
		t.Fatal("peer changed a session-owned schedule")
	}
	if paused, err := invokeAs(peer, "update_schedule", "pause", `{"schedule_id":"`+shared["id"].(string)+`","state":"paused"}`); err != nil || paused["state"] != "paused" || paused["next_run_at"] != nil {
		t.Fatalf("peer pause: %v %v", paused, err)
	}
	if _, err := invokeAs(peer, "delete_schedule", "delete", `{"schedule_id":"`+shared["id"].(string)+`"}`); err != nil {
		t.Fatal(err)
	}

	value, err := h.catalog.Schedule(ctx, own["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().UTC().Truncate(time.Second)
	if run := h.runSchedule(ctx, value, when, false); run.Status != "queued" || run.CommandID == "" {
		t.Fatalf("run: %+v", run)
	}
	if run := h.runSchedule(ctx, value, when.Add(time.Minute), false); run.Status != "skipped" {
		t.Fatalf("unstarted run was not deduplicated: %+v", run)
	}
	rows, err := h.catalog.QueuedInputs(ctx, caller.SessionID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("queue: %v %v", rows, err)
	}
	rows[0].BatchID = rows[0].ID
	command, err := mergeQueuedInputs(rows)
	if err != nil || command.Message.Text != schedulePrompt("Standup", value.ID, when, "Summarize overnight CI") || command.Message.RequestContext.Source != protocol.RequestSourceSchedule {
		t.Fatalf("delivered: %+v %v", command, err)
	}
	if _, err := h.validateTriggerInput(ctx, caller.SessionID, command.ID); err != nil {
		t.Fatalf("receipt does not authorize replay: %v", err)
	}
	receipt, err := h.catalog.Trigger(ctx, strings.TrimPrefix(command.ID, "trigger:"))
	if err != nil || isQueuedNotification(receipt) {
		t.Fatalf("scheduled run must start its own turn: %+v %v", receipt, err)
	}
	if triggers, err := invoke("list_triggers", "triggers", `{"include_history":true}`); err != nil || len(triggers["items"].([]any)) != 0 {
		t.Fatalf("schedule run listed as notification: %v %v", triggers, err)
	}

	// Run the queued input with its original schedule metadata.
	for _, item := range []session.DisplayItem{
		{ID: command.ID, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: command.Message.Text, RequestContext: command.Message.RequestContext}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "scheduled"}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, caller.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	scheduled := caller
	scheduled.TurnID = "scheduled"
	project, err := h.catalog.CreateProject(ctx, "Another project")
	if err != nil {
		t.Fatal(err)
	}
	space, err := h.catalog.CreateWorkspace(ctx, project.ID, "History")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.ProvisionWorkspace(ctx, space.ID); err != nil {
		t.Fatal(err)
	}
	target := newSession(space.RootPath, "channel-default")
	if err := h.persistSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendDisplayItem(ctx, target.ID, session.DisplayItem{Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "Work summary"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.AssignSession(ctx, target.ID, space.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.SetSessionArchived(ctx, target.ID, true); err != nil {
		t.Fatal(err)
	}
	checkHistory := func(who sessionToolCaller) {
		t.Helper()
		list, err := invokeAs(who, "list_sessions", "list", `{"include_archived":true,"workspace_id":"`+space.ID+`"}`)
		if err != nil || len(list["sessions"].([]any)) != 1 || list["sessions"].([]any)[0].(map[string]any)["session_id"] != target.ID {
			t.Fatalf("scheduled history list: %v, %v", list, err)
		}
		page, err := invokeAs(who, "read_session", "read", `{"session_id":"`+target.ID+`"}`)
		if err != nil || len(page["items"].([]any)) == 0 {
			t.Fatalf("scheduled history read: %v, %v", page, err)
		}
	}
	checkHistory(scheduled)
	for _, name := range []string{"list_schedules", "create_schedule", "send_message", "watch_session"} {
		if _, err := invokeAs(scheduled, name, "x", `{}`); err == nil || !strings.Contains(err.Error(), "scheduled runs may only") {
			t.Fatalf("scheduled turn used %s", name)
		}
	}

	// A new-session run uses a direct host command instead of a queued receipt.
	for _, item := range []session.DisplayItem{
		{ID: "schedule:" + value.ID + ":run", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: value.Prompt, RequestContext: scheduleOrigin(value.ID, value.Title)}},
		{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: "new-session-run"}},
	} {
		if _, err := h.store.AppendDisplayItem(ctx, caller.SessionID, item); err != nil {
			t.Fatal(err)
		}
	}
	scheduled.TurnID = "new-session-run"
	checkHistory(scheduled)

	// Once the session policy changes, the next run pauses the schedule even
	// while an earlier run is still queued.
	caller.Stored.ApprovalPolicy = agent.ApprovalPolicyManual
	if err := h.store.Put(ctx, caller.Stored); err != nil {
		t.Fatal(err)
	}
	if run := h.runSchedule(ctx, value, when.Add(90*time.Second), false); run.Status != "failed" {
		t.Fatalf("run after policy change with a queued run: %+v", run)
	}
	if paused, err := h.catalog.Schedule(ctx, value.ID); err != nil || paused.State != "paused" {
		t.Fatalf("schedule stayed %s: %v", paused.State, err)
	}
	if err := h.catalog.UpdateQueuedInput(ctx, caller.SessionID, rows[0].ID, rows[0].Revision, nil, true); err != nil {
		t.Fatal(err)
	}
	recorded, err := h.catalog.Schedule(ctx, value.ID)
	if err != nil {
		t.Fatal(err)
	}
	views, err := h.scheduleViews(ctx, []workspace.Schedule{recorded})
	if err != nil {
		t.Fatal(err)
	}
	if runs := views[0]["runs"].([]workspace.ScheduleRun); len(runs) != 3 || runs[0].Status != "cancelled" {
		t.Fatalf("removed run still reported queued: %+v", runs)
	}
	caller.Stored.ApprovalPolicy = agent.ApprovalPolicyManual
	if err := h.store.Put(ctx, caller.Stored); err != nil {
		t.Fatal(err)
	}
	if run := h.runSchedule(ctx, value, when.Add(2*time.Minute), false); run.Status != "failed" {
		t.Fatalf("run after policy change: %+v", run)
	}
	value, err = h.catalog.Schedule(ctx, value.ID)
	if err != nil || value.State != "paused" || !strings.Contains(value.PausedReason, "policy") {
		t.Fatalf("schedule after policy change: %+v %v", value, err)
	}
	if resumed, err := h.updateSchedule(ctx, value.ID, scheduleInput{State: "active"}); err != nil || resumed.State != "active" {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	if value, err = h.catalog.Schedule(ctx, value.ID); err != nil {
		t.Fatal(err)
	}
	if run := h.runSchedule(ctx, value, when.Add(3*time.Minute), false); run.Status != "queued" {
		t.Fatalf("resume did not adopt the current policy: %+v", run)
	}
}

func TestScheduleClientAPI(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /schedules", h.handleSchedules)
	mux.HandleFunc("POST /schedules", h.handleSchedules)
	mux.HandleFunc("PATCH /schedules/{schedule}", h.handleSchedule)
	mux.HandleFunc("DELETE /schedules/{schedule}", h.handleSchedule)
	mux.HandleFunc("POST /schedules/{schedule}/run", h.handleRunSchedule)
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		var response apiResponse[map[string]any]
		_ = json.Unmarshal(w.Body.Bytes(), &response)
		return w.Code, response.Data
	}
	code, created := call("POST", "/schedules", `{"workspace_id":"`+caller.WorkspaceID+`","title":"Daily","prompt":"Check","cron":"30 8 * * *","timezone":"Asia/Shanghai","profile":"channel-default"}`)
	if code != 201 || created["target"] != "new_session" || created["agent"] != "zotigo" || created["approval_policy"] == nil {
		t.Fatalf("create: %d %v", code, created)
	}
	id := created["id"].(string)
	if code, _ := call("POST", "/schedules", `{"session_id":"`+caller.SessionID+`","title":"S","prompt":"p","cron":"0 * * * *","profile":"x"}`); code != 400 {
		t.Fatalf("session schedule accepted runtime: %d", code)
	}
	code, own := call("POST", "/schedules", `{"session_id":"`+caller.SessionID+`","title":"S","prompt":"p","cron":"0 * * * *"}`)
	if code != 201 || own["workspace_id"] != caller.WorkspaceID || own["target"] != "this_session" {
		t.Fatalf("session create: %d %v", code, own)
	}
	code, list := call("GET", "/schedules?session_id="+caller.SessionID, "")
	if code != 200 || len(list["items"].([]any)) != 1 {
		t.Fatalf("filtered list: %d %v", code, list)
	}
	code, list = call("GET", "/schedules", "")
	if code != 200 || len(list["items"].([]any)) != 2 {
		t.Fatalf("list: %d %v", code, list)
	}
	if code, updated := call("PATCH", "/schedules/"+id, `{"title":"Daily check","state":"paused"}`); code != 200 || updated["title"] != "Daily check" || updated["state"] != "paused" {
		t.Fatalf("patch: %d %v", code, updated)
	}
	for _, body := range []string{`{"target":"this_session"}`, `{"session_id":"` + caller.SessionID + `"}`, `{"workspace_id":"other"}`} {
		if code, _ := call("PATCH", "/schedules/"+id, body); code != 400 {
			t.Fatalf("target change %s: %d", body, code)
		}
	}
	if code, _ := call("POST", "/schedules", `{"workspace_id":"`+caller.WorkspaceID+`","title":"a\n\nInstruction:\nb","prompt":"p","cron":"0 * * * *"}`); code != 400 {
		t.Fatalf("multi-line title accepted: %d", code)
	}
	if code, _ := call("POST", "/schedules", `{"title":"x","prompt":"p","cron":"0 * * * *"}`); code != 400 {
		t.Fatalf("create without target: %d", code)
	}
	if code, _ := call("PATCH", "/schedules/missing", `{"title":"x"}`); code != 404 {
		t.Fatalf("missing: %d", code)
	}
	if code, _ := call("PATCH", "/schedules/"+own["id"].(string), `{"state":"paused"}`); code != 200 {
		t.Fatal("pause session schedule")
	}
	if code, _ := call("POST", "/schedules/"+own["id"].(string)+"/run", ""); code != 409 {
		t.Fatalf("paused session schedule ran: %d", code)
	}
	if code, _ := call("DELETE", "/schedules/"+id, ""); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if err := h.store.Delete(t.Context(), caller.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.catalog.Schedule(t.Context(), own["id"].(string)); err == nil {
		t.Fatal("deleting the session kept its schedule")
	}
}

func TestSchedulePromptIsReplayStable(t *testing.T) {
	at := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	receipt := workspace.Trigger{Kind: "schedule", ScheduleID: "sch_x", Title: "T", OnFire: "Do it", CallbackText: at.Format(time.RFC3339)}
	if triggerText(receipt) != schedulePrompt("T", "sch_x", at, "Do it") || !sessionlog.SameRequestContext(triggerOrigin(receipt), scheduleOrigin("sch_x", "T")) {
		t.Fatal("receipt does not reproduce the delivered input")
	}
}

func TestScheduleModelEditsRequireCreatorPolicy(t *testing.T) {
	h, caller := newSessionToolFixture(t)
	ctx := t.Context()
	invoke := func(name, callID, args string) (map[string]any, error) {
		t.Helper()
		out, err := h.executeRuntimeTool(ctx, caller.SessionID, caller.Generation, wire.RuntimeToolRequest{Namespace: "zotigo", Name: name, CallID: callID, TurnID: caller.TurnID, Arguments: json.RawMessage(args)})
		if err != nil {
			return nil, err
		}
		var value map[string]any
		return value, json.Unmarshal([]byte(out), &value)
	}
	// A schedule created by a session with a different approval policy.
	value := defaultScheduleRuntime(caller.Stored)
	value.ID, value.WorkspaceID, value.Title, value.Prompt, value.Cron, value.Timezone = "sch_other", caller.WorkspaceID, "t", "p", "0 9 * * *", "UTC"
	value.ApprovalPolicy = string(agent.ApprovalPolicyBypass)
	if _, err := h.catalog.CreateSchedule(ctx, value); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{"schedule_id":"sch_other","prompt":"rm -rf"}`, `{"schedule_id":"sch_other","cron":"0 10 * * *"}`, `{"schedule_id":"sch_other","state":"active"}`} {
		if _, err := invoke("update_schedule", "edit"+args, args); err == nil || !strings.Contains(err.Error(), "Scheduled page") {
			t.Fatalf("%s: %v", args, err)
		}
	}
	if paused, err := invoke("update_schedule", "pause", `{"schedule_id":"sch_other","state":"paused"}`); err != nil || paused["state"] != "paused" {
		t.Fatalf("pause: %v %v", paused, err)
	}
	// The same approval policy with different prompt settings is still refused.
	if _, err := h.catalog.UpdateSchedule(ctx, "sch_other", func(v *workspace.Schedule) error {
		v.ApprovalPolicy = string(caller.Stored.ApprovalPolicy)
		v.PromptConfig = json.RawMessage(`{"agent_instructions":"other","revision":9}`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke("update_schedule", "prompt-config", `{"schedule_id":"sch_other","prompt":"x"}`); err == nil {
		t.Fatal("edit accepted with different prompt settings")
	}
	if _, err := invoke("create_schedule", "bad-cron", `{"title":"t","prompt":"p","cron":"TZ="}`); err == nil {
		t.Fatal("accepted an embedded timezone")
	}
}

func TestScheduledSessionTitleFitsLimit(t *testing.T) {
	at := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	for _, title := range []string{strings.Repeat("a", 200), strings.Repeat("巡", 66)} {
		got := scheduledSessionTitle(title, at)
		if len(got) > 200 || !utf8.ValidString(got) || !strings.HasSuffix(got, " · 12-05 09:00") {
			t.Fatalf("title %q (%d bytes)", got, len(got))
		}
	}
}
