package session

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type MessageHit struct {
	Session   string `json:"session"`
	Sequence  uint64 `json:"sequence,omitempty"`
	Sender    string `json:"sender,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	Title     string `json:"title"`
	Snippet   string `json:"snippet,omitempty"`
	Project   string `json:"project,omitempty"`
	Workspace string `json:"workspace,omitempty"`
}

// Keep the disposable FTS5 index independent of the catalog migration journal.
// The attached catalog stays read-only even during background indexing.
const messageIndexFile = "message-search-v1.sqlite"

func (s *FileStore) messageDB(ctx context.Context, write bool) (*sql.DB, error) {
	path := filepath.Join(s.rootDir, messageIndexFile)
	mode := "ro"
	if write {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
			return nil, err
		}
		mode = "rw"
	} else if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, ErrDisplayIndexPending
	} else if err != nil {
		return nil, err
	}
	return s.openSearchDB(ctx, path, mode)
}

func (s *FileStore) openSearchDB(ctx context.Context, path, mode string) (*sql.DB, error) {
	uri := func(path, mode string) string {
		return (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode + "&_pragma=busy_timeout(500)"}).String()
	}
	dsn := ":memory:"
	if path != "" {
		dsn = uri(path, mode)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, "ATTACH DATABASE ? AS catalog", uri(filepath.Join(s.rootDir, "catalog.sqlite"), "ro")); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// FTS5's trigram tokenizer cannot match two-character Chinese queries.
// Encoding each pair also keeps punctuation and FTS operators literal.
func messagePairs(text string) string {
	var b strings.Builder
	var buf [16]byte
	var prev rune
	for i, r := range text {
		if i > 0 {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.Write(strconv.AppendUint(buf[:0], uint64(prev)<<21|uint64(r), 36))
		}
		prev = r
	}
	return b.String()
}

// A replacement can be larger than its predecessor and reuse its sequences.
// Drop the old cursor before the display projection is rebuilt.
func (s *FileStore) invalidateMessageSearch(ctx context.Context, id string) error {
	if _, err := os.Stat(filepath.Join(s.rootDir, messageIndexFile)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	db, err := s.messageDB(ctx, true)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var ready bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='remove_docs')").Scan(&ready); err != nil || !ready {
		return err
	}
	_, err = db.ExecContext(ctx, "DELETE FROM progress WHERE session=?", id)
	return err
}

const searchSessions = ` FROM catalog.sessions s` + eligibleSessions
const eligibleSessions = `
 LEFT JOIN catalog.session_organization o ON o.session_id=s.id
 LEFT JOIN catalog.workspaces w ON w.id=o.workspace_id
 LEFT JOIN catalog.projects p ON p.id=o.project_id
 WHERE s.id GLOB 'sess_?*' AND substr(s.id,1,12)<>'sess_review_'
 AND (o.workspace_id IS NULL OR (w.status='ready' AND p.status='active'))
 AND o.self_archived_at IS NULL AND o.workspace_archived_at IS NULL AND o.deleted_workspace_id IS NULL
 AND coalesce(json_extract(s.capabilities,'$.channel_managed'),0)=0
 AND coalesce(json_extract(s.capabilities,'$.channel_tools_version'),0)=0`

const searchSources = ` FROM catalog.display_index_files f JOIN catalog.sessions s ON s.id=f.session_id` + eligibleSessions
const visibleMessages = searchSources + " AND f.observed_size>=0"

// RefreshMessageSearch runs only in daemon index maintenance. Read the SQLite
// projection in bounded transactions and verify visibility at indexed offsets.
func (s *FileStore) RefreshMessageSearch(ctx context.Context) error {
	db, err := s.messageDB(ctx, true)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, `PRAGMA journal_mode=WAL;
 CREATE TABLE IF NOT EXISTS progress(session TEXT PRIMARY KEY, size INTEGER, mtime INTEGER, seq INTEGER);
 CREATE TABLE IF NOT EXISTS docs(id INTEGER PRIMARY KEY,session TEXT,seq INTEGER,UNIQUE(session,seq));
 CREATE VIRTUAL TABLE IF NOT EXISTS pairs USING fts5(grams,content='',contentless_delete=1,detail=none);
 CREATE TRIGGER IF NOT EXISTS remove_pairs AFTER DELETE ON docs BEGIN DELETE FROM pairs WHERE rowid=old.id; END;
 CREATE TRIGGER IF NOT EXISTS remove_docs AFTER DELETE ON progress BEGIN DELETE FROM docs WHERE session=old.session; END;
 DELETE FROM progress WHERE session NOT IN (SELECT s.id`+searchSources+`);`)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT s.id"+visibleMessages+`
 AND NOT EXISTS(SELECT 1 FROM progress p WHERE p.session=s.id AND p.size=f.size AND p.mtime=f.mtime)
 ORDER BY s.updated_at DESC`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if filepath.Base(id) != id {
			continue
		}
		file, err := os.Open(s.displayLogPath(id))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
			continue
		}
		for {
			done, err := indexMessageBatch(ctx, db, id, file)
			if err != nil {
				failures = append(failures, err)
				break
			}
			if done {
				break
			}
		}
		_ = file.Close()
	}
	return errors.Join(failures...)
}

func indexMessageBatch(ctx context.Context, db *sql.DB, id string, file *os.File) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var size, mtime, old, stamp, seq int64
	err = tx.QueryRowContext(ctx, `SELECT f.size,f.mtime,coalesce(p.size,0),coalesce(p.mtime,0),coalesce(p.seq,0)
 FROM catalog.display_index_files f LEFT JOIN progress p ON p.session=f.session_id
 WHERE f.session_id=? AND f.observed_size>=0`, id).Scan(&size, &mtime, &old, &stamp, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if old == size && stamp == mtime {
		return true, nil
	}
	if old > size || old == size && stamp != mtime {
		if _, err = tx.ExecContext(ctx, "DELETE FROM progress WHERE session=?", id); err != nil {
			return false, err
		}
		seq, old, stamp = 0, 0, 0
	}
	rows, err := tx.QueryContext(ctx, `SELECT sequence, search_text, offset, length FROM catalog.display_items WHERE session_id=? AND content_kind='conversation' AND sequence>? ORDER BY sequence LIMIT 128`, id, seq)
	if err != nil {
		return false, err
	}
	count := 0
	for rows.Next() {
		var text string
		var offset, length int64
		if err = rows.Scan(&seq, &text, &offset, &length); err != nil {
			_ = rows.Close()
			return false, err
		}
		count++
		if len(text) < 2 {
			continue
		}
		// The existing projection includes subagent prose for in-session find.
		// Exclude it before grouping or paginating global hits, even for old logs.
		var record struct {
			Sequence int64     `json:"sequence"`
			Subagent *struct{} `json:"subagent"`
		}
		if err := json.NewDecoder(io.NewSectionReader(file, offset, length)).Decode(&record); err != nil {
			_ = rows.Close()
			return false, err
		}
		if record.Sequence != seq {
			_ = rows.Close()
			return false, ErrDisplayIndexPending
		}
		if record.Subagent != nil {
			continue
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO docs(session,seq) VALUES(?,?)", id, seq)
		if err != nil {
			_ = rows.Close()
			return false, err
		}
		row, err := res.LastInsertId()
		if err != nil {
			_ = rows.Close()
			return false, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO pairs(rowid,grams) VALUES(?,?)", row, messagePairs(text)); err != nil {
			_ = rows.Close()
			return false, err
		}
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	done := count < 128
	if !done {
		size = old
		mtime = stamp
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO progress VALUES(?,?,?,?) ON CONFLICT(session) DO UPDATE SET size=excluded.size,mtime=excluded.mtime,seq=excluded.seq`, id, size, mtime, seq)
	if err != nil {
		return false, err
	}
	return done, tx.Commit()
}

