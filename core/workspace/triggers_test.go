package workspace

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/catalogschema"
	"github.com/jayyao97/zotigo/internal/testutil/catalogtest"
)

func TestTriggerPersistenceAndSingleDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := catalogtest.NewRoot(t)
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	value := Trigger{ID: "cb_one", SessionID: "s", WorkspaceID: "w", Title: "Build", OnFire: "Read the build result", TTL: 86400, ExpiresAt: time.Now().Add(time.Hour)}
	created, token, err := store.CreateTrigger(ctx, value)
	if err != nil {
		t.Fatal(err)
	}
	value.ExpiresAt = time.Now().Add(2 * time.Hour)
	retry, token2, err := store.CreateTrigger(ctx, value)
	if err != nil || token != token2 || !created.ExpiresAt.Equal(retry.ExpiresAt) {
		t.Fatalf("retry changed receipt: %+v %v", retry, err)
	}
	if _, err := store.AuthenticateCallback(ctx, value.ID, "wrong"); !errors.Is(err, ErrTriggerUnavailable) {
		t.Fatalf("bad token: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.AuthenticateCallback(ctx, value.ID, token); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if _, err := store.FireTrigger(ctx, value.ID, "done", []byte(`{"text":"done"}`)); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if _, err := store.FireTrigger(ctx, value.ID, "different", []byte(`{}`)); !errors.Is(err, ErrTriggerContentConflict) {
		t.Fatalf("changed retry: %v", err)
	}
	if value, err := store.Trigger(ctx, value.ID); err != nil || value.CallbackText != "done" {
		t.Fatalf("lost callback text: %+v %v", value, err)
	}
	rows, err := store.QueuedInputs(ctx, "s")
	if err != nil || len(rows) != 1 || rows[0].ID != "trigger:cb_one" {
		t.Fatalf("delivery: %+v %v", rows, err)
	}
	if err := store.RecoverQueuedInputs(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := store.ClaimQueuedInputs(ctx, "s", "new", false); err != nil || len(rows) != 0 {
		t.Fatalf("automatic restart delivery: %v %v", rows, err)
	}
	rows, err = store.ClaimQueuedInputs(ctx, "s", "new", true)
	if err != nil || len(rows) != 1 || rows[0].BatchID != rows[0].ID {
		t.Fatalf("resume: %v %v", rows, err)
	}
}

func TestTriggerExpiryCancelQuotaAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := range 16 {
		value := Trigger{ID: fmt.Sprint(i), SessionID: "s", ExpiresAt: time.Now().Add(time.Hour)}
		if _, _, err := store.CreateTrigger(ctx, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.CreateTrigger(ctx, Trigger{ID: "excess", SessionID: "s", ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
		t.Fatal("quota ignored")
	}
	if err := store.CancelTrigger(ctx, "other", "0"); !errors.Is(err, ErrTriggerUnavailable) {
		t.Fatalf("cross-session cancellation: %v", err)
	}
	if err := store.CancelTrigger(ctx, "s", "0"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FireTrigger(ctx, "0", "", nil); !errors.Is(err, ErrTriggerUnavailable) {
		t.Fatalf("cancelled: %v", err)
	}
	if _, _, err := store.CreateTrigger(ctx, Trigger{ID: "expired", SessionID: "s", ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FireTrigger(ctx, "expired", "", nil); !errors.Is(err, ErrTriggerUnavailable) {
		t.Fatalf("expired: %v", err)
	}
	if err := store.QueueInput(ctx, "s", "trigger:1", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FireTrigger(ctx, "1", "", []byte(`{}`)); err == nil {
		t.Fatal("expected queue conflict")
	}
	value, err := store.Trigger(ctx, "1")
	if err != nil || value.State != "pending" {
		t.Fatalf("failed insert consumed callback: %v %v", value, err)
	}
	if err := catalogschema.Migrate(ctx, store.db, 15); err != nil {
		t.Fatal(err)
	}
	if err := catalogschema.Migrate(ctx, store.db, catalogschema.Version); err != nil {
		t.Fatal(err)
	}
	values, err := store.ListTriggers(ctx, "s")
	if err != nil || len(values) != 15 {
		t.Fatalf("migration: %v %v", values, err)
	}
}

func TestTriggerQueuePreservesOrderAndAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Earlier public queue APIs permitted client IDs with this prefix.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES('s','session_tool:legacy','{}','queued')`); err != nil {
		t.Fatal(err)
	}
	if err := store.PauseQueuedInputs(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Trigger:user", "user1", "user2", "trigger:one", "trigger:two", "user3", "session_tool:one", "user4"} {
		if err := store.QueueInput(ctx, "s", id, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range [][]string{{"session_tool:legacy", "Trigger:user", "user1", "user2"}, {"trigger:one"}, {"trigger:two"}, {"user3"}, {"session_tool:one"}, {"user4"}} {
		rows, err := store.ClaimQueuedInputs(ctx, "s", fmt.Sprint(i), i == 0)
		if err != nil || len(rows) != len(want) {
			t.Fatalf("batch: %v %v", rows, err)
		}
		for j, row := range rows {
			if row.Delegated != (row.ID == "session_tool:one") || row.ID != want[j] {
				t.Fatalf("order: %v", rows)
			}
		}
		if err := store.FinishQueuedBatch(ctx, "s", rows[0].BatchID, true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTriggerCleanupRetainsFiredAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, id := range []string{"paused", "sent"} {
		_, _, err := store.CreateTrigger(ctx, Trigger{ID: id, SessionID: id, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.FireTrigger(ctx, id, "", []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`UPDATE session_input_queue SET state=CASE WHEN session_id='paused' THEN 'paused' ELSE 'sent' END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE triggers SET expires_at=?`, time.Now().Add(-8*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateTrigger(ctx, Trigger{ID: "new", SessionID: "new", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"paused", "sent"} {
		if value, err := store.Trigger(ctx, id); err != nil || value.State != "fired" {
			t.Fatalf("lost replay authority for %s: %+v %v", id, value, err)
		}
	}
}

func TestTriggerHistoryStatesAndSessionScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, id := range []string{"pending", "cancelled", "fired", "expired", "other"} {
		sessionID := "s"
		if id == "other" {
			sessionID = "other-session"
		}
		expires := time.Now().Add(time.Hour)
		if id == "expired" {
			expires = time.Now().Add(-time.Minute)
		}
		if _, _, err := store.CreateTrigger(ctx, Trigger{ID: id, SessionID: sessionID, ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CancelTrigger(ctx, "s", "cancelled"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FireTrigger(ctx, "fired", "done", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListTriggers(ctx, "s")
	if err != nil || len(pending) != 1 || pending[0].ID != "pending" {
		t.Fatalf("pending: %+v %v", pending, err)
	}
	history, err := store.TriggerHistory(ctx, "s", "")
	if err != nil || len(history) != 4 {
		t.Fatalf("history: %+v %v", history, err)
	}
	for _, item := range history {
		if item.State != item.ID {
			t.Errorf("incorrect state: %+v", item)
		}
	}
}

func TestTriggerHistoryBoundAndTargetScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := 0; i < 105; i++ {
		id := fmt.Sprintf("history-%03d", i)
		if _, _, err := store.CreateTrigger(ctx, Trigger{ID: id, SessionID: "s", ExpiresAt: time.Now().Add(time.Duration(i+1) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := store.CancelTrigger(ctx, "s", id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"pending-a", "pending-b", "foreign"} {
		sessionID := "s"
		if id == "foreign" {
			sessionID = "other"
		}
		if _, _, err := store.CreateTrigger(ctx, Trigger{ID: id, SessionID: sessionID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		target string
		count  int
	}{{"", 102}, {"history-000", 103}, {"foreign", 102}} {
		history, err := store.TriggerHistory(ctx, "s", tc.target)
		if err != nil || len(history) != tc.count {
			t.Fatalf("target=%s count=%d err=%v", tc.target, len(history), err)
		}
		pending, targetFound := 0, false
		for _, item := range history {
			if item.SessionID != "s" {
				t.Fatalf("foreign session: %+v", item)
			}
			if item.State == "pending" {
				pending++
			}
			if item.ID == "history-000" {
				targetFound = true
			}
		}
		if pending != 2 || targetFound != (tc.target == "history-000") {
			t.Fatalf("pending=%d targetFound=%t", pending, targetFound)
		}
	}
}

func TestSubmissionBoundaryIgnoresRollbackQueueRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	// An older daemon restored after a failed upgrade writes completion_ rows.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES
		('s','user','{"created_at":"2026-01-01T00:00:00Z"}','queued'),
		('s','completion:old','{"created_at":"2026-01-02T00:00:00Z"}','completion_cancelled'),
		('s','completion:late','{"created_at":"2026-01-03T00:00:00Z"}','completion_queued')`); err != nil {
		t.Fatal(err)
	}
	if id, _, err := store.QueuedSubmissionBoundary(ctx, "s", false); err != nil || id != "user" {
		t.Fatalf("latest boundary = %q, %v", id, err)
	}
}
