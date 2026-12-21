package zotigod

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

type taskContinuationFixture struct {
	*handler
	main, child sessionToolCaller
	mu          sync.Mutex
	prompts     []string
	reply       string
	beforeReply func()
}

func continuationFixture(t *testing.T) *taskContinuationFixture {
	f := &taskContinuationFixture{reply: "NEEDS_USER\nWaiting for project choice"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Tools []any `json:"tools"`
		}
		if json.Unmarshal(body, &req) != nil || len(req.Tools) != 0 {
			t.Errorf("unexpected tools in continuation")
		}
		f.mu.Lock()
		f.prompts = append(f.prompts, string(body))
		raw, _ := json.Marshal(f.reply)
		beforeReply := f.beforeReply
		f.beforeReply = nil
		f.mu.Unlock()
		if beforeReply != nil {
			beforeReply()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":42}}\n\ndata: [DONE]\n\n", raw)
	}))
	t.Cleanup(server.Close)
	f.handler, f.main, f.child = mainFixture(t, server.URL)
	f.workers.Detach(f.child.SessionID)
	return f
}

func (f *taskContinuationFixture) dialogue(t *testing.T, id, user, reply string) uint64 {
	t.Helper()
	turn := &session.DisplayTurn{ID: id}
	var seq uint64
	for _, row := range []session.DisplayItem{
		{ID: id, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, TurnID: id, Text: user}},
		{Type: session.DisplayItemTurnStarted, Turn: turn},
		{Type: session.DisplayItemAssistantMessage, Turn: turn, Content: []session.DisplayContentPart{{Type: "reasoning", Text: "private reasoning"}, {Type: "text", Text: reply}}},
		{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: id, Status: "completed", LastAgentMessage: reply, Usage: &protocol.Usage{TotalTokens: 25}}},
	} {
		saved, err := f.store.AppendDisplayItem(t.Context(), f.child.SessionID, row)
		if err != nil {
			t.Fatal(err)
		}
		if row.Type == session.DisplayItemAssistantMessage {
			seq = saved.Sequence
		}
	}
	f.reconcileSessionWatches(t.Context(), f.child.SessionID)
	return seq
}