var ErrInvalidSearch = errors.New("invalid search query, types, grouping, limit or cursor")

type SearchQuery struct {
	Query   string   `json:"query"`
	Types   []string `json:"types"`
	GroupBy string   `json:"group_by"`
	Cursor  string   `json:"cursor"`
	Limit   int      `json:"limit"`
}

type SearchLocation struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Project string `json:"project,omitempty"`
}

type SearchResult struct {
	NextCursor string           `json:"next_cursor,omitempty"`
	Projects   []SearchLocation `json:"projects"`
	Workspaces []SearchLocation `json:"workspaces"`
	Hits       []MessageHit     `json:"hits"`
	Partial    bool             `json:"partial"`
}

type searchCursor struct {
	Rank int
	At   int64
	ID   string
	Seq  uint64
}

// Locations are small and unpaged. A project name alone doesn't match all
// its child workspaces, but can disambiguate a workspace name.
func (s *FileStore) searchLocations(ctx context.Context, query string, projects, workspaces bool, out *SearchResult) error {
	rows, err := s.index.searchDB.QueryContext(ctx, `
 SELECT p.id,p.name, '' FROM projects p WHERE ? AND p.status='active'
 AND NOT EXISTS(SELECT 1 FROM session_organization o WHERE o.session_id='sess_main_agent' AND o.project_id=p.id)
 UNION ALL
 SELECT w.id,w.title,p.name FROM workspaces w JOIN projects p ON w.project_id=p.id
 WHERE ? AND p.status='active' AND w.status='ready'
 AND NOT EXISTS(SELECT 1 FROM session_organization o WHERE o.session_id='sess_main_agent' AND o.workspace_id=w.id)
 ORDER BY 2,1`, projects, workspaces)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	terms := strings.Fields(query)
	for rows.Next() {
		var loc SearchLocation
		if err := rows.Scan(&loc.ID, &loc.Title, &loc.Project); err != nil {
			return err
		}
		name := strings.ToLower(loc.Title)
		parent := strings.ToLower(loc.Project)
		direct, match := false, true
		for _, term := range terms {
			if strings.Contains(name, term) {
				direct = true
			} else if !strings.Contains(parent, term) {
				match = false
				break
			}
		}
		if !direct || !match {
			continue
		}
		if loc.Project == "" {
			out.Projects = append(out.Projects, loc)
		} else {
			out.Workspaces = append(out.Workspaces, loc)
		}
	}
	rank := func(s string) int {
		name := strings.ToLower(s)
		if name == query {
			return 0
		}
		if strings.HasPrefix(name, query) {
			return 1
		}
		return 2
	}
	for _, list := range [][]SearchLocation{out.Projects, out.Workspaces} {
		sort.SliceStable(list, func(i, j int) bool { return rank(list[i].Title) < rank(list[j].Title) })
	}
	return rows.Err()
}

