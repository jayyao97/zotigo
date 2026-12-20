package workspace

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Build the same terminal index used by MainActivity without a worker.
func inboxFixture(t *testing.T) (*Store, time.Time, func(id string, seq uint64, attention bool)) {
	t.Helper()
	store, _, ws, _ := createFolderProjectFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	assigned := map[string]bool{}
	add := func(id string, seq uint64, attention bool) {
		t.Helper()
		ended := now.Add(time.Duration(seq) * time.Second)
		if _, err := store.db.Exec(`INSERT OR IGNORE INTO sessions(id,working_directory,created_at,updated_at) VALUES(?,'/work',1,1)`, id); err != nil {
			t.Fatal(err)
		}
		if !assigned[id] {
			if _, err := store.AssignSession(ctx, id, ws.ID); err != nil {
				t.Fatal(err)
			}
			assigned[id] = true
		}
		if _, err := store.db.Exec(`INSERT INTO display_items(session_id,sequence,message_at,dialogue,offset,length) VALUES (?,?,?,0,0,8)`, id, seq, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`INSERT OR REPLACE INTO session_read_state(session_id,completed_sequence) VALUES(?,?)`, id, seq); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.ClaimContext(ctx, SessionActivity{ID: id, Sequence: seq}, ended); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if err := store.FinishContext(ctx, ContextReceipt{SessionID: id, Sequence: seq, Attention: attention, Finished: ended.Add(time.Second)}, "private "+id); err != nil {
			t.Fatal(err)
		}
	}
	return store, now, add
}