func (f *taskContinuationFixture) assign(t *testing.T, name string, in taskInput) workspace.Trigger {
	t.Helper()
	ctx := t.Context()
	id := "session_tool:" + toolDigest(f.main.SessionID, f.main.TurnID) + ":" + name
	tr, _, err := f.registerTrigger(ctx, f.main, wire.RuntimeToolRequest{CallID: name}, followUpInput{taskInput: in, Title: name, OnFire: "assess " + name, TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{WatchSessionID: f.child.SessionID, BoundCommandID: id})
	if err != nil {
		t.Fatal(err)
	}
	f.dialogue(t, id, "start "+name, "Please choose the project")
	batch, err := f.catalog.NextReviewBatch(ctx, f.main.SessionID)
	if err != nil || len(batch) != 1 {
		t.Fatal(err, batch)
	}
	if err = f.processMainBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	r := f.receipt(t, tr.ID)
	if r.State != "reviewed" || !r.Delegated {
		t.Fatalf("missing delegated result %+v", r)
	}
	return tr
}

func (f *taskContinuationFixture) receipt(t *testing.T, id string) *workspace.TriggerReview {
	t.Helper()
	tr, err := f.catalog.Trigger(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tr.Review
}

func (f *taskContinuationFixture) check(t *testing.T, want bool, response string) {
	t.Helper()
	f.mu.Lock()
	f.reply = response
	f.mu.Unlock()
	processed, err := f.processFollowups(t.Context(), time.Now().UTC().Add(time.Minute))
	if err != nil || processed != want {
		t.Fatalf("followup processed=%v want=%v err=%v", processed, want, err)
	}
}

func decision(seq uint64, quote, verdict, summary string, alert bool) string {
	return fmt.Sprintf(`{"updates":[{"assignment":1,"related":true,"sequence":%d,"evidence":%q,"verdict":%q,"all_met":%t,"summary":%q,"alert":%t}]}`, seq, quote, verdict, verdict == "verified", summary, alert)
}

func TestMainFollowupAfterLocalReply(t *testing.T) {
	f := continuationFixture(t)
	tr := f.assign(t, "ticket", taskInput{TaskGoal: "create ticket and install skill", Acceptance: "ticket readback and installation check"})
	seq := f.dialogue(t, "local", "use project B", "ticket readback confirmed")
	f.check(t, true, decision(seq, "readback confirmed", "partial", "ticket created, installation pending", true))
	if r := f.receipt(t, tr.ID); r.Verdict != "partial" {
		t.Fatalf("after user continuation verdict=%s (want partial), review calls=%d", r.Verdict, len(f.prompts))
	}
	f.check(t, false, "")
	seq = f.dialogue(t, "next", "now finish installing the skill", "skill v2 installed and test passed")
	f.check(t, true, decision(seq, "test passed", "verified", "ticket created and skill verified", true))
	r := f.receipt(t, tr.ID)
	if r.Verdict != "verified" || r.Followup == nil || r.Followup.PreviousVerdict != "needs_user" || r.Followup.TurnID != "next" || r.Followup.Sequence != seq || r.Notification != "" || len(f.prompts) != 3 {
		t.Fatalf("result %+v calls=%d", r, len(f.prompts))
	}
	if !strings.Contains(f.prompts[2], "ticket readback and installation check") || !strings.Contains(f.prompts[2], "installation pending") || strings.Contains(f.prompts[2], "private reasoning") {
		t.Fatal("wrong scope")
	}
	f.dialogue(t, "other", "unrelated", "other result")
	f.check(t, false, "")
}

func TestFollowupNotificationPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                                              string
		notify, conditional, alert, readBefore, readLater bool
		want                                              string
	}{
		{name: "silent", alert: true},
		{name: "conditional-negative", notify: true, conditional: true, want: "suppressed"},
		{name: "conditional-positive", notify: true, conditional: true, alert: true, want: "delivered"},
		{name: "seen", notify: true, readBefore: true, want: "suppressed"},
		{name: "seen-before-delivery", notify: true, readLater: true, want: "suppressed"},
		{name: "seen-then-manual-unread", notify: true, readBefore: true, want: "suppressed"},
		{name: "seen-then-new-turn", notify: true, readLater: true, want: "suppressed"},
		{name: "seen-before-coalescing", notify: true, readBefore: true, want: "suppressed"},
		{name: "unread", notify: true, want: "delivered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := continuationFixture(t)
			f.reply = "BLOCKED\nMissing project"
			input := taskInput{Notify: tc.notify, TaskGoal: "verify ticket"}
			if tc.conditional {
				input.NotifyWhen = "only after verification"
				f.reply = "BLOCKED\nNO_ALERT\nMissing project"
			}
			tr := f.assign(t, "ticket", input)
			// The original notice and a later result use distinct delivery identities.
			if _, err := f.deliverMainNotification(ctx); err != nil {
				t.Fatal(err)
			}
			original := f.receipt(t, tr.ID)
			markRead := func() {
				store := f.store.(*session.FileStore)
				state, err := store.SessionReadState(ctx, f.child.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = store.SetSessionReadState(ctx, f.child.SessionID, &state.Version); err != nil {
					t.Fatal(err)
				}
			}
			seq := f.dialogue(t, "reply", "B", "verification succeeded")
			if tc.readBefore {
				markRead()
			}
			if tc.name == "seen-then-manual-unread" {
				if _, err := f.store.(*session.FileStore).SetSessionReadState(ctx, f.child.SessionID, nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "seen-before-coalescing" {
				f.dialogue(t, "other", "weather", "rainy")
			}
			f.check(t, true, decision(seq, "verification succeeded", "verified", "New evidence verified", tc.alert))
			if tc.readLater {
				markRead()
			}
			if tc.name == "seen-then-new-turn" {
				f.dialogue(t, "other", "weather", "rainy")
			}
			if err := f.catalog.Close(); err != nil {
				t.Fatal(err)
			}
			catalog, err := workspace.Open(f.sessionStoreRoot())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = catalog.Close() }()
			f.catalog = catalog
			for range 2 {
				if _, err = f.deliverMainNotification(ctx); err != nil {
					t.Fatal(err)
				}
				f.check(t, false, "")
			}
			r := f.receipt(t, tr.ID)
			if r.Followup == nil || r.Followup.PreviousVerdict != "blocked" || r.Notification != tc.want || r.SessionID != original.SessionID || r.Followup.SessionID == original.SessionID || r.Verdict != "verified" || len(f.prompts) != 2 {
				t.Fatalf("result %+v", r)
			}
			rows, _, err := f.items.LoadItems(ctx, f.main.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, row := range rows {
				if reviewMessageText(row) == "New evidence verified" {
					n++
					if row.Type != session.DisplayItemAssistantMessage {
						t.Fatal("woke agent")
					}
				}
			}
			want := 0
			if tc.want == "delivered" {
				want = 1
			}
			if n != want {
				t.Fatalf("got %d reports, want %d", n, want)
			}
		})
	}
}

func TestFollowupDirectExchangeBoundary(t *testing.T) {
	c := workspace.FollowupCandidate{After: 2, Sequence: 6, Trigger: workspace.Trigger{Review: &workspace.TriggerReview{TargetTurn: "delegated"}}}
	turn := &session.DisplayTurn{ID: "local"}
	// Native inputs can precede their assigned turn ID.
	rows := []session.DisplayItem{
		{Sequence: 3, ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "verify"}},
		{Sequence: 4, Type: session.DisplayItemTurnStarted, Turn: turn},
		{Sequence: 5, Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "passed"}}},
		{Sequence: 6, Type: session.DisplayItemTurnCompleted, Turn: turn},
	}
	if got := followupDialogue(rows, c); len(got) != 1 || got[0].id != "local" || got[0].terminal != 6 {
		t.Fatal(got)
	}
	for _, kind := range []string{"incomplete", "failed", "interrupted", "channel", "schedule", "mismatch", "page", "old"} {
		modified := append([]session.DisplayItem(nil), rows...)
		cmd := *rows[0].Command
		modified[0].Command = &cmd
		switch kind {
		case "incomplete":
			modified = modified[:3]
		case "failed":
			modified[3].Type = session.DisplayItemTurnFailed
		case "interrupted":
			modified[3].Type = session.DisplayItemTurnInterrupted
		case "channel":
			cmd.RequestContext = &protocol.RequestContext{Source: "channel"}
		case "schedule":
			modified[0].ID = "schedule:123"
		case "mismatch":
			modified[2].Turn = &session.DisplayTurn{ID: "wrong"}
		case "page":
			modified = modified[1:]
		case "old":
			modified[0].Sequence = 2
		}
		if got := followupDialogue(modified, c); len(got) != 0 {
			t.Fatal(kind, got)
		}
	}
}