// Search applies a single keyset cursor after ranking title and body matches.
// A message-only search defaults to one result per message, including repeats
// from the same session. No search builds or repairs the index.
func (s *FileStore) Search(ctx context.Context, in SearchQuery, excludedSession string) (SearchResult, error) {
	out := SearchResult{Hits: []MessageHit{}, Projects: []SearchLocation{}, Workspaces: []SearchLocation{}}
	query := strings.ToLower(strings.TrimSpace(in.Query))
	n := utf8.RuneCountInString(query)
	if n < 1 || n > 256 || in.Limit < 0 || in.Limit > 50 {
		return out, ErrInvalidSearch
	}
	if in.Limit == 0 {
		in.Limit = 12
	}
	if len(in.Types) == 0 {
		in.Types = []string{"session", "message", "project", "workspace"}
	}
	var titles, body, projects, workspaces bool
	for _, kind := range in.Types {
		switch kind {
		case "session":
			titles = true
		case "message":
			body = true
		case "project":
			projects = true
		case "workspace":
			workspaces = true
		default:
			return out, ErrInvalidSearch
		}
	}
	raw := in.GroupBy == "message" || in.GroupBy == "" && body && !titles
	if (raw && (!body || titles)) || (!raw && in.GroupBy != "" && in.GroupBy != "session") {
		return out, ErrInvalidSearch
	}
	if n < 2 || n > 64 {
		if body && !titles {
			return out, ErrInvalidSearch
		}
		body = false
	}
	var cur searchCursor
	if in.Cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		if err != nil || len(data) > 512 || json.Unmarshal(data, &cur) != nil || !strings.HasPrefix(cur.ID, "sess_") || cur.Rank < 0 || cur.Rank > 4 {
			return out, ErrInvalidSearch
		}
	} else if projects || workspaces {
		if err := s.searchLocations(ctx, query, projects, workspaces, &out); err != nil {
			return out, err
		}
	}
	if !titles && !body {
		return out, nil
	}
	var db *sql.DB
	var err error
	if body {
		db, err = s.messageDB(ctx, false)
		if errors.Is(err, ErrDisplayIndexPending) {
			out.Partial = true
			body = false
		} else if err != nil {
			return out, err
		}
	}
	if db == nil {
		if !titles {
			return out, nil
		}
		db, err = s.openSearchDB(ctx, "", "")
		if err != nil {
			return out, err
		}
	}
	defer func() { _ = db.Close() }()
	if body {
		if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='remove_docs')").Scan(&body); err != nil {
			return out, err
		}
		out.Partial = !body
	}
	if body {
		if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+searchSources+`
 AND s.id<>? AND (f.observed_size<0 OR NOT EXISTS(SELECT 1 FROM progress p WHERE p.session=s.id AND p.size=f.size AND p.mtime=f.mtime)))`, excludedSession).Scan(&out.Partial); err != nil {
			return out, err
		}
	}
	if !titles && !body {
		return out, nil
	}
	return s.searchPage(ctx, db, out, query, excludedSession, cur, in.Limit, titles, body, raw, projects || workspaces)
}

