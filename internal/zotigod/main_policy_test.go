package zotigod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestMainPolicySend(t *testing.T) {
	const auto, full, manual = agent.ApprovalPolicyAuto, agent.ApprovalPolicyBypass, agent.ApprovalPolicyManual
	type P = session.PromptConfig
	z := P{}
	custom := P{AgentInstructions: "a", ApprovalInstructions: "b", ReviewAllTools: true, Revision: 7}
	for _, tc := range []struct {
		name     string
		from, to agent.ApprovalPolicy
		a, b     P
		ok       bool
	}{
		{"auto_full", auto, full, z, z, false}, {"full_auto", full, auto, z, z, true},
		{"auto_auto", auto, auto, z, z, true}, {"full_full", full, full, z, z, true}, {"manual_manual", manual, manual, z, z, true},
		{"agent_instructions", auto, auto, z, P{AgentInstructions: "a"}, false},
		{"approval_instructions", full, full, z, P{ApprovalInstructions: "b"}, false},
		{"review_all", full, full, z, P{ReviewAllTools: true}, false},
		{"revision_only", auto, auto, z, P{Revision: 1}, false},
		{"stricter_prompt_mismatch", full, auto, z, P{AgentInstructions: "private"}, false},
		{"same_custom", auto, auto, custom, custom, true},
		{"legacy_empty", auto, "", z, z, true},
		{"full_manual", full, manual, z, z, true}, {"manual_full", manual, full, z, z, false},
		{"auto_manual", auto, manual, z, z, true}, {"manual_auto", manual, auto, z, z, false},
		{"both_different", auto, full, z, custom, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, m, d := mainFixture(t, "http://127.0.0.1:1")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if m.Stored.ApprovalPolicy != auto {
				t.Fatal("fresh main is not auto")
			}
			if m.WorkspaceID == d.WorkspaceID {
				t.Fatal("not cross-workspace")
			}
			m.Stored.ApprovalPolicy, m.Stored.PromptConfig = tc.from, tc.a
			d.Stored.ApprovalPolicy, d.Stored.PromptConfig = tc.to, tc.b
			for _, s := range []*session.Session{m.Stored, d.Stored} {
				if err := h.store.Put(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			if tc.to == "" {
				tc.to = auto
				s, e := h.store.Get(ctx, d.SessionID)
				if e != nil || s.ApprovalPolicy != auto {
					t.Fatal("expected auto after reload", e)
				}
			}
			if err := h.openMainAgent(ctx); err != nil {
				t.Fatal(err)
			}
			if s, err := h.store.Get(ctx, m.SessionID); err != nil || s.ApprovalPolicy != tc.from || s.PromptConfig != tc.a {
				t.Fatal("reopen changed policy", err)
			}
			h.workers.workers[m.SessionID] = newWorkerConnection(m.SessionID, m.Generation, nil, h.workers)
			for _, i := range []session.DisplayItem{
				{ID: "input", Type: session.DisplayItemUserMessage, Command: &session.DisplayCommand{Type: wire.CommandMessage, Text: "synthetic"}},
				{Type: session.DisplayItemTurnStarted, Turn: &session.DisplayTurn{ID: m.TurnID}},
			} {
				if _, err := h.store.AppendDisplayItem(ctx, m.SessionID, i); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.store.AppendDisplayItem(ctx, d.SessionID, session.DisplayItem{Type: session.DisplayItemTurnCompleted, Turn: &session.DisplayTurn{ID: "turn", Status: "completed"}}); err != nil {
				t.Fatal(err)
			}
			runtime, _ := h.registry.Get(d.SessionID)
			runtime.State = SessionStateRunning
			runtime.ApprovalPolicy = tc.to
			h.registry.Add(runtime)
			w := h.workers.workers[d.SessionID]
			ch := make(chan *wire.InputRequest, 1)
			if tc.ok {
				go func() {
					select {
					case <-ctx.Done():
						return
					case msg := <-w.sendCh:
						r := msg.InputRequest
						ch <- r
						if r == nil {
							return
						}
						cmd, err := sessionlog.AppendAcceptedInput(ctx, h.items, d.SessionID, r.Command)
						if err != nil {
							w.resolveInput(wire.InputResult{RequestID: r.RequestID, Error: err.Error()})
							return
						}
						w.resolveInput(wire.InputResult{RequestID: r.RequestID, Command: &cmd})
					}
				}()
			}
			args, _ := json.Marshal(map[string]string{"session_id": d.SessionID, "text": "synthetic"})
			req := wire.RuntimeToolRequest{Name: "send_session_message", Namespace: "zotigo", CallID: "send", TurnID: m.TurnID, Arguments: args}
			res, err := h.executeRuntimeTool(ctx, m.SessionID, m.Generation, req)
			if !tc.ok {
				if err == nil || !strings.Contains(err.Error(), "not dispatched") || (tc.a != tc.b && !strings.Contains(err.Error(), "prompt")) || (tc.a == tc.b && !strings.Contains(err.Error(), "approval")) {
					t.Fatalf("unexpected response %s %v", res, err)
				}
				if tc.b.AgentInstructions != "" && (!strings.Contains(err.Error(), "agent_instructions") || strings.Contains(err.Error(), "private")) {
					t.Fatalf("unexpected diagnostic: %v", err)
				}
				if len(w.sendCh) != 0 {
					t.Fatal("sent")
				}
				if rows, e := h.catalog.QueuedInputs(ctx, d.SessionID); e != nil || len(rows) != 0 {
					t.Fatal("queued", e)
				}
				return
			}
			if err != nil || !strings.Contains(res, "accepted") {
				t.Fatalf("%s %v", res, err)
			}
			r := <-ch
			if r == nil || !r.StartOnly || r.RequiredApprovalPolicy != tc.to || !r.RequirePromptRevision || r.RequiredPromptRevision != tc.b.Revision {
				t.Fatalf("constraints %+v", r)
			}
			if e := h.withDelegatedInput(ctx, d.SessionID, r.Command.ID, false, func(sessionToolOperation) error { return nil }); e != nil {
				t.Fatal(e)
			}
			m.Stored.ApprovalPolicy = full
			if tc.from == full {
				m.Stored.ApprovalPolicy = auto
			}
			if err := h.store.Put(ctx, m.Stored); err != nil {
				t.Fatal(err)
			}
			if e := h.withDelegatedInput(ctx, d.SessionID, r.Command.ID, false, func(sessionToolOperation) error { return nil }); e == nil || e.Error() != "delegated target policy changed" {
				t.Fatal("replay must reject policy drift", e)
			}
		})
	}
}
func TestMainPolicyCreate(t *testing.T) {
	for _, p := range []agent.ApprovalPolicy{agent.ApprovalPolicyAuto, agent.ApprovalPolicyBypass} {
		t.Run(string(p), func(t *testing.T) {
			h, m, d := mainFixture(t, "http://127.0.0.1:1")
			ctx := t.Context()
			m.Stored.ApprovalPolicy = p
			m.Stored.PromptConfig = session.PromptConfig{AgentInstructions: "synthetic", ApprovalInstructions: "test", ReviewAllTools: true, Revision: 8}
			if err := h.store.Put(ctx, m.Stored); err != nil {
				t.Fatal(err)
			}
			op := sessionToolOperation{TargetID: "sess_test_child", Input: sessionToolWriteInput{Title: "synthetic", WorkspaceID: d.WorkspaceID}}
			if err := h.createToolSession(ctx, m, op); err != nil {
				t.Fatal(err)
			}
			s, e := h.store.Get(ctx, op.TargetID)
			if e != nil || s.ApprovalPolicy != p || s.PromptConfig != m.Stored.PromptConfig {
				t.Fatal("inheritance failed", e)
			}
		})
	}
}

func TestMainPolicyCodexDefaultsAndSwitch(t *testing.T) {
	h, _ := newSessionToolFixture(t)
	h.mainWake = make(chan struct{}, 1)
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	patchMain(t, h, `{"initial_codex":`+testMainCodex+`,"enabled":true}`, 200)
	h.loadMainSettings()
	ctx := t.Context()
	id := "sess_main_agent"
	read := func(want agent.ApprovalPolicy) *session.Session {
		t.Helper()
		if err := h.openMainAgent(ctx); err != nil {
			t.Fatal(err)
		}
		m, e := h.store.Get(ctx, id)
		if e != nil || m == nil || m.Agent != "codex" || m.ApprovalPolicy != want {
			t.Fatalf("main policy want %q err=%v", want, e)
		}
		return m
	}
	old := triggerPolicy(read(agent.ApprovalPolicyAuto))
	if e := h.applyStoredApprovalPolicy(ctx, id, agent.ApprovalPolicyBypass); e != nil {
		t.Fatal(e)
	}
	h.loadMainSettings()
	if triggerPolicy(read(agent.ApprovalPolicyBypass)) == old {
		t.Fatal("old watch binding must not survive approval change")
	}
}
func TestMainPolicyRuntimePreservesFull(t *testing.T) {
	h, m, _ := mainFixture(t, "http://127.0.0.1:1")
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	ctx := t.Context()
	if e := h.applyStoredApprovalPolicy(ctx, m.SessionID, agent.ApprovalPolicyBypass); e != nil {
		t.Fatal(e)
	}
	for _, b := range []string{switchToCodex, `{"switch_runtime":{"agent":"zotigo","profile":"local"}}`} {
		patchMain(t, h, b, 200)
		s, e := h.store.Get(ctx, m.SessionID)
		if e != nil || s.ApprovalPolicy != agent.ApprovalPolicyBypass {
			t.Fatal("expected full", e)
		}
	}
}

func TestMainPolicyFirstEnable(t *testing.T) {
	h, _ := newSessionToolFixture(t)
	h.mainWake = make(chan struct{}, 1)
	h.runtimes = newRuntimeRegistry(nativeRuntimeAdapter{}, &fakeCodexRuntime{})
	patchMain(t, h, `{"enabled":true,"initial_approval_policy":"invalid"}`, 400)
	patchMain(t, h, `{"initial_codex":`+testMainCodex+`,"enabled":true,"initial_approval_policy":"bypass_permissions"}`, 200)
	h.loadMainSettings()
	if err := h.openMainAgent(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := "sess_main_agent"
	if m, e := h.store.Get(t.Context(), id); e != nil || m.ApprovalPolicy != agent.ApprovalPolicyBypass {
		t.Fatal("confirmed policy lost", e)
	}
	if e := h.applyStoredApprovalPolicy(t.Context(), id, agent.ApprovalPolicyAuto); e != nil {
		t.Fatal(e)
	}
	patchMain(t, h, `{"enabled":false}`, 200)
	patchMain(t, h, `{"enabled":true,"initial_approval_policy":"bypass_permissions"}`, 409)
	patchMain(t, h, `{"enabled":true}`, 200)
	if err := h.openMainAgent(t.Context()); err != nil {
		t.Fatal(err)
	}
	if m, e := h.store.Get(t.Context(), id); e != nil || m.ApprovalPolicy != agent.ApprovalPolicyAuto {
		t.Fatal("overwrote existing choice", e)
	}
}

func TestMainPolicyWatchTerminal(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		review, change, afterFire bool
		outcome                   session.DisplayItemType
	}{
		{"board_only", false, false, false, session.DisplayItemTurnCompleted},
		{"changed_before_finish", false, true, false, session.DisplayItemTurnCompleted},
		{"changed_before_review", true, true, false, session.DisplayItemTurnFailed},
		{"changed_after_fire", true, true, true, session.DisplayItemTurnInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review, change := tc.review, tc.change
			h, m, d := mainFixture(t, "http://127.0.0.1:1")
			ctx := t.Context()
			h.main.settings.ReviewEnabled = review
			handoff := followUpInput{taskInput: taskInput{TaskGoal: "test", Notify: true, NotifyWhen: "only if blocked"}, Title: "test", OnFire: "check", TTL: 3600, DeliveryMode: "queue"}
			tr, _, err := h.registerTrigger(ctx, m, wire.RuntimeToolRequest{CallID: "task"}, handoff, workspace.Trigger{WatchSessionID: d.SessionID, BoundCommandID: "input"})
			if err != nil {
				t.Fatal(err)
			}
			if change && !tc.afterFire {
				if err := h.applyStoredApprovalPolicy(ctx, m.SessionID, agent.ApprovalPolicyBypass); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.store.AppendDisplayItem(ctx, d.SessionID, session.DisplayItem{Type: tc.outcome, Turn: &session.DisplayTurn{ID: d.TurnID}}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				h.reconcileSessionWatches(ctx, d.SessionID)
			}
			if tc.afterFire {
				if err := h.applyStoredApprovalPolicy(ctx, m.SessionID, agent.ApprovalPolicyBypass); err != nil {
					t.Fatal(err)
				}
			}
			batch, e := h.catalog.NextReviewBatch(ctx, m.SessionID)
			if e != nil {
				t.Fatal(e)
			}
			if len(batch) > 0 {
				if e = h.processMainBatch(ctx, batch); e != nil {
					t.Fatal(e)
				}
			}
			saved, e := h.catalog.Trigger(ctx, tr.ID)
			if e != nil || saved.State != "fired" || saved.Review.State != "recorded" || saved.Review.Outcome != string(tc.outcome) || saved.Review.Calls != 0 || saved.Review.Notification == "pending" || saved.Review.SessionID != "" {
				t.Fatalf("review=%t change=%t state=%s receipt=%+v err=%v", review, change, saved.State, saved.Review, e)
			}
			if change && saved.Review.Error != "policy" {
				t.Fatal(saved.Review.Error)
			}
			patchMain(t, h, `{"review_enabled":true}`, 200)
			h.reconcileSessionWatches(ctx, d.SessionID)
			if batch, err := h.catalog.NextReviewBatch(ctx, m.SessionID); err != nil || len(batch) > 0 {
				t.Fatal("backfilled", err)
			}
			if sent, err := h.deliverMainNotification(ctx); err != nil || sent {
				t.Fatal("unexpected delivery", err)
			}
		})
	}
}

func TestMainPolicyLegacyAndScope(t *testing.T) {
	op := sessionToolOperation{Name: "send_message", SourceSessionID: "sess_main_agent", ApprovalPolicy: agent.ApprovalPolicyBypass}
	local := sessionToolCaller{SessionID: op.SourceSessionID, Stored: &session.Session{}}
	target := &session.Session{}
	target.ApprovalPolicy = agent.ApprovalPolicyAuto
	if err := op.bindTargetPolicy(local, target); err == nil {
		t.Fatal("unstarted legacy write gained access on retry")
	}
	if op.targetApproval() != op.ApprovalPolicy {
		t.Fatal("legacy records require equality")
	}
	for _, changed := range []sessionToolOperation{
		{Name: "send_message", SourceSessionID: "ordinary", ApprovalPolicy: op.ApprovalPolicy},
		{Name: "create_session", SourceSessionID: op.SourceSessionID, ApprovalPolicy: op.ApprovalPolicy},
		{Name: op.Name, SourceSessionID: op.SourceSessionID, ApprovalPolicy: op.ApprovalPolicy, Origin: &protocol.RequestContext{}},
	} {
		changed.AllowStricterTarget = true
		if changed.permitsApproval(sessionToolCaller{SessionID: changed.SourceSessionID, Stored: &session.Session{}}, agent.ApprovalPolicyAuto) {
			t.Fatal("unexpected authorization")
		}
	}
	op.AllowStricterTarget = true
	if op.permitsApproval(sessionToolCaller{SessionID: op.SourceSessionID, Stored: &session.Session{}}, "unknown") {
		t.Fatal("unknown target")
	}
}

func TestMainPolicyAdmissionAfterChannelBinding(t *testing.T) {
	h, _, target := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	runtime, _ := h.registry.Get(target.SessionID)
	runtime.State = SessionStateRunning
	h.registry.Add(runtime)
	target.Stored.Capabilities.ChannelManaged = true
	if err := h.store.Put(ctx, target.Stored); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	op := sessionToolOperation{ApprovalPolicy: target.Stored.ApprovalPolicy, PromptConfig: target.Stored.PromptConfig}
	constraints := op.inputConstraints()
	_, err := h.acceptSessionInputCommand(ctx, target.SessionID, "session_tool:turn:call", "delegate", nil, nil, "", false, true, &constraints)
	if !errors.Is(err, sessionlog.ErrInputPolicyMismatch) || len(h.workers.workers[target.SessionID].sendCh) != 0 {
		t.Fatal("channel-bound target admitted", err)
	}
}

func TestMainPolicyNotificationChoices(t *testing.T) {
	h, main, _ := mainFixture(t, "http://127.0.0.1:1")
	ctx := t.Context()
	register := func(id string, in taskInput) workspace.Trigger {
		t.Helper()
		tr, _, err := h.registerTrigger(ctx, main, wire.RuntimeToolRequest{CallID: id}, followUpInput{taskInput: in, Title: id, OnFire: "review", TTL: 3600, DeliveryMode: "queue"}, workspace.Trigger{})
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	check := func(tr workspace.Trigger, expected string) {
		t.Helper()
		receipt := h.taskReceipt(ctx, tr, map[string]any{})
		if receipt["notification_status"] != expected || (expected == "review_disabled" && receipt["notification_hint"] == nil) {
			t.Fatalf("want %s got %v", expected, receipt)
		}
	}
	check(register("silent", taskInput{}), "not_requested")
	check(register("all", taskInput{Notify: true}), "requested")
	group := register("first", taskInput{TaskKey: "group", Notify: false})
	check(register("second", taskInput{TaskKey: "group", Notify: true}), "not_requested")
	check(register("follow-up", taskInput{TaskID: group.Review.TaskID, TaskVersion: 1}), "not_requested")
	patchMain(t, h, `{"review_enabled":false}`, 200)
	tr := register("conditional", taskInput{Notify: true, NotifyWhen: "only if blocked"})
	check(tr, "review_disabled")
	patchMain(t, h, `{"review_enabled":true}`, 200)
	check(tr, "review_disabled")
	revise := func(version int, extra string) workspace.MainTask {
		t.Helper()
		args := fmt.Sprintf(`{"task_id":%q,"task_version":%d,"task_goal":"updated","action":"revise"%s}`, tr.Review.TaskID, version, extra)
		task, err := h.updateMainTask(ctx, main, wire.RuntimeToolRequest{CallID: args, Arguments: json.RawMessage(args)})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	for i, extra := range []string{"", `,"notify":true`} {
		next := revise(i+1, extra)
		if !next.Notify || next.NotifyWhen != "only if blocked" {
			t.Fatal(next)
		}
	}
	check(register("attached", taskInput{TaskID: tr.Review.TaskID, TaskVersion: 3}), "conditional")
	for _, condition := range []string{`""`, "null"} {
		args := fmt.Sprintf(`{"task_id":%q,"task_version":3,"action":"revise","task_goal":"updated","notify_when":%s}`, tr.Review.TaskID, condition)
		if _, err := h.updateMainTask(ctx, main, wire.RuntimeToolRequest{CallID: "invalid", Arguments: json.RawMessage(args)}); err == nil {
			t.Fatal("accepted empty condition")
		}
	}
	if next := revise(3, `,"notify":false`); next.Notify || next.NotifyWhen != "" {
		t.Fatal(next)
	}
}
