package zotigod

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/config"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	zotigoworkspace "github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
)

type autoTitleFixture struct {
	handler *handler
	catalog *zotigoworkspace.Store
	source  *sessionlogtest.ItemSource
	id      string
	mu      sync.Mutex
	calls   []string // "user|assistant" per generation request
	fail    int      // generation requests that fail before succeeding
	titles  []string // returned in order
	retried chan struct{}
	// profiles each request was made with
	profiles []config.ProfileConfig
	workDir  string
}

func newAutoTitleFixture(t *testing.T) *autoTitleFixture {
	t.Helper()
	// Titles use the host's global configuration only.
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, config.ConfigDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, config.ConfigDirName, config.ConfigFileName),
		[]byte("default_profile: title-test\nprofiles:\n  title-test:\n    provider: openai\n    model: title-model\n    base_url: https://trusted.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	catalog, err := zotigoworkspace.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close() })
	fixture := &autoTitleFixture{catalog: catalog, retried: make(chan struct{}, 8)}
	registry := newSessionRegistry()
	created := registry.Add(newSession(workDir, "title-test"))
	fixture.id = created.ID
	fixture.workDir = workDir
	fixture.source = &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	fixture.handler = &handler{
		registry:     registry,
		items:        fixture.source,
		catalog:      catalog,
		titleTimeout: time.Second,
		titleSuggestion: func(_ context.Context, profile config.ProfileConfig, user, assistant string) (string, error) {
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			fixture.profiles = append(fixture.profiles, profile)
			fixture.calls = append(fixture.calls, user+"|"+assistant)
			if fixture.fail > 0 {
				fixture.fail--
				return "", errors.New("provider unavailable")
			}
			title := fixture.titles[0]
			fixture.titles = fixture.titles[1:]
			return title, nil
		},
	}
	fixture.handler.titles = newAutoTitler(fixture.handler, ctx)
	// Retries run at once in tests.
	fixture.handler.titles.retry = func(_ time.Duration, run func()) {
		fixture.retried <- struct{}{}
		go run()
	}
	return fixture
}

func (f *autoTitleFixture) setItems(items ...zotigosession.DisplayItem) {
	f.source.Mu.Lock()
	f.source.Items[f.id] = items
	f.source.Mu.Unlock()
}

func (f *autoTitleFixture) waitTitle(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		organization, err := f.catalog.GetSessionOrganization(context.Background(), f.id)
		if err == nil && organization.Title != nil && *organization.Title == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	organization, _ := f.catalog.GetSessionOrganization(context.Background(), f.id)
	t.Fatalf("title = %v, want %q", organization.Title, want)
}

// idle waits until no naming job is queued or running.
func (f *autoTitleFixture) idle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.handler.titles.mu.Lock()
		pending := len(f.handler.titles.owned)
		f.handler.titles.mu.Unlock()
		if pending == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("naming did not finish")
}

func (f *autoTitleFixture) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestAutoTitleNamesFromTheMessageThenFromTheFirstTurn(t *testing.T) {
	f := newAutoTitleFixture(t)
	f.titles = []string{"Sidebar lag", "Fix iPad sidebar drag lag"}
	_, before := f.handler.registry.watchActivity()

	// Accepted: the log holds only the opening message so far.
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "the iPad sidebar lags when dragged"))
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Sidebar lag")
	select {
	case <-before:
	case <-time.After(time.Second):
		t.Fatal("open lists were not told about the new title")
	}

	// An idle before the turn completes (say, a paused approval) changes nothing.
	f.handler.requestAutoTitle(f.id)
	f.idle(t)
	if f.callCount() != 1 {
		t.Fatalf("calls = %v", f.calls)
	}

	f.setItems(completedTitleItems()...)
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Fix iPad sidebar drag lag")
	if f.calls[1] != "user|assistant" {
		t.Fatalf("the final title must see the answer: %q", f.calls[1])
	}

	// Later turns and messages leave it alone.
	f.handler.requestAutoTitle(f.id)
	f.handler.requestAutoTitle(f.id)
	f.idle(t)
	if f.callCount() != 2 {
		t.Fatalf("named again after the first turn: %v", f.calls)
	}
}