func (s *FileStore) searchPage(ctx context.Context, db *sql.DB, out SearchResult, query, excluded string, cur searchCursor, limit int, titles, body, raw, locations bool) (SearchResult, error) {
	// Only the FTS branch touches message text. Title-only results can include
	// sessions that have no display log yet.
	matches := "SELECT NULL session,0 seq,0 stamp WHERE 0"
	var args []any
	// Repeated words must not consume extra space in the snippet or add
	// duplicate constraints. Keep the original phrase for ranking.
	terms := strings.Fields(query)
	seen := make(map[string]bool, len(terms))
	unique := make([]string, 0, len(terms))
	for _, term := range terms {
		if !seen[term] {
			unique = append(unique, term)
			seen[term] = true
		}
	}
	bodyTerms := unique
	if body {
		// Intersect indexed pairs within each word, never across whitespace.
		// Single characters are checked on the small candidate set. If there
		// is no indexable word, retain the literal phrase instead of scanning.
		var grams []string
		for _, word := range unique {
			if pairs := messagePairs(word); pairs != "" {
				grams = append(grams, pairs)
			}
		}
		if len(grams) == 0 {
			grams = []string{messagePairs(query)}
			bodyTerms = []string{query}
		}
		matches = `SELECT d.session,d.seq,i.message_at stamp FROM pairs
 CROSS JOIN docs d ON d.id=pairs.rowid
 CROSS JOIN catalog.display_items i ON i.session_id=d.session AND i.sequence=d.seq
 JOIN catalog.display_index_files f ON f.session_id=d.session AND f.observed_size>=0
 WHERE pairs MATCH ? AND i.content_kind='conversation'`
		args = append(args, strings.Join(grams, " "))
		for _, word := range bodyTerms {
			matches += " AND instr(i.search_text,?)>0"
			args = append(args, word)
		}
		if !raw {
			matches = `SELECT session,seq,stamp FROM (
 SELECT *,row_number() OVER (PARTITION BY session ORDER BY stamp DESC,seq DESC) AS ordinal
 FROM (` + matches + `)) WHERE ordinal=1`
		}
	}
	join := " JOIN "
	if titles {
		join = " LEFT JOIN "
	}
	// In the combined view allow "project workspace title" without
	// expanding a location-only match into every session it contains.
	position := "0"
	args = append(args, excluded)
	if titles {
		position = "instr(zotigo_lower(v.title),?)"
		args = append(args, query)
		if len(terms) > 1 {
			words, err := json.Marshal(unique)
			if err != nil {
				return out, err
			}
			match := "min(instr(zotigo_lower(v.title),value)>0)"
			if locations {
				match = `max(instr(zotigo_lower(v.title),value)>0) AND min(
					instr(zotigo_lower(v.title),value)>0 OR instr(zotigo_lower(v.project),value)>0 OR instr(zotigo_lower(v.workspace),value)>0)`
			}
			position = "CASE WHEN " + position + ">0 THEN instr(zotigo_lower(v.title),?) WHEN (SELECT " +
				match + " FROM json_each(?)) THEN 2 ELSE 0 END"
			args = append(args, query, string(words))
		}
	}
	// Raw hits need an FTS-first plan; grouping already prevents flattening
	// and lets SQLite index the window results for the session join.
	materialize := ""
	if raw {
		materialize = " MATERIALIZED"
	}
	sqlText := `WITH matches AS` + materialize + ` (` + matches + `), visible AS (
 SELECT s.id,s.updated_at,coalesce(nullif(trim(o.title),''),substr(s.last_prompt,1,60)) title,
 coalesce(p.name,'') project,coalesce(w.title,'') workspace` + searchSessions + ` AND s.id<>?),
 combined AS (
 SELECT v.*,coalesce(m.seq,0) seq,m.stamp,` + position + ` pos
 FROM visible v` + join + `matches m ON m.session=v.id),
 ranked AS (
 SELECT *,CASE WHEN pos=1 AND zotigo_lower(title)=? THEN 0 WHEN pos=1 THEN 1
 WHEN pos>0 AND seq>0 THEN 2 WHEN pos>0 THEN 3 ELSE 4 END priority,
 CASE WHEN pos>0 THEN updated_at ELSE stamp END sort_time
 FROM combined WHERE pos>0 OR seq>0)
 SELECT id,title,project,workspace,seq,priority,sort_time FROM ranked
 WHERE ?='' OR priority>? OR (priority=? AND (sort_time<? OR
 (sort_time=? AND (id>? OR (id=? AND seq<?)))))
 ORDER BY priority,sort_time DESC,id,seq DESC LIMIT ?`
	args = append(args, query, cur.ID, cur.Rank, cur.Rank, cur.At, cur.At, cur.ID, cur.ID, cur.Seq, limit+1)
	rows, err := db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for count := 0; rows.Next(); count++ {
		if count == limit {
			data, err := json.Marshal(cur)
			if err != nil {
				return out, err
			}
			out.NextCursor = base64.RawURLEncoding.EncodeToString(data)
			break
		}
		var hit MessageHit
		if err := rows.Scan(&hit.Session, &hit.Title, &hit.Project, &hit.Workspace, &hit.Sequence, &cur.Rank, &cur.At); err != nil {
			return out, err
		}
		cur.ID, cur.Seq = hit.Session, hit.Sequence
		if hit.Sequence > 0 {
			page, _, err := s.ReadDisplayPage(ctx, hit.Session, DisplayPageQuery{Limit: 1, HasAfter: true, After: hit.Sequence - 1}, DisplayTimeWindow{})
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			if err != nil || len(page.Items) != 1 || !populateMessageHit(&hit, page.Items[0], bodyTerms) {
				out.Partial = true
			}
		}
		if hit.Snippet == "" {
			if cur.Rank == 4 {
				continue
			}
			hit.Sequence = 0
		}
		out.Hits = append(out.Hits, hit)
	}
	return out, rows.Err()
}

