package workspace

import (
	"fmt"
	"testing"
)

func TestRelatedTasksPagination(t *testing.T) {
	s, now, _ := inboxFixture(t)
	for i := range 24 {
		addFollowupTask(t, s, now, fmt.Sprintf("task_%02d", i))
	}
	exec := func(q string) {
		t.Helper()
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE triggers SET payload=json_set(payload,'$.review.verdict','verified','$.review.outcome','turn_completed') WHERE id<'task_20'`)
	exec(`UPDATE triggers SET payload=json_set(payload,'$.review.state','recorded','$.review.verdict','') WHERE id='task_01'`)
	exec(`INSERT INTO triggers(id,session_id,kind,payload,expires_at,state)
 SELECT 'duplicate',session_id,kind,json_set(payload,'$.review.verdict','partial'),0,state FROM triggers WHERE id='task_02'`)
	exec(`INSERT INTO main_tasks(session_id,id,version,payload)
 SELECT session_id,id,2,json_set(payload,'$.version',2,'$.state',CASE WHEN id='task_20' THEN 'closed' ELSE 'active' END)
 FROM main_tasks WHERE id IN ('task_20','task_21')`)
	for _, tc := range []struct {
		filter               string
		offset, total, count int
		first, status        string
	}{
		{"all", 20, 24, 4, "task_20", "closed"},
		{"open", 0, 3, 3, "task_02", "attention"},
		{"ended", 0, 21, 5, "task_00", "verified"},
		{"ended", 1, 21, 5, "task_01", "recorded"},
		{"ended", 20, 21, 1, "task_21", "superseded"},
		{"open", 5, 3, 0, "", ""},
	} {
		tasks, total, err := s.RelatedTasks(t.Context(), "main", "worker", tc.filter, 5, tc.offset)
		if err != nil || total != tc.total || len(tasks) != tc.count || (len(tasks) > 0 && (tasks[0].ID != tc.first || tasks[0].Status != tc.status)) {
			t.Fatalf("%+v: total=%d rows=%+v err=%v", tc, total, tasks, err)
		}
	}
}