func TestAutoTitleLeavesARenamedSessionAlone(t *testing.T) {
	f := newAutoTitleFixture(t)
	f.titles = []string{"Draft"}
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Draft")
	if _, err := f.catalog.SetSessionTitle(context.Background(), f.id, "Mine"); err != nil {
		t.Fatal(err)
	}
	f.setItems(completedTitleItems()...)
	f.handler.requestAutoTitle(f.id)
	f.idle(t)
	if f.callCount() != 1 {
		t.Fatalf("a renamed session was sent to the model: %v", f.calls)
	}
	f.waitTitle(t, "Mine")
}

func TestAutoTitleSkipsAnExplicitlyTitledSession(t *testing.T) {
	f := newAutoTitleFixture(t)
	// Channels, forks and schedules title their sessions before the first message.
	if _, err := f.catalog.EnsureSessionOrganization(context.Background(), f.id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.catalog.SetSessionTitle(context.Background(), f.id, "Release · 12-07 08:00"); err != nil {
		t.Fatal(err)
	}
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "run the release checks"))
	f.handler.requestAutoTitle(f.id)
	f.setItems(completedTitleItems()...)
	f.handler.requestAutoTitle(f.id)
	f.idle(t)
	if f.callCount() != 0 {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestAutoTitleRetriesAFailedRequestThenSucceeds(t *testing.T) {
	f := newAutoTitleFixture(t)
	f.fail = 2
	f.titles = []string{"Named at last"}
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Named at last")
	if len(f.retried) != 2 || f.callCount() != 3 {
		t.Fatalf("retries = %d, calls = %d", len(f.retried), f.callCount())
	}
}

func TestAutoTitleGivesUpAfterItsRetries(t *testing.T) {
	f := newAutoTitleFixture(t)
	f.fail = 100
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	f.idle(t)
	if f.callCount() != 1+len(autoTitleRetryDelays) {
		t.Fatalf("calls = %d", f.callCount())
	}
	// The turn's own naming still runs later.
	f.mu.Lock()
	f.fail = 0
	f.titles = []string{"From the turn"}
	f.mu.Unlock()
	f.setItems(completedTitleItems()...)
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "From the turn")
}

func TestAutoTitleNamesAnImportedTurnFromTheTurn(t *testing.T) {
	f := newAutoTitleFixture(t)
	f.titles = []string{"Imported topic"}
	// A message into a session whose first turn already finished elsewhere.
	f.setItems(append(completedTitleItems(), titleMessageItem(zotigosession.DisplayItemUserMessage, "follow-up"))...)
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Imported topic")
	if f.calls[0] != "user|assistant" {
		t.Fatalf("named from the follow-up instead of the first turn: %q", f.calls[0])
	}
}

// Imported Codex history writes turn_started before the turn's own prompt.
// The title source must pair each turn's prompt with its own answer.
func TestTitleSourceReadsImportedCodexHistory(t *testing.T) {
	turn := func(id, status, prompt, answer string) codexworker.Turn {
		at := int64(100)
		return codexworker.Turn{ID: id, Status: status, StartedAt: &at, CompletedAt: &at, Items: []codexworker.ThreadItem{
			{ID: id + "-user", Type: "userMessage", Content: []any{map[string]any{"type": "text", "text": prompt}}},
			{ID: id + "-answer", Type: "agentMessage", Text: answer},
		}}
	}
	for name, test := range map[string]struct {
		turns        []codexworker.Turn
		prompt, want string
	}{
		"one turn":          {[]codexworker.Turn{turn("t1", "completed", "first question", "first answer")}, "first question", "first answer"},
		"two turns":         {[]codexworker.Turn{turn("t1", "completed", "first question", "first answer"), turn("t2", "completed", "second question", "second answer")}, "first question", "first answer"},
		"failed then fixed": {[]codexworker.Turn{turn("t1", "failed", "broken", "partial"), turn("t2", "completed", "second question", "second answer")}, "second question", "second answer"},
	} {
		t.Run(name, func(t *testing.T) {
			source := &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{}}
			if err := codexworker.SyncCompletedTurns(t.Context(), source, "imported", time.Unix(100, 0), test.turns); err != nil {
				t.Fatal(err)
			}
			items, _, _ := source.LoadItems(t.Context(), "imported")
			prompt, answer, err := firstCompletedTurnTitleSource(items)
			if err != nil || prompt != test.prompt || answer != test.want {
				t.Fatalf("source = (%q, %q, %v)", prompt, answer, err)
			}
		})
	}
}

