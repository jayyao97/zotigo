package codexworker

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/hooks"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

// fakeBGApp serves thread/backgroundTerminals/list from pages. fail decides
// per 1-based call whether the query fails.
type fakeBGApp struct {
	pages     [][]codexBackgroundTerminal
	fail      func(call int) bool
	listCalls int
}

func (f *fakeBGApp) Call(_ context.Context, method string, params any, result any) error {
	if method != "thread/backgroundTerminals/list" {
		return nil
	}
	f.listCalls++
	if f.fail != nil && f.fail(f.listCalls) {
		return errors.New("transient list failure")
	}
	cursor, _ := params.(map[string]any)["cursor"].(string)
	index := 0
	for i := range f.pages {
		if cursor == f.cursorAfter(i) {
			index = i + 1
		}
	}
	var data []codexBackgroundTerminal
	if index < len(f.pages) {
		data = f.pages[index]
	}
	var next *string
	if index+1 < len(f.pages) {
		value := f.cursorAfter(index)
		next = &value
	}
	raw, _ := json.Marshal(map[string]any{"data": data, "nextCursor": next})
	return json.Unmarshal(raw, result)
}

func (f *fakeBGApp) cursorAfter(page int) string { return "page" + strconv.Itoa(page+2) }

func (f *fakeBGApp) Notify(string, any) error { return nil }

type captureHookDispatcher struct{ events []hooks.Event }

func (c *captureHookDispatcher) Dispatch(_ context.Context, event hooks.Event) hooks.DispatchResult {
	c.events = append(c.events, event)
	return hooks.DispatchResult{}
}

func (c *captureHookDispatcher) postToolUse(itemID string) []hooks.Event {
	var out []hooks.Event
	for _, event := range c.events {
		if event.EventName == hooks.PostToolUse && event.Tool != nil && event.Tool.CallID == itemID {
			out = append(out, event)
		}
	}
	return out
}

type bgHarness struct {
	t      *testing.T
	rt     *Runtime
	app    *fakeBGApp
	store  zotigosession.Store
	writer *workerbase.Writer
	hooks  *captureHookDispatcher
}

func newBGHarness(t *testing.T, app *fakeBGApp) *bgHarness {
	t.Helper()
	store, err := zotigosession.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Put(context.Background(), &zotigosession.Session{Metadata: zotigosession.Metadata{ID: "sess_bg", Agent: "codex"}}); err != nil {
		t.Fatal(err)
	}
	h := &bgHarness{t: t, app: app, store: store, writer: workerbase.NewUnstartedWriter(nil, 64), hooks: &captureHookDispatcher{}}
	h.rt = &Runtime{
		cfg:             Config{Config: workerbase.Config{SessionID: "sess_bg"}},
		store:           store,
		writer:          h.writer,
		app:             app,
		threadID:        "thr_1",
		activeTurnID:    "turn_1",
		hooks:           h.hooks,
		messages:        make(map[string]string),
		toolNames:       make(map[string]string),
		toolArguments:   make(map[string]string),
		toolNativeNames: make(map[string]string),
	}
	return h
}

