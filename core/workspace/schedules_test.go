package workspace

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/internal/testutil/catalogtest"
)

func TestScheduleTimingValidation(t *testing.T) {
	now := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	for _, tc := range []struct {
		value Schedule
		err   string
	}{
		{Schedule{}, "exactly one"},
		{Schedule{At: &past, Cron: "0 9 * * *"}, "exactly one"},
		{Schedule{Cron: "* * * * *"}, "every 5 minutes"},
		{Schedule{Cron: "0,1 9 * * *"}, "every 5 minutes"},
		{Schedule{Cron: "0 9 * *"}, "invalid cron"},
		{Schedule{Cron: "0 9 * * *", Timezone: "Mars/Base"}, "unknown timezone"},
		{Schedule{At: &past, Timezone: "UTC"}, "only to cron"},
	} {
		if err := tc.value.ValidateTiming(now); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Fatalf("%+v: err = %v, want %q", tc.value, err, tc.err)
		}
	}
	value := Schedule{Cron: "0 9 * * 1-5", Timezone: "Asia/Shanghai"}
	if err := value.ValidateTiming(now); err != nil {
		t.Fatal(err)
	}
	// Saturday 2026-12-05 16:00 Shanghai; the next weekday 09:00 is Monday.
	if next := value.NextRun(now); next == nil || !next.Equal(time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)) {
		t.Fatalf("next = %v", next)
	}
	if err := (&Schedule{Cron: "*/5 * * * *"}).ValidateTiming(now); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleClaimCoalescesAndCompletes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	soon := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	recurring, err := store.CreateSchedule(ctx, Schedule{ID: "sch_r", WorkspaceID: "w", Title: "r", Prompt: "p", Cron: "*/5 * * * *", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	once, err := store.CreateSchedule(ctx, Schedule{ID: "sch_o", WorkspaceID: "w", SessionID: "s", Title: "o", Prompt: "p", At: &soon})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := store.CreateSchedule(ctx, Schedule{ID: "sch_o", WorkspaceID: "w", SessionID: "s", Title: "o", Prompt: "p", At: &soon}); err != nil || again.CreatedAt != once.CreatedAt {
		t.Fatalf("idempotent create: %v", err)
	}
	if _, err := store.CreateSchedule(ctx, Schedule{ID: "sch_o", WorkspaceID: "w", Title: "changed", Prompt: "p", At: &soon}); err == nil {
		t.Fatal("conflicting create accepted")
	}
	// Simulate a daemon that was stopped across several occurrences.
	stale := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if _, err := store.db.ExecContext(ctx, `UPDATE schedules SET next_run_at=?`, stale.Unix()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	due, err := store.DueSchedules(ctx, now)
	if err != nil || len(due) != 2 {
		t.Fatalf("due = %v, %v", due, err)
	}
	for _, value := range due {
		claimed, err := store.ClaimScheduleRun(ctx, value, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimScheduleRun(ctx, value, now); !errors.Is(err, ErrScheduleConflict) {
			t.Fatalf("second claim: %v", err)
		}
		switch value.ID {
		case recurring.ID:
			if claimed.State != "active" || claimed.NextRunAt == nil || !claimed.NextRunAt.After(now) || claimed.NextRunAt.Sub(now) > 5*time.Minute {
				t.Fatalf("recurring claim: %+v", claimed)
			}
		case once.ID:
			if claimed.State != "completed" || claimed.NextRunAt != nil {
				t.Fatalf("one-time claim: %+v", claimed)
			}
		}
	}
	if due, _ := store.DueSchedules(ctx, now); len(due) != 0 {
		t.Fatalf("missed runs were not coalesced: %v", due)
	}
	if err := store.RecordScheduleRun(ctx, recurring.ID, ScheduleRun{At: now, Status: "failed"}, "workspace was archived"); err != nil {
		t.Fatal(err)
	}
	paused, err := store.Schedule(ctx, recurring.ID)
	if err != nil || paused.State != "paused" || paused.PausedReason != "workspace was archived" || paused.NextRunAt != nil || len(paused.Runs) != 1 {
		t.Fatalf("paused = %+v, %v", paused, err)
	}
	resumed, err := store.UpdateSchedule(ctx, recurring.ID, func(v *Schedule) error { v.State = "active"; return nil })
	if err != nil || resumed.PausedReason != "" || resumed.NextRunAt == nil {
		t.Fatalf("resume = %+v, %v", resumed, err)
	}
	visible, err := store.ListSchedules(ctx, ScheduleFilter{Visible: true, SessionID: "other", WorkspaceID: "w"})
	if err != nil || len(visible) != 1 || visible[0].ID != recurring.ID {
		t.Fatalf("another session saw a session-owned schedule: %v %v", visible, err)
	}
}

func TestScheduledDeliveryReceipts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	receipt := Trigger{ID: ScheduleTriggerPrefix("sch_a") + "1", SessionID: "s", WorkspaceID: "w", ScheduleID: "sch_a", ExpiresAt: time.Now()}
	if err := store.DeliverScheduledTrigger(ctx, receipt, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.ScheduleRunPending(ctx, "s", "sch_a"); err != nil || !pending {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	if pending, _ := store.ScheduleRunPending(ctx, "s", "sch_ab"); pending {
		t.Fatal("prefix matched another schedule")
	}
	stored, err := store.Trigger(ctx, receipt.ID)
	if err != nil || stored.Kind != "schedule" || stored.State != "fired" {
		t.Fatalf("receipt = %+v, %v", stored, err)
	}
	if history, err := store.TriggerHistory(ctx, "s", ""); err != nil || len(history) != 0 {
		t.Fatalf("schedule receipt listed as notification: %v %v", history, err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES('s','trigger:tr_cb','{}','trigger_queued')`); err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverQueuedInputs(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := store.QueuedInputs(ctx, "s")
	if err != nil || len(rows) != 2 || rows[0].State != "queued" || rows[1].State != "paused" {
		t.Fatalf("restart recovery = %+v, %v", rows, err)
	}
}

func TestScheduleCronRejectsNonStandardForms(t *testing.T) {
	now := time.Now()
	for _, expression := range []string{"TZ=", "TZ= 0 9 * * *", "CRON_TZ=UTC 0 9 * * *", "@daily", "@every 1h", "0 0 9 * * *", "0 9 * *", "0 9 * * 1;2"} {
		if err := (&Schedule{Cron: expression}).ValidateTiming(now); err == nil {
			t.Fatalf("accepted %q", expression)
		}
	}
	if err := (&Schedule{Cron: " 0  9 * * MON-FRI "}).ValidateTiming(now); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleEditsKeepDueRunsAndQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	value, err := store.CreateSchedule(ctx, Schedule{ID: "sch_e", WorkspaceID: "w", Title: "t", Prompt: "old", Cron: "0 9 * * *", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(-time.Second).UTC().Truncate(time.Second)
	if _, err := store.db.ExecContext(ctx, `UPDATE schedules SET next_run_at=?`, due.Unix()); err != nil {
		t.Fatal(err)
	}
	listed, err := store.DueSchedules(ctx, time.Now())
	if err != nil || len(listed) != 1 {
		t.Fatalf("due: %v %v", listed, err)
	}
	edited, err := store.UpdateSchedule(ctx, value.ID, func(v *Schedule) error { v.Prompt = "new"; return nil })
	if err != nil || edited.NextRunAt == nil || !edited.NextRunAt.Equal(due) {
		t.Fatalf("editing the prompt moved a due run: %+v %v", edited.NextRunAt, err)
	}
	claimed, err := store.ClaimScheduleRun(ctx, listed[0], time.Now())
	if err != nil || claimed.Prompt != "new" {
		t.Fatalf("claim used a stale definition: %q %v", claimed.Prompt, err)
	}
	// A one-time schedule that could not run stays completed; reopening it
	// is subject to the workspace limit below.
	soon := time.Now().Add(time.Hour)
	once, err := store.CreateSchedule(ctx, Schedule{ID: "sch_once", WorkspaceID: "w", Title: "o", Prompt: "p", At: &soon})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE schedules SET state='completed',next_run_at=0 WHERE id=?`, once.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordScheduleRun(ctx, once.ID, ScheduleRun{Status: "failed"}, "session changed"); err != nil {
		t.Fatal(err)
	}
	if done, _ := store.Schedule(ctx, once.ID); done.State != "completed" || len(done.Runs) != 1 {
		t.Fatalf("one-time failure: %+v", done)
	}
	// Reopening a completed schedule counts against the workspace limit.
	if _, err := store.db.ExecContext(ctx, `UPDATE schedules SET state='completed',next_run_at=0`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxSchedulesPerWorkspace; i++ {
		if _, err := store.CreateSchedule(ctx, Schedule{ID: "sch_fill" + string(rune('A'+i)), WorkspaceID: "w", Title: "f", Prompt: "p", Cron: "0 9 * * *"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpdateSchedule(ctx, value.ID, func(v *Schedule) error { v.State = "active"; return nil }); err == nil {
		t.Fatal("reopening a completed schedule bypassed the limit")
	}
}

func TestScheduleReceiptsDoNotHideNotifications(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	old := time.Now().Add(-time.Hour)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES('tr_cb','s','callback','{"id":"tr_cb","kind":"callback"}',?, 'cancelled')`, old.Unix()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 120; i++ {
		receipt := Trigger{ID: ScheduleTriggerPrefix("sch_a") + string(rune('A'+i)), SessionID: "s", ScheduleID: "sch_a", ExpiresAt: time.Now()}
		if err := store.DeliverScheduledTrigger(ctx, receipt, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	history, err := store.TriggerHistory(ctx, "s", "")
	if err != nil || len(history) != 1 || history[0].ID != "tr_cb" {
		t.Fatalf("history = %+v, %v", history, err)
	}
	sessions, err := store.PendingScheduleSessions(ctx)
	if err != nil || len(sessions) != 1 || sessions[0] != "s" {
		t.Fatalf("pending sessions = %v, %v", sessions, err)
	}
}

func TestScheduleClaimKeepsIntervalAcrossDaylightSaving(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := Open(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.CreateSchedule(ctx, Schedule{ID: "sch_dst", WorkspaceID: "w", Title: "t", Prompt: "p", Cron: "0,59 1 * * *", Timezone: "America/New_York"}); err != nil {
		t.Fatal(err)
	}
	// 01:59 EDT on 2027-11-07 is followed by 01:00 EST, only a minute later.
	due := time.Date(2027, 11, 7, 5, 59, 0, 0, time.UTC)
	if _, err := store.db.ExecContext(ctx, `UPDATE schedules SET next_run_at=?`, due.Unix()); err != nil {
		t.Fatal(err)
	}
	value, err := store.Schedule(ctx, "sch_dst")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimScheduleRun(ctx, value, due)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.NextRunAt == nil || claimed.NextRunAt.Sub(due) < minScheduleInterval {
		t.Fatalf("next run %v is too close to %v", claimed.NextRunAt, due)
	}
}