func TestFollowupTerminalCorrections(t *testing.T) {
	c := workspace.FollowupCandidate{Sequence: 5, Trigger: workspace.Trigger{Review: &workspace.TriggerReview{}}}
	turn := &session.DisplayTurn{ID: "current"}
	rows := []session.DisplayItem{
		{Sequence: 1, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "check"}},
		{Sequence: 2, Type: session.DisplayItemTurnStarted, Turn: turn},
		{Sequence: 3, Type: session.DisplayItemAssistantMessage, Content: []session.DisplayContentPart{{Type: "text", Text: "passed"}}},
		{Sequence: 4, Type: session.DisplayItemTurnCompleted, Turn: turn},
		{Sequence: 5, Type: session.DisplayItemTurnFailed, Turn: turn},
	}
	if got := followupDialogue(rows, c); len(got) != 0 {
		t.Fatal("stale success", got)
	}
	rows[4].Type = session.DisplayItemTurnCompleted
	if got := followupDialogue(rows, c); len(got) != 1 || got[0].terminal != 4 {
		t.Fatal("correction reopened notice", got)
	}
	rows[3].Turn = &session.DisplayTurn{ID: "previous"}
	if got := followupDialogue(rows, c); len(got) != 1 || got[0].terminal != 5 {
		t.Fatal("unrelated correction lost reply", got)
	}
}