func (h *bgHarness) notify(method, params string) {
	h.t.Helper()
	if err := h.rt.HandleNotification(context.Background(), codexapp.Message{Method: method, Params: []byte(params)}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *bgHarness) startCommandAndCompleteTurn(itemID string) {
	h.t.Helper()
	h.notify("item/started", `{"threadId":"thr_1","turnId":"turn_1","item":{"id":"`+itemID+`","type":"commandExecution","command":"python3 watch.py"}}`)
	h.notify("turn/completed", `{"turn":{"id":"turn_1","status":"completed"}}`)
}

func (h *bgHarness) sync() {
	h.t.Helper()
	if err := h.rt.syncBackground(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

// reports drains the writer and returns every BackgroundTerminals message.
func (h *bgHarness) reports() [][]wire.BackgroundTerminal {
	var out [][]wire.BackgroundTerminal
	for len(h.writer.Queue()) > 0 {
		msg := <-h.writer.Queue()
		if msg.Type == wire.MessageBackgroundTerminals {
			out = append(out, msg.BackgroundTerminals.Terminals)
		}
	}
	return out
}

func (h *bgHarness) toolStatuses(itemID string) []string {
	h.t.Helper()
	items, _, err := h.store.ListDisplayItems(context.Background(), "sess_bg")
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, item := range items {
		for _, part := range item.Content {
			if part.Type != "tool_result" || part.ToolResult == nil || part.ToolResult.ToolCallID != itemID {
				continue
			}
			status := part.ToolResult.Text
			if fields, ok := part.ToolResult.JSON.(map[string]any); ok && fields["status"] != nil {
				status = fields["status"].(string)
			}
			out = append(out, status)
		}
	}
	return out
}

func TestBackgroundCommandOutlivesTurnAndReportsLateResultWithOriginalContext(t *testing.T) {
	// Two pages: the snapshot must be read completely in one pass.
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{
		{{ItemID: "exec-other", ProcessID: "4100"}},
		{{ItemID: "exec-1", ProcessID: "4200"}},
	}})
	h.startCommandAndCompleteTurn("exec-1")

	if h.app.listCalls != 2 {
		t.Fatalf("listCalls = %d, want one two-page pass", h.app.listCalls)
	}
	if got := h.toolStatuses("exec-1"); len(got) != 1 || got[0] != "background_running" {
		t.Fatalf("exec-1 results = %v, want [background_running]", got)
	}
	reports := h.reports()
	want := []wire.BackgroundTerminal{{ItemID: "exec-1", ProcessID: "4200", Verified: true}, {ItemID: "exec-other", ProcessID: "4100", Verified: true}}
	if len(reports) != 1 || !equalTerminals(reports[0], want) {
		t.Fatalf("reports = %#v, want %#v", reports, want)
	}

	// The command exits during the next turn; its hook keeps turn_1's context.
	h.rt.activeTurnID = "turn_2"
	h.app.pages = [][]codexBackgroundTerminal{{{ItemID: "exec-other", ProcessID: "4100"}}}
	h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"id":"exec-1","type":"commandExecution","status":"completed","exitCode":0,"aggregatedOutput":"WATCHER_DONE"}}`)

	if got := h.toolStatuses("exec-1"); len(got) != 2 || got[0] != "background_running" {
		t.Fatalf("exec-1 results = %v, want running then the real result", got)
	}
	events := h.hooks.postToolUse("exec-1")
	if len(events) != 1 || events[0].TurnID != "turn_1" || events[0].Tool.NativeName != "commandExecution" || events[0].Tool.Input == nil {
		t.Fatalf("late PostToolUse = %#v, want one event with turn_1 context", events)
	}
	reports = h.reports()
	if len(reports) != 1 || !equalTerminals(reports[0], []wire.BackgroundTerminal{{ItemID: "exec-other", ProcessID: "4100", Verified: true}}) {
		t.Fatalf("reports after exit = %#v", reports)
	}
}

func TestBackgroundFirstQueryFailureHoldsThenConfirmsRunningThenReclaims(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{
		pages: [][]codexBackgroundTerminal{{{ItemID: "exec-2", ProcessID: "77"}}},
		fail:  func(call int) bool { return call == 1 },
	})
	h.startCommandAndCompleteTurn("exec-2")

	if got := h.toolStatuses("exec-2"); len(got) != 1 || got[0] != "exit_status_unknown" {
		t.Fatalf("provisional result = %v", got)
	}
	if len(h.hooks.postToolUse("exec-2")) != 0 {
		t.Fatal("provisional result must not dispatch PostToolUse")
	}
	if reports := h.reports(); len(reports) != 1 || !equalTerminals(reports[0], []wire.BackgroundTerminal{{ItemID: "exec-2"}}) {
		t.Fatalf("reports = %#v, want one unverified hold", reports)
	}
	if !h.rt.hasLiveBackground() {
		t.Fatal("unverified command must be re-queried")
	}

	h.sync()
	if got := h.toolStatuses("exec-2"); len(got) != 2 || got[1] != "background_running" {
		t.Fatalf("results after recheck = %v, want running", got)
	}
	if reports := h.reports(); len(reports) != 1 || !equalTerminals(reports[0], []wire.BackgroundTerminal{{ItemID: "exec-2", ProcessID: "77", Verified: true}}) {
		t.Fatalf("reports after recheck = %#v", reports)
	}

	h.app.pages = nil
	h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"id":"exec-2","type":"commandExecution","status":"completed","exitCode":0,"aggregatedOutput":"done"}}`)
	if reports := h.reports(); len(reports) != 1 || len(reports[0]) != 0 {
		t.Fatalf("reports after exit = %#v, want empty set", reports)
	}
	if h.rt.hasLiveBackground() {
		t.Fatal("nothing should keep the worker alive after the exit")
	}
}