func populateMessageHit(hit *MessageHit, item DisplayItem, terms []string) bool {
	if item.Subagent != nil || item.Sequence != hit.Sequence {
		return false
	}
	body := displayBody(item)
	lower := strings.ToLower(body)
	// Revalidate against the original record, not just the index. Merge
	// nearby excerpts, but keep distant terms visible without a huge snippet.
	type span struct{ from, to int }
	chars := []rune(body)
	var spans []span
	for _, word := range terms {
		at := strings.Index(lower, word)
		if at < 0 {
			return false
		}
		pos := utf8.RuneCountInString(lower[:at])
		spans = append(spans, span{max(0, pos-28/len(terms)), min(len(chars), pos+utf8.RuneCountInString(word)+50/len(terms))})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
	var snippet strings.Builder
	end := 0
	for _, part := range spans {
		if part.to <= end {
			continue
		}
		if part.from > end {
			snippet.WriteString("…")
		}
		snippet.WriteString(string(chars[max(end, part.from):part.to]))
		end = part.to
	}
	if end < len(chars) {
		snippet.WriteString("…")
	}
	hit.Snippet = snippet.String()
	hit.Sender = "user"
	if item.Type == DisplayItemAssistantMessage {
		hit.Sender = "assistant"
	}
	if !item.CreatedAt.IsZero() {
		hit.CreatedAt = item.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	return true
}
