package workspace

import (
	"fmt"
	"testing"
	"time"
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
	exec(`UPDATE main_tasks SET payload=json_set(payload,'$.task_title','Original title')`)
	exec(`INSERT INTO main_tasks(session_id,id,version,payload)
 SELECT session_id,id,2,json_set(payload,'$.version',2,'$.state',CASE WHEN id='task_20' THEN 'closed' ELSE 'active' END)
 FROM main_tasks WHERE id IN ('task_20','task_21')`)
	exec(`UPDATE main_tasks SET payload=json_set(payload,'$.task_title','Revised title') WHERE version=2`)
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
		for _, task := range tasks {
			if task.Title != "Original title" {
				t.Fatalf("wrong title for assigned revision: %+v", task)
			}
		}
		if err != nil || total != tc.total || len(tasks) != tc.count || (len(tasks) > 0 && (tasks[0].ID != tc.first || tasks[0].Status != tc.status)) {
			t.Fatalf("%+v: total=%d rows=%+v err=%v", tc, total, tasks, err)
		}
	}
}

func TestTaskMentionsPrioritizeBeforeLimiting(t *testing.T) {
	s, now, _ := inboxFixture(t)
	for i := range 43 {
		addFollowupTask(t, s, now.Add(time.Duration(i)*time.Minute), fmt.Sprintf("task_%02d", i))
	}
	if _, err := s.db.Exec(`UPDATE main_tasks SET payload=json_set(payload,'$.goal','École 发布');
 UPDATE triggers SET payload=json_set(payload,'$.review.verdict','verified','$.review.outcome','turn_completed') WHERE id<>'task_00';
 UPDATE triggers SET payload=json_set(payload,'$.review.notification','pending') WHERE id='task_01'`); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "École", "发布 école"} {
		links, err := s.TaskMentions(t.Context(), "main", query)
		if err != nil || len(links) != 40 || links[0].Task != "task_01" || links[1].Task != "task_00" ||
			links[0].Status != "attention" || links[1].Status != "attention" || links[2].Status != "verified" {
			t.Fatalf("%q: %+v %v", query, links, err)
		}
	}
}

func TestTaskMentions(t *testing.T) {
	s, now, _ := inboxFixture(t)
	for _, id := range []string{"task_a", "task_b", "task_c"} {
		addFollowupTask(t, s, now, id)
	}
	if _, err := s.db.Exec(`UPDATE main_tasks SET payload=json_set(payload,'$.goal','生服变更已合入');
 UPDATE triggers SET payload=json_set(payload,'$.review.verdict','verified','$.review.outcome','turn_completed') WHERE id='task_b';
 INSERT INTO main_tasks(session_id,id,version,payload)
 SELECT session_id,id,2,json_set(payload,'$.version',2,'$.state','closed','$.goal','生服手动关闭') FROM main_tasks WHERE id='task_c'`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"", "合入 生服", "生服   合入"} {
		links, err := s.TaskMentions(t.Context(), "main", q)
		if err != nil || len(links) != 2 || links[0].Status != "attention" || links[1].Status != "verified" {
			t.Fatalf("%q: %+v %v", q, links, err)
		}
	}
	links, err := s.TaskMentions(t.Context(), "main", "关闭")
	if err != nil || len(links) != 1 || links[0].Status != "closed" {
		t.Fatalf("%+v %v", links, err)
	}
}