func TestFollowupIndependentCitations(t *testing.T) {
	a := followupAssignment{candidate: workspace.FollowupCandidate{Trigger: workspace.Trigger{Review: &workspace.TriggerReview{}}}}
	for _, seq := range []uint64{6, 10} {
		a.turns = append(a.turns, followupTurn{reply: reviewMessage{Text: "installed", Sequence: seq}})
	}
	parse := func(seq uint64, quote string) (map[int]followupDecision, error) {
		one := decision(6, "installed", "verified", "first", false)
		two := strings.Replace(decision(seq, quote, "verified", "second", false), `"assignment":1`, `"assignment":2`, 1)
		return parseFollowups(strings.TrimSuffix(one, "]}")+","+strings.TrimPrefix(two, `{"updates":[`), []followupAssignment{a, a})
	}
	if got, err := parse(10, "installed"); err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	if got, err := parse(6, "installed"); err == nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := parse(10, "wrong"); err != nil || len(got) != 1 || got[0].Summary != "first" {
		t.Fatal(got, err)
	}
}

func TestFollowupUnrelatedAndNoEvidence(t *testing.T) {
	f := continuationFixture(t)
	tr := f.assign(t, "ticket", taskInput{TaskGoal: "create ticket"})
	ctx := t.Context()
	f.dialogue(t, "reply", "ticket already done", "")
	f.check(t, true, "")
	f.dialogue(t, "trigger:123", "automatic action", "verified")
	f.check(t, true, "")
	f.dialogue(t, "session_tool:other", "new assignment", "verified")
	f.check(t, true, "")
	if len(f.prompts) != 1 {
		t.Fatal("reviewed automation or user text alone")
	}
	f.dialogue(t, "user", "what is the weather", "sunny")
	if ran, err := f.processFollowups(ctx, time.Now().UTC()); ran || err != nil {
		t.Fatal("no quiet window", ran, err)
	}
	f.check(t, true, `{"updates":[]}`)
	f.check(t, false, "")
	for i, wrong := range []string{"user", "wrong quote", "not all", "ambiguous", "duplicate", "malformed"} {
		seq := f.dialogue(t, fmt.Sprint(i), "claimed done", "investigating")
		update := decision(seq, "investigating", "verified", "done", true)
		switch wrong {
		case "user":
			update = decision(seq-2, "claimed done", "verified", "done", true)
		case "wrong quote":
			update = decision(seq, "invented", "verified", "done", true)
		case "not all":
			update = strings.Replace(update, `"all_met":true`, `"all_met":false`, 1)
		case "ambiguous":
			update = strings.Replace(update, `"related":true`, `"related":false`, 1)
		case "duplicate":
			update = strings.TrimSuffix(update, "]}") + "," + strings.TrimPrefix(update, `{"updates":[`)
		case "malformed":
			update = "VERIFIED\nLooks good"
		}
		f.check(t, true, update)
		if r := f.receipt(t, tr.ID); r.Verdict != "needs_user" || r.Followup != nil || r.Notification != "" {
			t.Fatalf("%s changed review %+v", wrong, r)
		}
	}
	if len(f.prompts) != 8 {
		t.Fatalf("unexpected calls %d", len(f.prompts))
	}
}