func TestBackgroundUnverifiedCommandIsReleasedAfterBoundedFailures(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{fail: func(int) bool { return true }})
	h.startCommandAndCompleteTurn("exec-3")
	for range maxBackgroundListMisses - 1 {
		if !h.rt.hasLiveBackground() {
			t.Fatal("released before the miss budget was spent")
		}
		h.sync()
	}
	if h.rt.hasLiveBackground() {
		t.Fatal("unverified command still held after persistent failures")
	}
	reports := h.reports()
	if len(reports) != 2 || len(reports[0]) != 1 || len(reports[1]) != 0 {
		t.Fatalf("reports = %#v, want hold then empty", reports)
	}
	if events := h.hooks.postToolUse("exec-3"); len(events) != 1 || events[0].Tool.Result == nil || events[0].Tool.Result.Status != "unknown" {
		t.Fatalf("PostToolUse = %#v, want one unknown result", events)
	}
}

func TestBackgroundUnverifiedCommandAbsentFromSnapshotIsFinal(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{fail: func(call int) bool { return call == 1 }})
	h.startCommandAndCompleteTurn("exec-4")
	h.sync()
	if h.rt.hasLiveBackground() {
		t.Fatal("command absent from a successful snapshot must be released")
	}
	if len(h.hooks.postToolUse("exec-4")) != 1 {
		t.Fatal("expected the final unknown PostToolUse")
	}
	if got := h.toolStatuses("exec-4"); len(got) != 1 {
		t.Fatalf("results = %v, want only the provisional unknown result", got)
	}
}

