package workspace

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
)

func addFollowupTask(t *testing.T, s *Store, now time.Time, id string) {
	t.Helper()
	task := MainTask{ID: id, Version: 1, State: "active", CreatedAt: now, Notify: true}
	tr := Trigger{ID: id, SessionID: "main", Kind: "session_watch", WatchSessionID: "worker", State: "fired", Review: &TriggerReview{
		CreatedAt: now, State: "reviewed", TaskID: id, Version: 1, Delegated: true, SessionID: "initial", TargetTurn: "first", TargetSequence: 2, Outcome: "turn_failed",
		Sources: []string{"worker"}, Verdict: "needs_user", Summary: "missing details", Notification: "delivered", Execution: &protocol.Usage{TotalTokens: 99}, FinishedAt: now, Calls: 1,
	}}
	taskJSON, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO main_tasks(session_id,id,version,payload) VALUES('main',?,1,?)", id, string(taskJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES(?,'main','session_watch',?,0,'fired')", id, string(data)); err != nil {
		t.Fatal(err)
	}
}

func TestFollowupClaimsAndBoardDates(t *testing.T) {
	ctx := t.Context()
	s, now, terminal := inboxFixture(t)
	addFollowupTask(t, s, now, "one")
	terminal("worker", 2, true)
	next := func(want int) []FollowupCandidate {
		t.Helper()
		got, err := s.NextFollowups(ctx, "main", now, now.Add(time.Minute))
		if err != nil || len(got) != want {
			t.Fatalf("got %d want %d: %v", len(got), want, err)
		}
		return got
	}
	next(0)
	terminal("worker", 4, true)
	if got, err := s.NextFollowups(ctx, "main", now.Add(time.Nanosecond), now.Add(time.Minute)); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := s.NextFollowups(ctx, "main", now, now.Add(time.Second)); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	before := next(1)[0]
	terminal("worker", 6, true)
	if ok, err := s.ClaimFollowup(ctx, before, "stale", now); err != nil || ok {
		t.Fatal(ok, err)
	}
	c := next(1)[0]
	if c.After != 2 || c.Sequence != 6 {
		t.Fatal(c)
	}
	if ok, err := s.ClaimFollowup(ctx, c, "skip", now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := s.ClaimFollowup(ctx, c, "dup", now); err != nil || ok {
		t.Fatal(ok, err)
	}
	if err := s.FinishFollowup(ctx, c, "skip", TriggerReview{FinishedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
	next(0)
	for i, verdict := range []string{"partial", "verified"} {
		day := now.AddDate(0, 0, i+1)
		terminal("worker", uint64(8+i*2), true)
		c = next(1)[0]
		if c.After != uint64(6+i*2) {
			t.Fatal(c.After)
		}
		if ok, err := s.ClaimFollowup(ctx, c, verdict, day); err != nil || !ok {
			t.Fatal(ok, err)
		}
		assessment := TriggerReview{Verdict: verdict, Summary: "new result", Notification: "pending", FinishedAt: day.Add(time.Second), Calls: 1, Usage: &protocol.Usage{TotalTokens: 25}}
		f := &ReviewFollowup{TurnID: verdict, Sequence: c.Sequence - 1, Evidence: "new evidence"}
		if err := s.FinishFollowup(ctx, c, verdict, assessment, f); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishReviewNotification(ctx, c.Trigger, true); err != nil {
			t.Fatal(err)
		}
		pending, err := s.NextReviewNotification(ctx, "main")
		if err != nil || pending == nil || pending.Review.Followup == nil || pending.Review.Followup.SessionID != verdict {
			t.Fatal(pending, err)
		}
		if err := s.FinishReviewNotification(ctx, *pending, true); err != nil {
			t.Fatal(err)
		}
		if tracked, err := s.MainSessionTracked(ctx, "main", "worker", verdict); !tracked || err != nil {
			t.Fatal(tracked, err)
		}
		if tracked, err := s.MainSessionTracked(ctx, "main", "worker", "unrelated"); tracked || err != nil {
			t.Fatal(tracked, err)
		}
		tr, err := s.Trigger(ctx, "one")
		if err != nil {
			t.Fatal(err)
		}
		r := tr.Review
		if r.Verdict != verdict || r.Execution.TotalTokens != 99 || r.TargetTurn != "first" || r.SessionID != "initial" || r.Followup.PreviousVerdict != "needs_user" || r.Followup.PreviousSummary != "missing details" || r.Followup.Through != c.Sequence {
			t.Fatal(r)
		}
		attention, err := s.AttentionReceipts(ctx, "main")
		if err != nil || len(attention) != 1-i {
			t.Fatal(attention, err)
		}
		next(0)
	}
	terminal("worker", 12, true)
	next(0)
	for i, review := range []string{"initial", "partial", "verified"} {
		day := now.AddDate(0, 0, i)
		board, err := s.ReviewHistory(ctx, "main", day, day.Add(time.Hour), false)
		if err != nil || len(board) != 1 || board[0].Review.Verdict != "verified" || i > 0 && !board[0].Review.BoardAt.Equal(day.Add(time.Second)) {
			t.Fatal(board, err)
		}
		costs, err := s.ReviewHistory(ctx, "main", day, day.Add(time.Hour), true)
		if err != nil || len(costs) != 1 || costs[0].Review.SessionID != review || costs[0].Review.Followup != nil {
			t.Fatal(costs, err)
		}
		if i > 0 && (costs[0].Review.Execution != nil || costs[0].Review.Usage.TotalTokens != 25) {
			t.Fatal(costs)
		}
	}
}

func TestFollowupRequiresVisibleBoundWatchAndIdleCursor(t *testing.T) {
	ctx := t.Context()
	s, now, terminal := inboxFixture(t)
	terminal("worker", 5, false)
	terminal("member", 1, false)
	addFollowupTask(t, s, now, "eligible")
	for id, expr := range map[string]string{
		"legacy":     "json_remove(payload,'$.review.target_sequence')",
		"untracked":  "json_remove(payload,'$.review.delegated')",
		"unreviewed": "json_set(payload,'$.review.state','recorded')",
		"hidden":     "json_set(payload,'$.review.sources',json_array('worker','member'))",
	} {
		addFollowupTask(t, s, now, id)
		if _, err := s.db.Exec("UPDATE triggers SET payload="+expr+" WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetSessionArchived(ctx, "member", true); err != nil {
		t.Fatal(err)
	}
	next, err := s.NextFollowups(ctx, "main", now, now.Add(time.Minute))
	if err != nil || len(next) != 1 || next[0].Trigger.ID != "eligible" {
		t.Fatal(next, err)
	}
	// A queued message may have been written with an earlier timestamp.
	if _, err = s.db.Exec("INSERT INTO display_items(session_id,sequence,message_at,dialogue,offset,length) VALUES ('worker',6,1,1,0,1)"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimFollowup(ctx, next[0], "busy", now); err != nil || ok {
		t.Fatal(ok, err)
	}
	if more, err := s.NextFollowups(ctx, "main", now, now.Add(time.Minute)); err != nil || len(more) > 0 {
		t.Fatal(more, err)
	}
}

func TestFollowupSupersededOrWithdrawn(t *testing.T) {
	ctx := t.Context()
	s, now, terminal := inboxFixture(t)
	terminal("worker", 5, false)
	for _, id := range []string{"closed", "cancelled", "active", "archived", "interrupted", "newer"} {
		addFollowupTask(t, s, now, id)
	}
	batch, err := s.NextFollowups(ctx, "main", now, now.Add(time.Minute))
	if err != nil || len(batch) != 6 {
		t.Fatal(batch, err)
	}
	for _, c := range batch {
		if ok, err := s.ClaimFollowup(ctx, c, "a", now); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	for _, state := range []string{"closed", "cancelled", "active"} {
		if _, err := s.ReviseMainTask(ctx, "main", MainTask{ID: state, Version: 2, State: state, Goal: "different goal", Operation: state, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	terminal("worker", 8, false)
	eligible, err := s.NextFollowups(ctx, "main", now, now.Add(time.Minute))
	if err != nil || len(eligible) != 3 {
		t.Fatal(eligible, err)
	}
	for _, c := range eligible {
		if c.Trigger.ID == "newer" {
			if ok, err := s.ClaimFollowup(ctx, c, "b", now); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	finish := func(c FollowupCandidate) {
		t.Helper()
		if err := s.FinishFollowup(ctx, c, "a", TriggerReview{Calls: 1, FinishedAt: now, Verdict: "verified", Summary: "result"}, &ReviewFollowup{TurnID: "turn", Sequence: 4}); err != nil {
			t.Fatal(err)
		}
		tr, err := s.Trigger(ctx, c.Trigger.ID)
		if err != nil || tr.Review.Followup != nil || tr.Review.Verdict != "needs_user" {
			t.Fatal(tr, err)
		}
	}
	for _, c := range batch {
		if c.Trigger.ID != "archived" && c.Trigger.ID != "interrupted" {
			finish(c)
		}
	}
	if _, err := s.SetSessionArchived(ctx, "worker", true); err != nil {
		t.Fatal(err)
	}
	for _, c := range batch {
		if c.Trigger.ID == "archived" {
			finish(c)
		}
	}
	if _, err := s.SetSessionArchived(ctx, "worker", false); err != nil {
		t.Fatal(err)
	}
	if err := s.InterruptContextRuns(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range batch {
		if c.Trigger.ID == "interrupted" {
			finish(c)
		}
	}
	costs, err := s.ReviewHistory(ctx, "main", now, now.Add(time.Hour), true)
	if err != nil || len(costs) != 13 {
		t.Fatal(len(costs), err)
	}
	var interrupted int
	for _, cost := range costs {
		if cost.Review.State == "interrupted" {
			interrupted++
		}
	}
	if interrupted != 2 {
		t.Fatal("interrupted attempts should have unknown usage", interrupted)
	}
}

func TestFollowupCorrectionWhileReviewing(t *testing.T) {
	for _, stage := range []string{"in-flight", "completed"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			s, now, terminal := inboxFixture(t)
			addFollowupTask(t, s, now, "one")
			terminal("worker", 6, false)
			next := func() FollowupCandidate {
				t.Helper()
				batch, err := s.NextFollowups(ctx, "main", now, now.Add(time.Minute))
				if err != nil || len(batch) != 1 {
					t.Fatal(batch, err)
				}
				return batch[0]
			}
			c := next()
			if ok, err := s.ClaimFollowup(ctx, c, "a", now); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if stage == "in-flight" {
				if _, err := s.db.Exec("INSERT INTO display_items(session_id,sequence,message_at,dialogue,offset,length) VALUES ('worker',7,1,1,0,1)"); err != nil {
					t.Fatal(err)
				}
			} else {
				terminal("worker", 10, false)
			}
			if err := s.FinishFollowup(ctx, c, "a", TriggerReview{Calls: 1, FinishedAt: now, Verdict: "verified", Summary: "done"}, &ReviewFollowup{TurnID: "old", Sequence: 5}); err != nil {
				t.Fatal(err)
			}
			tr, err := s.Trigger(ctx, "one")
			if err != nil || tr.Review.Verdict != "needs_user" || tr.Review.Followup != nil {
				t.Fatal("published stale result", tr, err)
			}
			if stage == "in-flight" {
				terminal("worker", 10, false)
			}
			if n := next(); n.Sequence != 10 || n.After != 2 {
				t.Fatal("lost original evidence", n)
			}
			if costs, err := s.ReviewHistory(ctx, "main", now, now.Add(time.Hour), true); err != nil || len(costs) != 2 {
				t.Fatal(costs, err)
			}
		})
	}
}
