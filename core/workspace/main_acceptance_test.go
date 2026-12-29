package workspace

import "testing"

func TestAttentionIncludesUnverifiedSiblings(t *testing.T) {
	s, now, _ := inboxFixture(t)
	addFollowupTask(t, s, now, "one")
	for _, stmt := range []string{
		`UPDATE main_tasks SET payload=json_set(payload,'$.completion_mode','user') WHERE id='one'`,
		`UPDATE triggers SET payload=json_set(payload,'$.review.verdict','verified','$.review.outcome','turn_completed') WHERE id='one'`,
		`INSERT INTO triggers(id,session_id,kind,payload,expires_at,state)
		 SELECT 'two',session_id,kind,json_set(json_remove(payload,'$.review.verdict'),'$.id','two','$.review.state','queued'),0,'fired' FROM triggers WHERE id='one'`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.AttentionReceipts(t.Context(), "main")
	if err != nil || len(rows) != 2 {
		t.Fatalf("cannot judge acceptance without both receipts: %v %v", rows, err)
	}
}