func TestFollowupAssociatesOneOfSeveralAndLatestVersion(t *testing.T) {
	f := continuationFixture(t)
	ctx := t.Context()
	a := f.assign(t, "install", taskInput{TaskGoal: "install local skill"})
	b := f.assign(t, "ticket", taskInput{TaskGoal: "create item"})
	seq := f.dialogue(t, "direct", "finish install", "skill was installed")
	candidates, err := f.catalog.NextFollowups(ctx, f.main.SessionID, time.Time{}, time.Now().Add(time.Minute))
	if err != nil || len(candidates) != 2 {
		t.Fatal(err, candidates)
	}
	selected := 1
	if candidates[0].Trigger.ID != a.ID {
		selected = 2
	}
	reply := strings.Replace(decision(seq, "skill was installed", "verified", "installed", false), `"assignment":1`, fmt.Sprintf(`"assignment":%d`, selected), 1)
	f.check(t, true, reply)
	if len(f.prompts) != 3 || f.receipt(t, a.ID).Verdict != "verified" || f.receipt(t, b.ID).Verdict != "needs_user" {
		t.Fatal("crossed assignments or repeated calls")
	}
	revise := func(tr workspace.Trigger, action string) workspace.MainTask {
		req := wire.RuntimeToolRequest{CallID: action, Arguments: json.RawMessage(fmt.Sprintf(`{"action":%q,"task_id":%q,"task_version":1,"task_goal":"revised ticket","acceptance":"new readback criterion"}`, action, tr.Review.TaskID))}
		next, err := f.updateMainTask(ctx, f.main, req)
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	revise(a, "revise")
	w := httptest.NewRecorder()
	f.handleMainAgent(w, httptest.NewRequest("GET", "/main-agent?view=attention", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "skill was installed") {
		t.Fatal("old evidence in revised task attention", w.Body)
	}
	next := revise(b, "revise")
	f.dialogue(t, "new", "now create item", "done")
	f.check(t, false, "")
	f.reply = "BLOCKED\nMissing readback"
	fresh := f.assign(t, "revised", taskInput{TaskID: next.ID, TaskVersion: next.Version})
	seq = f.dialogue(t, "verify", "confirm readback", "new ticket verified")
	f.check(t, true, decision(seq, "new ticket verified", "verified", "checked", false))
	if !strings.Contains(f.prompts[len(f.prompts)-1], "new readback criterion") || f.receipt(t, b.ID).Verdict != "needs_user" || f.receipt(t, fresh.ID).Verdict != "verified" {
		t.Fatal("failed revision isolation")
	}
}

func TestFollowupWithdrawOneDuringSharedReview(t *testing.T) {
	f := continuationFixture(t)
	ctx := t.Context()
	a := f.assign(t, "install", taskInput{TaskGoal: "install skill"})
	b := f.assign(t, "ticket", taskInput{TaskGoal: "create ticket"})
	seq := f.dialogue(t, "direct", "finish both", "skill installed and ticket created")
	candidates, err := f.catalog.NextFollowups(ctx, f.main.SessionID, time.Time{}, time.Now().Add(time.Minute))
	if err != nil || len(candidates) != 2 {
		t.Fatal(err, candidates)
	}
	f.mu.Lock()
	f.beforeReply = func() {
		req := wire.RuntimeToolRequest{CallID: "close-ticket", Arguments: json.RawMessage(fmt.Sprintf(`{"action":"close","task_id":%q,"task_version":1}`, b.Review.TaskID))}
		if _, err := f.updateMainTask(ctx, f.main, req); err != nil {
			t.Error(err)
		}
	}
	f.mu.Unlock()
	quotes := map[string]string{a.ID: "skill installed", b.ID: "ticket created"}
	var decisions []followupDecision
	for i, c := range candidates {
		quote := quotes[c.Trigger.ID]
		decisions = append(decisions, followupDecision{Assignment: i + 1, Related: true, Sequence: seq, Evidence: quote, Verdict: "verified", AllMet: true, Summary: quote})
	}
	reply, err := json.Marshal(map[string]any{"updates": decisions})
	if err != nil {
		t.Fatal(err)
	}
	f.check(t, true, string(reply))
	f.check(t, false, "")
	if got := f.receipt(t, a.ID).Verdict; got != "verified" {
		t.Fatalf("unaffected task lost its result: %s", got)
	}
	if f.receipt(t, b.ID).Followup != nil || len(f.prompts) != 3 {
		t.Fatal("closed task changed or request replayed")
	}
}

func TestFollowupRequiresCurrentConsentAndPolicy(t *testing.T) {
	f := continuationFixture(t)
	tr := f.assign(t, "task", taskInput{})
	f.dialogue(t, "input2", "please continue", "verified")
	f.handler.main.settings.ReviewEnabled = false
	f.check(t, false, "")
	f.handler.main.settings.ReviewEnabled = true
	f.handler.main.settings.ReviewSince = time.Now()
	f.check(t, false, "")
	f.handler.main.settings.ReviewSince = time.Time{}
	policy := agent.ApprovalPolicyAuto
	if f.main.Stored.ApprovalPolicy == policy {
		policy = agent.ApprovalPolicyBypass
	}
	if err := f.store.(*session.FileStore).UpdateApprovalPolicy(t.Context(), f.main.SessionID, policy, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.check(t, true, "")
	if len(f.prompts) != 1 || f.receipt(t, tr.ID).Verdict != "needs_user" {
		t.Fatal("reviewed without consent")
	}
}

func TestFollowupPreservesPendingCondition(t *testing.T) {
	f := continuationFixture(t)
	ctx := t.Context()
	f.reply = "BLOCKED\nALERT\nMissing project"
	tr := f.assign(t, "ticket", taskInput{Notify: true, NotifyWhen: "only when blocked", TaskGoal: "verify ticket"})
	busy := &session.DisplayTurn{ID: "busy"}
	appendMain := func(row session.DisplayItem) {
		t.Helper()
		if _, err := f.store.AppendDisplayItem(ctx, f.main.SessionID, row); err != nil {
			t.Fatal(err)
		}
	}
	appendMain(session.DisplayItem{ID: busy.ID, Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "other task"}})
	appendMain(session.DisplayItem{Type: session.DisplayItemTurnStarted, Turn: busy})
	seq := f.dialogue(t, "direct", "use project B", "ticket verified")
	if ok, err := f.deliverMainNotification(ctx); err != nil || ok {
		t.Fatal(ok, err)
	}
	f.check(t, false, "")
	if r := f.receipt(t, tr.ID); r.Notification != "pending" || r.Verdict != "blocked" || len(f.prompts) != 1 {
		t.Fatal(r)
	}
	appendMain(session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: busy})
	if ok, err := f.deliverMainNotification(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if r := f.receipt(t, tr.ID); r.Notification != "delivered" {
		t.Fatal(r)
	}
	f.check(t, true, decision(seq, "ticket verified", "verified", "all checks passed", false))
	if r := f.receipt(t, tr.ID); r.Notification != "suppressed" || r.Verdict != "verified" {
		t.Fatal(r)
	}
}

func TestFollowupSharedLargeDecision(t *testing.T) {
	f := continuationFixture(t)
	ctx := t.Context()
	a := f.assign(t, "part1", taskInput{Notify: true, TaskGoal: "check two parts"})
	b := f.assign(t, "part2", taskInput{TaskID: a.Review.TaskID, TaskVersion: 1})
	for range 2 {
		if _, err := f.deliverMainNotification(ctx); err != nil {
			t.Fatal(err)
		}
	}
	seq := f.dialogue(t, "direct", "verify both parts", "uniqueReadbackA and uniqueReadbackB")
	one := decision(seq, "uniqueReadbackA", "verified", "A"+strings.Repeat("a", 2000), false)
	two := strings.Replace(decision(seq, "uniqueReadbackB", "verified", "B"+strings.Repeat("b", 2000), false), `"assignment":1`, `"assignment":2`, 1)
	f.check(t, true, strings.TrimSuffix(one, "]}")+","+strings.TrimPrefix(two, `{"updates":[`))
	if len(f.prompts) != 3 || strings.Count(f.prompts[2], "uniqueReadbackA") != 1 {
		t.Fatal("repeated the dialogue")
	}
	for range 3 {
		if _, err := f.deliverMainNotification(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, tr := range []workspace.Trigger{a, b} {
		r := f.receipt(t, tr.ID)
		if r.Verdict != "verified" || r.Notification != "delivered" {
			t.Fatalf("result %s notice %s", r.Verdict, r.Notification)
		}
	}
	items, _, err := f.items.LoadItems(ctx, f.main.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, item := range items {
		if len(reviewMessageText(item)) == 2001 {
			n++
		}
	}
	if n != 2 {
		t.Fatal("colliding reports", n)
	}
}