func TestInboxObservationAndClaims(t *testing.T) {
	store, now, add := inboxFixture(t)
	ctx := t.Context()
	if err := store.ObserveMainInbox(ctx, map[string]uint64{"seen": 2}); err != nil {
		t.Fatal(err)
	}
	if err := store.ObserveMainInbox(ctx, map[string]uint64{"seen": 1}); err != nil {
		t.Fatal(err)
	}
	add("seen", 2, true)
	add("passive", 1, false)
	add("important", 2, true)
	add("important", 3, true)
	add("another", 4, true)
	entries, err := store.MainInbox(ctx, now, 8)
	if err != nil || len(entries) != 3 || entries[0].ID != "important" || entries[0].Sequence != 3 || entries[1].ID != "another" || entries[2].ID != "passive" || entries[2].Attention {
		t.Fatal(entries, err)
	}
	if got, err := store.MainInbox(ctx, now.Add(4*time.Second), 8); err != nil || len(got) != 1 || got[0].ID != "another" {
		t.Fatal(got, err)
	}
	if ok, err := store.ClaimInbox(ctx, "main", "mixed", entries, now); err != nil || ok {
		t.Fatal("claimed passive member", ok, err)
	}
	if ok, err := store.ClaimInbox(ctx, "main", "one", entries[:2], now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := store.ClaimInbox(ctx, "main", "two", entries[:1], now); err != nil || ok {
		t.Fatal("replayed claim", ok, err)
	}
	if got, err := store.MainInbox(ctx, now, 8); err != nil || len(got) != 1 || got[0].ID != "passive" {
		t.Fatal(got, err)
	}
	if ok, err := store.InboxCurrent(ctx, entries[:2]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := store.ObserveMainInbox(ctx, map[string]uint64{"another": 4}); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.InboxCurrent(ctx, entries[:2]); err != nil || ok {
		t.Fatal("observed during inference", ok, err)
	}
	if err := store.FinishInbox(ctx, "one", ContextReceipt{Finished: now, Calls: 1}, "stale"); err != nil {
		t.Fatal(err)
	}
	if report, err := store.NextInboxReport(ctx); err != nil || report != nil {
		t.Fatal(report, err)
	}
	add("seen", 3, true)
	if got, err := store.MainInbox(ctx, now, 1); err != nil || len(got) != 1 || got[0].ID != "seen" {
		t.Fatal(got, err)
	}
}

func TestInboxPartialObservation(t *testing.T) {
	store, now, add := inboxFixture(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c", "d"} {
		add(id, 1, true)
	}
	entries, err := store.MainInbox(ctx, now, 4)
	if err != nil || len(entries) != 4 {
		t.Fatal(entries, err)
	}
	if ok, err := store.ClaimInbox(ctx, "main", "mixed", entries, now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := store.ObserveMainInbox(ctx, map[string]uint64{"a": 1, "b": 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishInbox(ctx, "mixed", ContextReceipt{Finished: now, Calls: 1}, "obsolete"); err != nil {
		t.Fatal(err)
	}
	if next, err := store.MainInbox(ctx, now, 4); err != nil || len(next) != 0 {
		t.Fatal(next, err)
	}
	if unseen, err := store.ForegroundInbox(ctx, now, 4); err != nil || len(unseen) != 2 || unseen[0].ID != "c" || unseen[1].ID != "d" {
		t.Fatal(unseen, err)
	}
}

func TestInboxDeliveryAndRestart(t *testing.T) {
	store, now, add := inboxFixture(t)
	ctx := t.Context()
	for _, id := range []string{"ready", "inflight"} {
		add(id, 1, true)
		entries, err := store.MainInbox(ctx, now, 4)
		if err != nil || len(entries) != 1 {
			t.Fatal(entries, err)
		}
		if ok, err := store.ClaimInbox(ctx, "main", id, entries, now); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if id == "ready" {
			if err := store.FinishInbox(ctx, id, ContextReceipt{Calls: 1, Finished: now.Add(time.Minute)}, "result"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.InterruptContextRuns(ctx); err != nil {
		t.Fatal(err)
	}
	costs, err := store.ContextUsage(ctx, now, now.Add(time.Hour))
	if err != nil || len(costs) != 2 || costs[0].Calls != 1 || costs[1].Error != "interrupted" || costs[1].Stage != "inbox" || costs[0].Stage != "inbox" || costs[0].Sequence == costs[1].Sequence {
		t.Fatal(costs, err)
	}
	if costs[0].SessionID != "main" || costs[1].SessionID != "main" {
		t.Fatal(costs)
	}
	if got, err := store.MainInbox(ctx, now, 8); err != nil || len(got) != 0 {
		t.Fatal("replayed after recovery", got, err)
	}
	report, err := store.NextInboxReport(ctx)
	if err != nil || report == nil || report.ID != "ready" || !report.Started.Equal(now) || report.Message != "result" || len(report.Entries) != 1 || report.Entries[0].Summary != "" || report.Entries[0].ID != "ready" || report.Entries[0].Sequence != 1 {
		t.Fatal(report, err)
	}
	var cursors string
	if err := store.db.QueryRow("SELECT entries FROM main_inbox_batches WHERE id='ready'").Scan(&cursors); err != nil || strings.Contains(cursors, "private") {
		t.Fatal(cursors, err)
	}
	if _, err := store.db.Exec("INSERT INTO display_items(session_id,sequence,message_at,dialogue,offset,length) VALUES ('ready',2,1,1,0,1)"); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.InboxCurrent(ctx, report.Entries); err != nil || ok {
		t.Fatal("newer backdated dialogue", ok, err)
	}
	if err := store.FinishInboxReport(ctx, "ready", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.NextInboxReport(ctx); err != nil || got != nil {
		t.Fatal(got, err)
	}
}

func TestMainSessionTracked(t *testing.T) {
	store, _, _ := inboxFixture(t)
	ctx := t.Context()
	check := func(turnID string, want bool) {
		t.Helper()
		if got, err := store.MainSessionTracked(ctx, "main", "target", turnID); err != nil || got != want {
			t.Fatalf("turn=%s got %v want %v err=%v", turnID, got, want, err)
		}
	}
	check("first", false)
	tr := Trigger{WatchSessionID: "target", Review: &TriggerReview{State: "reviewed", TaskID: "task", Version: 1, TargetTurn: "first", SessionID: "review"}}
	save := func(id, state string, tr Trigger) {
		t.Helper()
		data, err := json.Marshal(tr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.db.Exec("INSERT OR REPLACE INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES(?,'main','session_watch',?,0,?)", id, string(data), state); err != nil {
			t.Fatal(err)
		}
	}
	save("one", "fired", tr)
	check("next", true) // unknown task
	if _, err := store.db.Exec(`INSERT INTO main_tasks(session_id,id,version,payload) VALUES('main','task',1,'{"notify":true,"state":"active"}')`); err != nil {
		t.Fatal(err)
	}
	check("first", true)
	check("next", false)
	save("one", "pending", tr)
	check("next", true)
	save("one", "fired", tr)
	tr.WatchSessionID = "sibling"
	tr.Review.Notification = "pending"
	save("two", "fired", tr)
	check("next", true)
	tr.Review.Notification = "delivered"
	save("two", "fired", tr)
	check("next", false)
	for _, payload := range []string{`{"notify":true,"state":"closed"}`, `{"notify":true,"state":"active","notify_when":"only if blocked"}`, `{"state":"active"}`} {
		if _, err := store.db.Exec(`INSERT OR REPLACE INTO main_tasks(session_id,id,version,payload) VALUES('main','task',2,?)`, payload); err != nil {
			t.Fatal(err)
		}
		check("next", true)
	}
}
