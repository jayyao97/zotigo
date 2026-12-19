package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/testutil/sessionlogtest"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

func TestMainContextChangesOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "memory"), 0700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "memory", "USER.md")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("old </main_reference>")
	b := prompt.NewUserContextBuilder(prompt.WithKeyedContext("base", "base", func(prompt.PromptContext) string { return "constant" }))
	ctx := workerbase.NewMainUserContext(b, dir, "")
	refs := []wire.MainReference{{Key: "task:1", Status: "waiting", Excerpt: "temporary"}, {Key: "session:2", Status: "through 42", Excerpt: "private"}}
	var prior *prompt.UserContextState
	step := func() (string, string, int) {
		t.Helper()
		ctx.Reset()
		excerpt, n := ctx.Prepare(wire.InputRequest{MainContext: refs}, prior, false)
		update, state, err := b.BuildUpdate(prompt.PromptContext{}, prior)
		if err != nil {
			t.Fatal(err)
		}
		prior = &state
		return update, excerpt, n
	}
	full, raw, n := step()
	if !strings.Contains(full, `update="full"`) || !strings.Contains(full, "old") || strings.Contains(full, "old </main_reference>") || strings.Contains(full, "private") || !strings.Contains(raw, "private") || n <= len(raw) {
		t.Fatalf("full=%q raw=%q bytes=%d", full, raw, n)
	}
	if delta, excerpt, n := step(); delta != "" || excerpt != "" || n != 0 {
		t.Fatalf("unchanged %q %q %d", delta, excerpt, n)
	}
	refs[0].Status = "recorded"
	write("new preference")
	delta, excerpt, _ := step()
	if !strings.Contains(delta, `update="delta"`) || !strings.Contains(delta, "recorded") || !strings.Contains(delta, "new preference") || strings.Contains(delta, "through 42") || strings.Contains(excerpt, "private") {
		t.Fatalf("%q %q", delta, excerpt)
	}
	refs[1].Requested = true
	if delta, excerpt, _ := step(); delta != "" || !strings.Contains(excerpt, "private") {
		t.Fatalf("explicit lookup %q %q", delta, excerpt)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	refs = nil
	removed, _, _ := step()
	if strings.Count(removed, "<context_removed ") != 3 || !strings.Contains(removed, "main:task:1") {
		t.Fatal(removed)
	}
	target := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(target, []byte("must not load"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if delta, _, _ := step(); delta != "" {
		t.Fatal(delta)
	}
}

func TestMainContextUnavailableIsNotDeletion(t *testing.T) {
	builder := prompt.NewUserContextBuilder()
	main := workerbase.NewMainUserContext(builder, t.TempDir(), "")
	refs := []wire.MainReference{{Key: "task:1", Status: "recorded", Excerpt: "result"}}
	req := wire.InputRequest{MainContext: refs}
	main.Prepare(req, nil, false)
	_, previous, err := builder.BuildFull(prompt.PromptContext{})
	if err != nil {
		t.Fatal(err)
	}
	main.Reset()
	update, after, err := builder.BuildUpdate(prompt.PromptContext{}, &previous)
	if err != nil || update != "" {
		t.Fatalf("non-local turn claimed deletion: %s %v", update, err)
	}
	gap := wire.InputRequest{MainContextGaps: map[string]bool{"task": true}}
	if raw, size := main.Prepare(gap, &after, false); raw != "" || size != 0 {
		t.Fatal("failed lookup sent an update")
	}
	update, retry, err := builder.BuildUpdate(prompt.PromptContext{}, &after)
	if err != nil || update != "" {
		t.Fatalf("failed lookup claimed deletion: %s %v", update, err)
	}
	if raw, size := main.Prepare(req, &retry, false); raw != "" || size != 0 {
		t.Fatalf("replayed unchanged excerpt %s (%d bytes)", raw, size)
	}
}

func TestManualCompactPreservesUnseenMainResults(t *testing.T) {
	builder := prompt.NewUserContextBuilder()
	main := workerbase.NewMainUserContext(builder, t.TempDir(), "")
	refs := []wire.MainReference{
		{Key: "task:1", Status: "waiting", Excerpt: "pending"},
		{Key: "session:2", Status: "through 42", Excerpt: "unchanged"},
	}
	req := wire.InputRequest{MainContext: refs}
	main.Prepare(req, nil, false)
	_, previous, err := builder.BuildFull(prompt.PromptContext{})
	if err != nil {
		t.Fatal(err)
	}
	refs[0].Status, refs[0].Excerpt = "recorded", "new result"
	if raw, size := main.Prepare(req, &previous, true); raw != "" || size != 0 {
		t.Fatal("manual compact sent a transient excerpt")
	}
	_, compacted, err := builder.BuildFull(prompt.PromptContext{})
	if err != nil {
		t.Fatal(err)
	}
	excerpt, _ := main.Prepare(req, &compacted, false)
	if !strings.Contains(excerpt, "new result") || strings.Contains(excerpt, "unchanged") {
		t.Fatalf("first turn after compact received %q", excerpt)
	}
	_, after, err := builder.BuildUpdate(prompt.PromptContext{}, &compacted)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, _ := main.Prepare(req, &after, false); duplicate != "" {
		t.Fatalf("duplicate %q", duplicate)
	}
}

func TestMainWorkerRestoresContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	provider := &workerPromptCaptureProvider{step: 1}
	const providerName = "test-main-restore"
	providers.Register(providerName, func(config.ProfileConfig) (providers.Provider, error) { return provider, nil })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.ProjectConfig), []byte(fmt.Sprintf("default_profile: test\nprofiles:\n  test:\n    provider: %s\n    model: test\n", providerName)), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewFileStore(newTestStoreRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, id := range []string{workerbase.MainSessionID, "sess_regular"} {
		sessionlogtest.PutStoredSession(t, store, id, dir)
		for i := range 2 {
			w, err := newWorkerRuntime(ctx, workerRuntimeConfig{SessionID: id, Store: store})
			if err != nil {
				t.Fatal(err)
			}
			req := wire.InputRequest{Command: wire.Command{ID: fmt.Sprintf("%s-%d", id, i), Type: wire.CommandMessage, Message: &wire.MessageCommandPayload{Text: "hello"}}, MainContext: []wire.MainReference{{Key: "task:1", Status: "task-cursor", Excerpt: "private-excerpt"}}}
			_, err = w.acceptInput(ctx, req)
			if err != nil {
				w.Close()
				t.Fatal(err)
			}
			w.mu.Lock()
			done := w.turnDone
			w.mu.Unlock()
			if done != nil {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					w.Close()
					t.Fatal("turn stalled")
				}
			}
			w.Close()
			saved, err := store.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			history, _ := json.Marshal(saved.AgentSnapshot.History)
			count := 0
			if id == workerbase.MainSessionID {
				count = 1
			}
			if strings.Contains(string(history), "private-excerpt") || strings.Count(string(history), "task-cursor") != count {
				t.Fatalf("history %s", history)
			}
			provider.mu.Lock()
			data, _ := json.Marshal(provider.messages[len(provider.messages)-1])
			provider.mu.Unlock()
			text := string(data)
			if strings.Contains(text, "private-excerpt") != (count == 1 && i == 0) || strings.Contains(text, "long-lived personal assistant") != (count == 1) || strings.Contains(text, "expert software engineering agent") != (count == 0) {
				t.Fatalf("unexpected prompt for %s turn %d: %.450s", id, i, text)
			}
		}
	}
}
