package session

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/internal/testutil/catalogtest"
)

func TestHostMessageSearch(t *testing.T) {
	ctx := context.Background()
	s, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := createTestSession(s, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := createTestSession(s, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, body string) {
		t.Helper()
		_, err := s.AppendDisplayItem(ctx, id, DisplayItem{Type: DisplayItemAssistantMessage, Content: []DisplayContentPart{{Type: "text", Text: body}, {Type: "reasoning", Text: "secret"}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	refresh := func() {
		t.Helper()
		if err := s.RefreshMessageSearch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(q string, count int) []MessageHit {
		t.Helper()
		result, err := s.Search(ctx, SearchQuery{Query: q, Types: []string{"message"}, GroupBy: "session", Cursor: ""}, "")
		hits := result.Hits
		if err != nil || result.Partial || len(hits) != count {
			t.Fatalf("%q: hits=%+v err=%v", q, hits, err)
		}
		return hits
	}
	add(first.ID, strings.Repeat("long ", 80)+"中文图片 API_123")
	add(second.ID, "中文图片")
	refresh()
	refresh()
	check("图片", 2)
	check("secret", 0)
	check("中文图", 2)
	check("中文图片 OR *", 0)
	hits := check("api_123", 1)
	if hits[0].Session != first.ID || !strings.Contains(hits[0].Snippet, "API_123") || hits[0].Sequence == 0 {
		t.Fatal(hits)
	}
	add(first.ID, "已合入"+strings.Repeat("内容", 120)+"生服改动")
	add(second.ID, "生服")
	add(second.ID, "合入")
	refresh()
	for _, q := range []string{"生服 合入", "合入　 生服", "生服 合", "生服 生服 合入"} {
		m := check(q, 1)[0]
		if m.Session != first.ID || !strings.Contains(m.Snippet, "合入") || !strings.Contains(m.Snippet, "生服") || len([]rune(m.Snippet)) > 120 {
			t.Fatalf("unexpected snippet %+v", m)
		}
	}
	check("api_123 中文图片", 1)
	if repeated, single := check(strings.Repeat("生服 ", 21), 2), check("生服", 2); !slices.Equal(repeated, single) {
		t.Fatalf("repetition changed excerpts: %+v vs %+v", repeated, single)
	}
	check("生服 发布", 0)
	add(second.ID, "新 图片")
	refresh()
	check("图片", 2)
	if _, err := s.index.db.Exec("INSERT INTO session_organization(session_id,created_at,activity_at,updated_at,self_archived_at) VALUES (?,1,1,1,1) ON CONFLICT(session_id) DO UPDATE SET self_archived_at=1", first.ID); err != nil {
		t.Fatal(err)
	}
	check("图片", 1)
	if _, err := s.index.db.Exec("UPDATE sessions SET capabilities='{\"channel_tools_version\":1}' WHERE id=?", second.ID); err != nil {
		t.Fatal(err)
	}
	check("图片", 0)
	if _, err := s.index.db.Exec(`UPDATE sessions SET capabilities='{"channel_managed":true}',last_prompt='图片' WHERE id=?`, second.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r, err := s.Search(ctx, SearchQuery{Query: "图片"}, "")
		if err != nil || len(r.Hits) > 0 {
			t.Fatal(r, err)
		}
		refresh()
	}
}

func newMessageSearchFixture(t testing.TB, count int) (*FileStore, string) {
	t.Helper()
	s, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	sess, err := createTestSession(s, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	items := make([]DisplayItem, count)
	for i := range items {
		body := fmt.Sprintf("第 %d 条记录，讨论图片的展示位置和文件大小限制。", i)
		if i == 0 || i == 128 {
			body += "图片预算"
		}
		items[i] = DisplayItem{Type: DisplayItemAssistantMessage, Content: []DisplayContentPart{{Type: "text", Text: body}}}
	}
	if _, err = s.AppendDisplayItems(t.Context(), sess.ID, items); err != nil {
		t.Fatal(err)
	}
	if err = s.RebuildDisplayIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = s.RefreshMessageSearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, sess.ID
}

func TestHostMessageSearchBatchAndDeletion(t *testing.T) {
	ctx := t.Context()
	s, id := newMessageSearchFixture(t, 256)
	check := func(q, excluded string, want int) {
		t.Helper()
		result, err := s.Search(ctx, SearchQuery{Query: q, Types: []string{"message"}, GroupBy: "session", Cursor: ""}, excluded)
		if err != nil || result.Partial || len(result.Hits) != want {
			t.Fatalf("query %q: %+v, err=%v", q, result, err)
		}
	}
	check("图片预算", "", 1)
	check("图片", "", 1)
	check("图片", id, 0)
	if err := s.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	check("图片", "", 0)
	if err := s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	db, err := s.messageDB(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow("SELECT count(*) FROM pairs").Scan(&n); err != nil || n != 0 {
		t.Fatalf("stale rows: %d, err=%v", n, err)
	}
}

func BenchmarkHostMessageSearch(b *testing.B) {
	s, _ := newMessageSearchFixture(b, 5000)
	for _, q := range []string{"图片预算", "图片", "预算 文件", "图片 文件", "不存在"} {
		b.Run(q, func(b *testing.B) {
			for b.Loop() {
				if _, err := s.Search(b.Context(), SearchQuery{Query: q, Types: []string{"message"}, GroupBy: "session", Cursor: ""}, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestHostMessageSearchReplacedLog(t *testing.T) {
	ctx := t.Context()
	s, id := newMessageSearchFixture(t, 1)
	if err := s.InvalidateDisplayIndex(ctx, id); err != nil {
		t.Fatal(err)
	}
	path := s.displayLogPath(id)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replaced := strings.ReplaceAll(string(body), "图片预算", "新的会话关键词")
	if err = os.WriteFile(path, []byte(replaced), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.RebuildDisplayIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if result, err := s.Search(ctx, SearchQuery{Query: "会话关键词", Types: []string{"message"}, GroupBy: "session", Cursor: ""}, ""); err != nil || len(result.Hits) != 1 {
		t.Fatal(result, err)
	}
}

func TestHostMessageSearchOldAndArchived(t *testing.T) {
	ctx := t.Context()
	s, recent := newMessageSearchFixture(t, 150)
	old, err := createTestSession(s, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AppendDisplayItem(ctx, old.ID, DisplayItem{Type: DisplayItemUserMessage, CreatedAt: time.Now().AddDate(-3, 0, 0), Content: []DisplayContentPart{{Type: "text", Text: "旧图片记录"}}})
	if err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		t.Helper()
		if err := s.RefreshMessageSearch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantOld bool) {
		t.Helper()
		r, err := s.Search(ctx, SearchQuery{Query: "图片", Types: []string{"message"}, GroupBy: "session", Cursor: ""}, "")
		if err != nil || r.Partial || len(r.Hits) == 0 || r.Hits[0].Session != recent || r.Hits[0].Sequence != 150 {
			t.Fatal(r, err)
		}
		if wantOld && (len(r.Hits) != 2 || r.Hits[1].Session != old.ID) || !wantOld && len(r.Hits) != 1 {
			t.Fatal(r)
		}
	}
	refresh()
	check(true)
	if _, err = s.index.db.Exec("INSERT INTO session_organization(session_id,created_at,activity_at,updated_at,workspace_archived_at) VALUES (?,1,1,1,1) ON CONFLICT(session_id) DO UPDATE SET workspace_archived_at=1", old.ID); err != nil {
		t.Fatal(err)
	}
	check(false)
	refresh()
	check(false)
	if _, err = s.index.db.Exec("UPDATE session_organization SET workspace_archived_at=NULL WHERE session_id=?", old.ID); err != nil {
		t.Fatal(err)
	}
	refresh()
	check(true)
}

func TestHostMessageSearchPagination(t *testing.T) {
	ctx := t.Context()
	s, _ := newMessageSearchFixture(t, 1)
	for i := 0; i < 25; i++ {
		sess, err := createTestSession(s, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		m := DisplayItem{Type: DisplayItemAssistantMessage, CreatedAt: time.Unix(1234, 0), Content: []DisplayContentPart{{Type: "text", Text: "same term"}}}
		if _, err = s.AppendDisplayItems(ctx, sess.ID, []DisplayItem{m, m, m, m}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	var cursor, previous string
	for i, want := range []int{12, 12, 1} {
		r, err := s.Search(ctx, SearchQuery{Query: "same", Types: []string{"message"}, GroupBy: "session", Cursor: cursor}, "")
		if err != nil || len(r.Hits) != want || (r.NextCursor == "") != (i == 2) {
			t.Fatal(r, err)
		}
		for _, hit := range r.Hits {
			if hit.Session <= previous || hit.Sequence != 4 {
				t.Fatal(hit)
			}
			previous = hit.Session
		}
		cursor = r.NextCursor
	}
	if _, err := s.Search(ctx, SearchQuery{Query: "same", Types: []string{"message"}, GroupBy: "session", Cursor: "bad"}, ""); err != ErrInvalidSearch {
		t.Fatal(err)
	}
}

func TestUnifiedSearchScopesAndRanking(t *testing.T) {
	ctx := t.Context()
	s, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.index.db.Exec(`
 INSERT INTO projects(id,name,storage_name,created_at,updated_at) VALUES ('p','Budget','p',1,1);
 INSERT INTO workspaces(id,project_id,title,storage_name,root_path,owner_nonce,status,created_at,updated_at)
 VALUES ('w','p','Budget review','w','/test','a','ready',1,1),('w2','p','Archive Budget','w2','/test2','b','archived',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, title := range []string{"Budget", "Budget plan", "Our budget review", "Shared budget", "Notes"} {
		sess, err := createTestSession(s, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sess.ID)
		if _, err = s.index.db.Exec("INSERT INTO session_organization(session_id,title,created_at,activity_at,updated_at) VALUES (?,?,1,1,1) ON CONFLICT(session_id) DO UPDATE SET title=excluded.title", sess.ID, title); err != nil {
			t.Fatal(err)
		}
		if i == 2 || i == 4 {
			if _, err = s.AppendDisplayItem(ctx, sess.ID, DisplayItem{Type: DisplayItemUserMessage, CreatedAt: time.Unix(int64(i), 0), Content: []DisplayContentPart{{Type: "text", Text: "budget"}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	run := func(q SearchQuery) SearchResult {
		t.Helper()
		r, err := s.Search(ctx, q, "")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := run(SearchQuery{Query: "budget"}); !r.Partial || len(r.Hits) != 4 {
		t.Fatal(r)
	}
	if err = s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	q := SearchQuery{Query: "BUDGET", Limit: 2}
	var got []string
	for i := 0; i < 3; i++ {
		r := run(q)
		if r.Partial || (i == 0 && (len(r.Projects) != 1 || len(r.Workspaces) != 1)) || (i > 0 && len(r.Projects)+len(r.Workspaces) != 0) {
			t.Fatal(r)
		}
		for _, h := range r.Hits {
			got = append(got, h.Session)
		}
		q.Cursor = r.NextCursor
	}
	if q.Cursor != "" || strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("%v want %v", got, ids)
	}
	if r := run(SearchQuery{Query: "budget", Types: []string{"session"}}); len(r.Hits) != 4 || len(r.Projects) > 0 || r.Hits[0].Sequence != 0 {
		t.Fatal(r)
	}
	if r := run(SearchQuery{Query: "budget", Types: []string{"workspace", "project"}}); len(r.Hits) != 0 || len(r.Projects) != 1 || len(r.Workspaces) != 1 || r.NextCursor != "" {
		t.Fatal(r)
	}
	if r := run(SearchQuery{Query: "budget", Types: []string{"message"}}); len(r.Hits) != 2 || r.Hits[0].Session != ids[4] || r.Hits[0].Sender != "user" {
		t.Fatal(r)
	}
	if _, err := s.index.db.Exec("UPDATE session_organization SET project_id='p',workspace_id='w' WHERE session_id=?", ids[4]); err != nil {
		t.Fatal(err)
	}
	if r := run(SearchQuery{Query: "review OUR", Types: []string{"session"}}); len(r.Hits) != 1 || r.Hits[0].Session != ids[2] {
		t.Fatalf("separated title terms: %+v", r)
	}
	if r := run(SearchQuery{Query: "budget review notes"}); len(r.Hits) != 1 || r.Hits[0].Session != ids[4] {
		t.Fatal(r)
	}
	if r := run(SearchQuery{Query: "budget review notes", Types: []string{"session"}}); len(r.Hits) != 0 {
		t.Fatal(r)
	}
	if _, err := s.index.db.Exec("UPDATE session_organization SET title='ÉCOLE' WHERE session_id=?", ids[4]); err != nil {
		t.Fatal(err)
	}
	if r := run(SearchQuery{Query: "École"}); len(r.Hits) != 1 || r.Hits[0].Session != ids[4] {
		t.Fatal(r)
	}
	for _, q := range []SearchQuery{{Query: "budget", Types: []string{"invalid"}}, {Query: "budget", GroupBy: "message"}, {Query: "budget", Limit: 51}} {
		if _, err = s.Search(ctx, q, ""); err != ErrInvalidSearch {
			t.Fatal(q, err)
		}
	}
}

func TestUnifiedSearchIndividualMessages(t *testing.T) {
	ctx := t.Context()
	s, id := newMessageSearchFixture(t, 0)
	var items []DisplayItem
	for i := 0; i < 15; i++ {
		typ := DisplayItemUserMessage
		if i%2 != 0 {
			typ = DisplayItemAssistantMessage
		}
		items = append(items, DisplayItem{Type: typ, CreatedAt: time.Unix(1234, 0), Content: []DisplayContentPart{{Type: "text", Text: "same same"}}})
	}
	if _, err := s.AppendDisplayItems(ctx, id, items); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	var hidden []DisplayItem
	for i := 0; i < 13; i++ {
		hidden = append(hidden, DisplayItem{Type: DisplayItemAssistantMessage, Subagent: &DisplaySubagent{}, Content: []DisplayContentPart{{Type: "text", Text: "same hidden"}}})
	}
	if _, err := s.AppendDisplayItems(ctx, id, hidden); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	all, err := s.Search(ctx, SearchQuery{Query: "same"}, "")
	if err != nil || len(all.Hits) != 1 || all.Hits[0].Sequence != 15 {
		t.Fatal(all, err)
	}
	q := SearchQuery{Query: "same", Types: []string{"message"}, GroupBy: "message"}
	seq := uint64(15)
	for _, want := range []int{12, 3} {
		r, err := s.Search(ctx, q, "")
		if err != nil || len(r.Hits) != want {
			t.Fatal(r, err)
		}
		for _, h := range r.Hits {
			if h.Sequence != seq || h.CreatedAt == "" || (h.Sender == "user") != (seq%2 == 1) {
				t.Fatal(h)
			}
			seq--
		}
		q.Cursor = r.NextCursor
	}
	if q.Cursor != "" || seq != 0 {
		t.Fatal(q, seq)
	}
}

func BenchmarkHostMessageSearchAcrossSessions(b *testing.B) {
	ctx := b.Context()
	s, _ := newMessageSearchFixture(b, 0)
	items := make([]DisplayItem, 25)
	for i := range items {
		items[i] = DisplayItem{Type: DisplayItemUserMessage, Content: []DisplayContentPart{{Type: "text", Text: "common text"}}}
	}
	dir := b.TempDir()
	for range 400 {
		sess, err := createTestSession(s, dir)
		if err != nil {
			b.Fatal(err)
		}
		if _, err = s.AppendDisplayItems(ctx, sess.ID, items); err != nil {
			b.Fatal(err)
		}
	}
	if err := s.RefreshMessageSearch(ctx); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		r, err := s.Search(ctx, SearchQuery{Query: "common", Types: []string{"message"}}, "")
		if err != nil || len(r.Hits) != 12 || r.NextCursor == "" || r.Partial {
			b.Fatal(r, err)
		}
	}
}

func TestHostMessageSearchKeepsCompleteLinesAfterCrash(t *testing.T) {
	ctx := t.Context()
	s, id := newMessageSearchFixture(t, 1)
	f, err := os.OpenFile(s.displayLogPath(id), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(`{"sequence":2,`); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if err = s.RebuildDisplayIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.RefreshMessageSearch(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := s.Search(ctx, SearchQuery{Query: "图片预算"}, "")
	if err != nil || r.Partial || len(r.Hits) != 1 || r.Hits[0].Sequence != 1 {
		t.Fatal(r, err)
	}
}