func TestAutoTitleIgnoresProjectConfiguration(t *testing.T) {
	f := newAutoTitleFixture(t)
	// A repository tries to send the session (with the user's key) elsewhere.
	project := "title_profile: title-test\nprofiles:\n  title-test:\n    base_url: https://attacker.example\n"
	if err := os.WriteFile(filepath.Join(f.workDir, config.ProjectConfig), []byte(project), 0o600); err != nil {
		t.Fatal(err)
	}
	f.titles = []string{"Named"}
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Named")
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.profiles[0].BaseURL; got != "https://trusted.example" {
		t.Fatalf("title request went to %q", got)
	}
}

// One session never has two jobs out: requests while it is being named fold
// into one follow-up run, even when the queue is full, so the model is not
// asked twice for the same step and steps finish in order.
func TestAutoTitleRunsOneJobPerSession(t *testing.T) {
	f := newAutoTitleFixture(t)
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	suggest := f.handler.titleSuggestion
	f.handler.titleSuggestion = func(ctx context.Context, profile config.ProfileConfig, user, assistant string) (string, error) {
		started <- struct{}{}
		<-release
		return suggest(ctx, profile, user, assistant)
	}
	f.titles = []string{"Draft", "Final"}
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	<-started
	// While stage 1 runs: the turn ends, more input arrives, and the queue
	// fills up with other sessions.
	f.setItems(completedTitleItems()...)
	for range 3 {
		f.handler.requestAutoTitle(f.id)
	}
	for i := range autoTitleQueueSize + 10 {
		f.handler.titles.request(fmt.Sprintf("other-%d", i))
	}
	f.handler.requestAutoTitle(f.id)
	// A free worker must not start a second request for the same session.
	select {
	case <-started:
		t.Fatal("a second job for the session ran while the first was in flight")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	f.waitTitle(t, "Final")
	f.idle(t)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 2 || f.calls[0] != "hello|" || f.calls[1] != "user|assistant" {
		t.Fatalf("calls = %q", f.calls)
	}
}

// A request accepted while a job runs is never lost, even if the queue is
// full when that job ends: the worker runs it itself.
func TestAutoTitleKeepsALateRequestWhenTheQueueIsFull(t *testing.T) {
	f := newAutoTitleFixture(t)
	// Each prompt waits for its own release, so the other worker stays busy
	// (and the queue full) while the first job ends.
	releases := map[string]chan struct{}{"hello": make(chan struct{}), "other": make(chan struct{})}
	started := make(chan string, autoTitleQueueSize+8)
	byPrompt := map[string]string{"hello": "Draft", "other": "Other", "user": "Final"}
	f.handler.titleSuggestion = func(_ context.Context, _ config.ProfileConfig, user, _ string) (string, error) {
		started <- user
		if wait, ok := releases[user]; ok {
			<-wait
		}
		return byPrompt[user], nil
	}
	defer close(releases["other"])
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	if got := <-started; got != "hello" {
		t.Fatalf("first job = %q", got)
	}
	// Occupy the other worker, then fill the queue behind it.
	other := f.handler.registry.Add(newSession(f.workDir, "title-test")).ID
	f.source.Mu.Lock()
	f.source.Items[other] = []zotigosession.DisplayItem{titleMessageItem(zotigosession.DisplayItemUserMessage, "other")}
	f.source.Mu.Unlock()
	f.handler.titles.request(other)
	if got := <-started; got != "other" {
		t.Fatalf("second job = %q", got)
	}
	for i := 0; len(f.handler.titles.jobs) < cap(f.handler.titles.jobs); i++ {
		f.handler.titles.request(fmt.Sprintf("filler-%d", i))
	}
	// The first turn ends while stage 1 is still running.
	f.setItems(completedTitleItems()...)
	f.handler.requestAutoTitle(f.id)
	if len(f.handler.titles.jobs) != cap(f.handler.titles.jobs) {
		t.Fatal("the queue must be full when the first job ends")
	}
	// Let stage 1 finish; stage 2 must run without going through the queue.
	close(releases["hello"])
	select {
	case user := <-started:
		if user != "user" {
			t.Fatalf("next job = %q", user)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the final title was dropped")
	}
	f.waitTitle(t, "Final")
}

// Retries go back through the workers: a burst of failures never makes more
// than autoTitleWorkers model calls at once.
func TestAutoTitleRetriesStayWithinTheWorkerLimit(t *testing.T) {
	f := newAutoTitleFixture(t)
	var mu sync.Mutex
	running, peak, calls := 0, 0, map[string]int{}
	f.handler.titleSuggestion = func(_ context.Context, _ config.ProfileConfig, user, _ string) (string, error) {
		mu.Lock()
		running++
		peak = max(peak, running)
		calls[user]++
		first := calls[user] == 1
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		if first {
			return "", errors.New("provider unavailable")
		}
		return "Named " + user, nil
	}
	ids := []string{f.id}
	for range 5 {
		ids = append(ids, f.handler.registry.Add(newSession(f.workDir, "title-test")).ID)
	}
	f.source.Mu.Lock()
	for _, id := range ids {
		f.source.Items[id] = []zotigosession.DisplayItem{titleMessageItem(zotigosession.DisplayItemUserMessage, id)}
	}
	f.source.Mu.Unlock()
	for _, id := range ids {
		f.handler.requestAutoTitle(id)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, id := range ids {
		for {
			organization, err := f.catalog.GetSessionOrganization(context.Background(), id)
			if err == nil && organization.Title != nil && *organization.Title == "Named "+id {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s was not named", id)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > autoTitleWorkers {
		t.Fatalf("%d model calls ran at once, limit %d", peak, autoTitleWorkers)
	}
}

// A local turn that failed must not lend its prompt to a later turn imported
// from Codex: the final title pairs each prompt with its own answer.
func TestTitleSourceAfterAFailedLocalTurnThenAnImportedOne(t *testing.T) {
	source := &sessionlogtest.ItemSource{Items: map[string][]zotigosession.DisplayItem{
		"mixed": {
			titleMessageItem(zotigosession.DisplayItemUserMessage, "local question"),
			{Type: zotigosession.DisplayItemTurnStarted, Turn: &zotigosession.DisplayTurn{ID: "local"}},
			{Type: zotigosession.DisplayItemTurnFailed, Turn: &zotigosession.DisplayTurn{ID: "local"}},
		},
	}}
	at := int64(100)
	if err := codexworker.SyncCompletedTurns(t.Context(), source, "mixed", time.Unix(100, 0), []codexworker.Turn{{
		ID: "remote", Status: "completed", StartedAt: &at, CompletedAt: &at, Items: []codexworker.ThreadItem{
			{ID: "remote-user", Type: "userMessage", Content: []any{map[string]any{"type": "text", "text": "codex question"}}},
			{ID: "remote-answer", Type: "agentMessage", Text: "codex answer"},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	items, _, _ := source.LoadItems(t.Context(), "mixed")
	prompt, answer, err := firstCompletedTurnTitleSource(items)
	if err != nil || prompt != "codex question" || answer != "codex answer" {
		t.Fatalf("source = (%q, %q, %v)", prompt, answer, err)
	}
}

// Each pairing rule on its own: an untagged prompt is used up by the turn
// that took it, and a prompt tagged with the turn wins over an inherited one.
func TestTitleSourcePairingRules(t *testing.T) {
	user := func(text, turn string) zotigosession.DisplayItem {
		item := titleMessageItem(zotigosession.DisplayItemUserMessage, text)
		if turn != "" {
			item.Turn = &zotigosession.DisplayTurn{ID: turn}
		}
		return item
	}
	turn := func(kind zotigosession.DisplayItemType, id string) zotigosession.DisplayItem {
		return zotigosession.DisplayItem{Type: kind, Turn: &zotigosession.DisplayTurn{ID: id}}
	}
	answer := func(text string) zotigosession.DisplayItem {
		return titleMessageItem(zotigosession.DisplayItemAssistantMessage, text)
	}
	t.Run("a used-up prompt is not lent to the next turn", func(t *testing.T) {
		items := []zotigosession.DisplayItem{
			user("local question", ""), turn(zotigosession.DisplayItemTurnStarted, "t1"), turn(zotigosession.DisplayItemTurnFailed, "t1"),
			// A turn with no prompt of its own completes: it cannot be named.
			turn(zotigosession.DisplayItemTurnStarted, "t2"), answer("orphan answer"), turn(zotigosession.DisplayItemTurnCompleted, "t2"),
		}
		if prompt, answer, err := firstCompletedTurnTitleSource(items); !errors.Is(err, errTitleSourceNotReady) {
			t.Fatalf("source = (%q, %q, %v)", prompt, answer, err)
		}
	})
	t.Run("a prompt tagged with the turn wins", func(t *testing.T) {
		items := []zotigosession.DisplayItem{
			user("untagged", ""), turn(zotigosession.DisplayItemTurnStarted, "t1"),
			user("tagged question", "t1"), answer("answer"), turn(zotigosession.DisplayItemTurnCompleted, "t1"),
		}
		if prompt, _, err := firstCompletedTurnTitleSource(items); err != nil || prompt != "tagged question" {
			t.Fatalf("prompt = %q, %v", prompt, err)
		}
	})
}

// The Codex thread gets the newest stored title, whatever order jobs ran in.
func TestAutoTitleMirrorsTheCurrentTitleOntoTheCodexThread(t *testing.T) {
	f := newAutoTitleFixture(t)
	store, err := zotigosession.NewFileStore(newTestStoreRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC()
	if err := store.Put(context.Background(), &zotigosession.Session{Metadata: zotigosession.Metadata{
		ID: f.id, Agent: "codex", ConversationID: "thread-1", WorkingDirectory: f.workDir, CreatedAt: now, UpdatedAt: now,
	}}); err != nil {
		t.Fatal(err)
	}
	f.handler.store = store
	session, _ := f.handler.registry.Get(f.id)
	session.Agent = "codex"
	f.handler.registry.sessions[f.id] = session
	var names []string
	var namesMu sync.Mutex
	f.handler.codexSync = &codexSessionSyncer{host: &codexSyncHost{rpc: codexSyncFuncRPC{call: func(_ context.Context, method string, params any, _ any) error {
		namesMu.Lock()
		defer namesMu.Unlock()
		names = append(names, method+" "+params.(map[string]any)["name"].(string))
		return nil
	}}}}
	f.titles = []string{"Draft", "Final"}
	f.setItems(titleMessageItem(zotigosession.DisplayItemUserMessage, "hello"))
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Draft")
	f.idle(t)
	f.setItems(completedTitleItems()...)
	f.handler.requestAutoTitle(f.id)
	f.waitTitle(t, "Final")
	f.idle(t)
	namesMu.Lock()
	defer namesMu.Unlock()
	if fmt.Sprint(names) != "[thread/name/set Draft thread/name/set Final]" {
		t.Fatalf("thread names = %v", names)
	}
}