func TestBackgroundRunningCommandSurvivesTransientFailures(t *testing.T) {
	failing := false
	h := newBGHarness(t, &fakeBGApp{
		pages: [][]codexBackgroundTerminal{{{ItemID: "exec-5", ProcessID: "55"}}},
		fail:  func(int) bool { return failing },
	})
	h.startCommandAndCompleteTurn("exec-5")
	_ = h.reports()

	failing = true
	for range maxBackgroundListMisses + 2 {
		h.sync()
	}
	if !h.rt.hasLiveBackground() || len(h.reports()) != 0 {
		t.Fatal("quick failures alone must not release a running command")
	}
	failing = false
	h.sync()
	if h.rt.background["exec-5"].misses != 0 {
		t.Fatal("a successful query must reset the miss budget")
	}

	// Released only once both the miss budget and the grace period are spent.
	failing = true
	h.rt.background["exec-5"].lastSeen = time.Now().Add(-runningBackgroundGrace)
	for range maxBackgroundListMisses - 1 {
		h.sync()
	}
	if !h.rt.hasLiveBackground() {
		t.Fatal("released before the miss budget was spent")
	}
	h.sync()
	if h.rt.hasLiveBackground() {
		t.Fatal("running command still held after the miss budget and grace were spent")
	}
	if reports := h.reports(); len(reports) != 1 || len(reports[0]) != 0 {
		t.Fatalf("reports = %#v, want one empty set", reports)
	}
	if got := h.toolStatuses("exec-5"); len(got) != 2 || got[1] != "exit_status_unknown" {
		t.Fatalf("results = %v, want running then exit status not received", got)
	}

	// The late result still lands, with the original call context.
	h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"id":"exec-5","type":"commandExecution","status":"completed","exitCode":0,"aggregatedOutput":"done"}}`)
	if got := h.toolStatuses("exec-5"); len(got) != 3 {
		t.Fatalf("results = %v, want the real result last", got)
	}
	if events := h.hooks.postToolUse("exec-5"); len(events) != 1 || events[0].TurnID != "turn_1" {
		t.Fatalf("PostToolUse = %#v", events)
	}
}

func TestBackgroundRunningCommandAbsentFromSnapshotShowsUnknown(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{{{ItemID: "exec-7", ProcessID: "70"}}}})
	h.startCommandAndCompleteTurn("exec-7")
	h.app.pages = nil
	h.sync()
	if h.rt.hasLiveBackground() {
		t.Fatal("a command absent from a successful snapshot must not keep the worker alive")
	}
	if got := h.toolStatuses("exec-7"); len(got) != 2 || got[0] != "background_running" || got[1] != "exit_status_unknown" {
		t.Fatalf("results = %v, want running replaced by exit status not received", got)
	}
}

func TestBackgroundSnapshotTracksCommandsWithoutPendingTool(t *testing.T) {
	// The turn's own command A already exited; B from elsewhere still runs.
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{{{ItemID: "exec-B", ProcessID: "88"}}}})
	h.startCommandAndCompleteTurn("exec-A")
	reports := h.reports()
	if len(reports) != 1 || !equalTerminals(reports[0], []wire.BackgroundTerminal{{ItemID: "exec-B", ProcessID: "88", Verified: true}}) {
		t.Fatalf("reports = %#v, want B kept alive", reports)
	}
}

func TestBackgroundReportRetriesAfterFailedSend(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	// An unbuffered writer with no reader fails a send once ctx has ended.
	h.rt.writer = workerbase.NewUnstartedWriter(nil, 0)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	h.rt.trackBackground("exec-8", &backgroundCommand{state: backgroundRunning, processID: "80"})
	h.rt.reportBackground(cancelled)
	if !h.rt.needsBackgroundSync() || h.rt.backgroundReported != nil {
		t.Fatal("a failed send must not count as reported")
	}
	// The command exits while the daemon still has no report: the final
	// empty set must still be retried even though nothing is live.
	delete(h.rt.background, "exec-8")
	h.rt.reportBackground(cancelled)
	if h.rt.hasLiveBackground() || !h.rt.needsBackgroundSync() {
		t.Fatal("the undelivered empty set must keep the poll running")
	}

	h.rt.writer = h.writer
	h.sync()
	if reports := h.reports(); len(reports) != 1 || len(reports[0]) != 0 {
		t.Fatalf("reports = %#v, want the empty set delivered", reports)
	}
	if h.rt.needsBackgroundSync() {
		t.Fatal("nothing left to sync after delivery")
	}
}

func TestIdleWaitsForUndeliveredBackgroundReport(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{{{ItemID: "exec-9", ProcessID: "90"}}}})
	h.rt.activeTurnID = ""
	h.rt.commandSequence = 5
	h.rt.trackBackground("exec-9", &backgroundCommand{state: backgroundRunning, processID: "90", lastSeen: time.Now()})
	h.rt.backgroundReportPending = true // the turn's keepalive report timed out

	if err := h.rt.sendIdle(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if len(h.writer.Queue()) != 0 || !h.rt.needsBackgroundSync() {
		t.Fatal("Idle must wait until the daemon knows about live commands")
	}
	// A command applied meanwhile without a turn (approval policy change).
	h.rt.acknowledgeCommand(6)

	h.sync()
	var order []wire.MessageType
	for len(h.writer.Queue()) > 0 {
		msg := <-h.writer.Queue()
		order = append(order, msg.Type)
		if msg.Type == wire.MessageIdle && msg.Idle.CommandSequence != 6 {
			t.Fatalf("deferred Idle sequence = %d, want the latest 6", msg.Idle.CommandSequence)
		}
	}
	if len(order) != 2 || order[0] != wire.MessageBackgroundTerminals || order[1] != wire.MessageIdle {
		t.Fatalf("messages = %v, want keepalive report then Idle", order)
	}
	if h.rt.idleDeferred {
		t.Fatal("the Idle must not stay pending after delivery")
	}

	// A turn started meanwhile sends its own Idle; the held one is dropped.
	h.rt.backgroundReportPending = true
	if err := h.rt.sendIdle(context.Background(), 6); err != nil {
		t.Fatal(err)
	}
	h.rt.activeTurnID = "turn_2"
	h.rt.reportBackground(context.Background())
	for len(h.writer.Queue()) > 0 {
		if msg := <-h.writer.Queue(); msg.Type == wire.MessageIdle {
			t.Fatal("no Idle while a newer turn is active")
		}
	}
	if h.rt.idleDeferred {
		t.Fatal("the held Idle must be dropped once a turn started")
	}

	// Without live commands, Idle is never held back.
	h2 := newBGHarness(t, &fakeBGApp{})
	h2.rt.backgroundReportPending = true
	if err := h2.rt.sendIdle(context.Background(), 6); err != nil || len(h2.writer.Queue()) != 1 {
		t.Fatal("Idle must be sent when nothing needs protecting")
	}
}

func TestApprovalPolicyAfterDeferredIdleFlushRepublishesIdle(t *testing.T) {
	// Order reviewers reproduced: the keepalive report recovers and the
	// deferred Idle(5) is flushed before the approval policy (seq 6) applies.
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{{{ItemID: "exec-9", ProcessID: "90"}}}})
	h.rt.activeTurnID = ""
	h.rt.commandSequence = 5
	h.rt.trackBackground("exec-9", &backgroundCommand{state: backgroundRunning, processID: "90", lastSeen: time.Now()})
	h.rt.backgroundReportPending = true
	if err := h.rt.sendIdle(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	h.sync()
	if err := h.rt.handleCommand(context.Background(), wire.Command{ID: "policy-6", Sequence: 6, Type: wire.CommandApprovalPolicy, ApprovalPolicy: &wire.ApprovalPolicyCommandPayload{Policy: "bypass_permissions"}}, nil); err != nil {
		t.Fatal(err)
	}
	var idles []uint64
	for len(h.writer.Queue()) > 0 {
		if msg := <-h.writer.Queue(); msg.Type == wire.MessageIdle {
			idles = append(idles, msg.Idle.CommandSequence)
		}
	}
	if len(idles) == 0 || idles[len(idles)-1] != 6 {
		t.Fatalf("Idle sequences = %v, want the last one to be 6", idles)
	}
}

func TestReplayedApprovalPolicyDoesNotReportIdleBeforeQueuedMessage(t *testing.T) {
	policy := wire.Command{ID: "policy-6", Sequence: 6, Type: wire.CommandApprovalPolicy, ApprovalPolicy: &wire.ApprovalPolicyCommandPayload{Policy: "bypass_permissions"}}
	message := wire.Command{ID: "message-7", Sequence: 7, Type: wire.CommandMessage, Message: &wire.MessageCommandPayload{Text: "hi"}}
	idles := func(h *bgHarness) []uint64 {
		var out []uint64
		for len(h.writer.Queue()) > 0 {
			if msg := <-h.writer.Queue(); msg.Type == wire.MessageIdle {
				out = append(out, msg.Idle.CommandSequence)
			}
		}
		return out
	}

	alone := newBGHarness(t, &fakeBGApp{})
	alone.rt.activeTurnID = ""
	if err := alone.rt.applyQueuedCommand(context.Background(), []wire.Command{policy}, nil); err != nil {
		t.Fatal(err)
	}
	if got := idles(alone); len(got) != 1 || got[0] != 6 {
		t.Fatalf("policy alone: Idle = %v, want [6]", got)
	}

	withMessage := newBGHarness(t, &fakeBGApp{})
	withMessage.rt.activeTurnID = ""
	if err := withMessage.rt.applyQueuedCommand(context.Background(), []wire.Command{policy, message}, nil); err != nil {
		t.Fatal(err)
	}
	if got := idles(withMessage); len(got) != 0 {
		t.Fatalf("policy before a queued message: Idle = %v, want none", got)
	}
}

func TestCommandCompletedInItsTurnLeavesBackgroundTracking(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{{{ItemID: "exec-B", ProcessID: "11"}}}})
	h.notify("item/started", `{"threadId":"thr_1","turnId":"turn_1","item":{"id":"exec-B","type":"commandExecution","command":"make"}}`)
	h.sync() // a poll during the turn adopts the in-flight command
	if !h.rt.hasLiveBackground() {
		t.Fatal("fixture: poll should track the in-flight command")
	}
	h.app.pages = nil
	h.notify("item/completed", `{"threadId":"thr_1","turnId":"turn_1","item":{"id":"exec-B","type":"commandExecution","status":"completed","exitCode":0,"aggregatedOutput":"ok"}}`)
	if h.rt.hasLiveBackground() {
		t.Fatal("a command completed in its turn must leave background tracking")
	}
	h.sync()
	if got := h.toolStatuses("exec-B"); len(got) != 1 || got[0] != "completed" {
		t.Fatalf("results = %v, want only the real result", got)
	}
	if reports := h.reports(); len(reports) == 0 || len(reports[len(reports)-1]) != 0 {
		t.Fatalf("reports = %#v, want the set to end empty", reports)
	}
}

func TestGoneCommandListedAgainShowsRunning(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{pages: [][]codexBackgroundTerminal{{{ItemID: "exec-G", ProcessID: "33"}}}})
	h.startCommandAndCompleteTurn("exec-G")
	pages := h.app.pages
	h.app.pages = nil
	h.sync()
	h.app.pages = pages
	h.sync()
	if got := h.toolStatuses("exec-G"); len(got) != 3 || got[1] != "exit_status_unknown" || got[2] != "background_running" {
		t.Fatalf("results = %v, want running, unknown, running", got)
	}
	if !h.rt.hasLiveBackground() {
		t.Fatal("a command listed again must keep the worker alive")
	}
}

func TestBackgroundIncompletePaginationIsAQueryFailure(t *testing.T) {
	for name, next := range map[string]func(call int) string{
		"repeated cursor": func(int) string { return "same" },
		"page limit":      func(call int) string { return "page" + strconv.Itoa(call) },
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			app := rpcFunc(func(result any) error {
				calls++
				raw, _ := json.Marshal(map[string]any{"data": []any{}, "nextCursor": next(calls)})
				return json.Unmarshal(raw, result)
			})
			h := newBGHarness(t, &fakeBGApp{})
			h.rt.app = app
			if _, err := h.rt.listBackgroundTerminals(context.Background()); err == nil {
				t.Fatal("incomplete pagination returned a snapshot")
			}
		})
	}
}

type rpcFunc func(result any) error

func (f rpcFunc) Call(_ context.Context, _ string, _ any, result any) error { return f(result) }
func (f rpcFunc) Notify(string, any) error                                  { return nil }

func TestToolWithoutResultIsNotHeldWhenSnapshotSucceeds(t *testing.T) {
	h := newBGHarness(t, &fakeBGApp{})
	h.startCommandAndCompleteTurn("exec-6")
	if h.rt.hasLiveBackground() || len(h.reports()) != 0 {
		t.Fatal("a command absent from a successful snapshot must not be held")
	}
	if got := h.toolStatuses("exec-6"); len(got) != 1 || got[0] != "exit_status_unknown" {
		t.Fatalf("results = %v", got)
	}
	if len(h.hooks.postToolUse("exec-6")) != 1 {
		t.Fatal("expected PostToolUse for the unknown result")
	}
}

func equalTerminals(a, b []wire.BackgroundTerminal) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
