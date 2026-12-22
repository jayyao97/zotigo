package catalogschema

import (
	"context"
	"fmt"
	"testing"
)

func TestCompatibleExtensionsPreserveDev31MetadataAndQueueSequence(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO session_input_queue(sequence,session_id,id,payload,state) VALUES(200,'s','removed','{}','sent'); DELETE FROM session_input_queue`)
	if err := upgrade(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	var base, journal int
	var dirty bool
	if err := db.QueryRow(`SELECT version FROM schema_meta`).Scan(&base); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT version,dirty FROM catalog_migrations`).Scan(&journal, &dirty); err != nil {
		t.Fatal(err)
	}
	if base != 15 || journal != 15 || dirty {
		t.Fatalf("dev31 cannot open metadata: %d/%d dirty=%t", base, journal, dirty)
	}
	execSQL(t, db, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES('s','normal','{}','queued'),('s','trigger:1','{}','trigger_queued')`)
	var sequence int
	if err := db.QueryRow(`SELECT sequence FROM session_input_queue WHERE id='normal'`).Scan(&sequence); err != nil || sequence != 201 {
		t.Fatalf("sequence high water mark lost: %d %v", sequence, err)
	}
	// These are dev.31's recovery/claim predicates. They must not authorize a
	// trigger notification even if an old daemon resumes the ordinary queue.
	execSQL(t, db, `UPDATE session_input_queue SET state='paused',revision=revision+1 WHERE state IN ('queued','sending'); UPDATE session_input_queue SET state='queued',revision=revision+1 WHERE session_id='s' AND state='paused' AND batch_id=''; UPDATE session_input_queue SET batch_id='old-batch',state='sending',revision=revision+1 WHERE session_id='s' AND batch_id='' AND state IN ('queued','paused')`)
	var state, batch string
	if err := db.QueryRow(`SELECT state,batch_id FROM session_input_queue WHERE id='trigger:1'`).Scan(&state, &batch); err != nil {
		t.Fatal(err)
	}
	if state != "trigger_queued" || batch != "" {
		t.Fatalf("old daemon claimed callback: %s %s", state, batch)
	}
	if err := upgrade(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT state FROM session_input_queue WHERE id='normal'`).Scan(&state); err != nil || state != "sending" {
		t.Fatalf("new loader lost old writes: %s %v", state, err)
	}
	if version, err := extensionVersion(ctx, db); err != nil || version != ExtensionVersion {
		t.Fatalf("extensions=%d %v", version, err)
	}
}

func TestBackfillSessionDialogueActivity(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 6); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO sessions(id,working_directory,created_at,updated_at)
		VALUES ('resumed','/',1,1),('newer','/',1,5),('empty','/',1,1);
		INSERT INTO sessions(id,working_directory,agent,created_at,updated_at,backend_updated_at)
		VALUES ('imported','/','codex',1,2,2);
		INSERT INTO display_items(session_id,sequence,message_at,dialogue,offset,length)
		VALUES ('resumed',1,3,1,0,10),('resumed',2,4,0,10,10),('newer',1,2,1,0,10),
		('imported',1,9,1,0,10)`)
	if err := ensureExtensions(ctx, db); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{"resumed": 3, "newer": 5, "empty": 1, "imported": 2} {
		var got int
		if err := db.QueryRow("SELECT updated_at FROM sessions WHERE id=?", id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s updated_at=%d, want %d: %v", id, got, want, err)
		}
	}
}

func TestDetachedSessionProvenance(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 7); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO projects(id,name,storage_name,created_at,updated_at) VALUES('p','p','p',1,1);
		INSERT INTO workspaces(id,project_id,title,storage_name,root_path,owner_nonce,status,deleted_at,created_at,updated_at)
		VALUES('w','p','w','w','/work','nonce','deleted',10,1,10);
		INSERT INTO sessions(id,working_directory,created_at,updated_at)
		VALUES ('inside','/work/code',1,1),('unrelated','/work-other',1,1),('different-time','/work',1,1);
		INSERT INTO session_organization(session_id,self_archived_at,created_at,updated_at,activity_at)
		VALUES ('inside',3,1,10,1),('unrelated',10,1,10,1),('different-time',11,1,11,1)`)
	if err := ensureExtensions(ctx, db); err != nil {
		t.Fatal(err)
	}
	// Older daemons use this same delete transaction, irrespective of cwd.
	execSQL(t, db, `INSERT INTO workspaces(id,project_id,title,storage_name,root_path,owner_nonce,status,created_at,updated_at)
		VALUES('future','p','future','future','/future','nonce','deleting',1,20);
		INSERT INTO sessions(id,working_directory,created_at,updated_at) VALUES('assigned','/elsewhere',1,1);
		INSERT INTO session_organization(session_id,project_id,workspace_id,created_at,updated_at,activity_at)
		VALUES ('assigned','p','future',1,1,1);
		UPDATE session_organization SET workspace_id=NULL,project_id=NULL,self_archived_at=20,updated_at=20 WHERE session_id='assigned';`)
	for id, want := range map[string]string{"inside": "w", "unrelated": "", "different-time": "", "assigned": "future"} {
		var got string
		if err := db.QueryRow("SELECT coalesce(deleted_workspace_id,'') FROM session_organization WHERE session_id=?", id).Scan(&got); err != nil || got != want {
			t.Fatalf("origin of %s = %q, want %q: %v", id, got, want, err)
		}
	}
}

func TestExtensionFailureRollsBackOnlyTheIncompleteAddition(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `CREATE VIEW repositories AS SELECT 1 AS id`)
	if err := migrateExtensions(ctx, db, ExtensionVersion); err == nil {
		t.Fatal("expected extension DDL conflict")
	}
	if version, err := extensionVersion(ctx, db); err != nil || version != 1 {
		t.Fatalf("partial addition committed: %d %v", version, err)
	}
	var base, journal, columns int
	if err := db.QueryRow(`SELECT version FROM schema_meta`).Scan(&base); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT version FROM catalog_migrations WHERE dirty=0`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('workspace_checkouts') WHERE name='used_cached_base'`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if base != 15 || journal != 15 || columns != 0 {
		t.Fatalf("old base changed on failure: %d %d %d", base, journal, columns)
	}
	execSQL(t, db, `DROP VIEW repositories`)
	if err := migrateExtensions(ctx, db, ExtensionVersion); err != nil {
		t.Fatal(err)
	}
}

func TestCompatibleFutureExtensionsDoNotBlockBinaryRollback(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	db := testDatabase(t, root)
	if err := upgrade(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, fmt.Sprintf(`CREATE TABLE future_addition(id INTEGER); INSERT INTO future_addition VALUES(42); UPDATE catalog_extensions SET version=%d`, ExtensionVersion+1))
	if ok, err := ready(ctx, db); err != nil || !ok {
		t.Fatalf("future compatible extension blocks old startup: %t %v", ok, err)
	}
	if err := upgrade(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	var value, version int
	if err := db.QueryRow(`SELECT id FROM future_addition`).Scan(&value); err != nil || value != 42 {
		t.Fatalf("future data removed: %d %v", value, err)
	}
	if err := db.QueryRow(`SELECT version FROM catalog_extensions`).Scan(&version); err != nil || version != ExtensionVersion+1 {
		t.Fatalf("future journal downgraded: %d %v", version, err)
	}
	if err := MigrateOffline(ctx, db, root, 14); err == nil {
		t.Fatal("unknown destructive downgrade accepted")
	}
}

func TestDelegatedQueueExtensionRoundTrip(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	db := testDatabase(t, root)
	if err := upgrade(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO session_input_queue(session_id,id,payload,state) VALUES('s','normal','{}','queued'),('s','trigger:1','{}','trigger_paused'),('s','session_tool:1','{}','delegated_queued')`)
	// The previous daemon cannot select this delegation for admission.
	var runnable int
	if err := db.QueryRow(`SELECT count(*) FROM session_input_queue WHERE id='session_tool:1' AND state IN ('queued','paused','sending','trigger_queued','trigger_paused','trigger_sending')`).Scan(&runnable); err != nil || runnable != 0 {
		t.Fatalf("legacy runnable = %d, err = %v", runnable, err)
	}
	for _, version := range []int{4, 5} {
		if err := migrateExtensions(ctx, db, version); err != nil {
			t.Fatal(err)
		}
	}
	// Ordinary input survives; trigger deliveries are dropped below extension 9.
	var preserved int
	if err := db.QueryRow(`SELECT count(*) FROM session_input_queue`).Scan(&preserved); err != nil || preserved != 1 {
		t.Fatalf("preserved = %d, err = %v", preserved, err)
	}
}

func TestTriggerExtensionReplacesCompletionTriggers(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	db := testDatabase(t, root)
	if err := upgrade(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 8); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO completion_triggers(id,session_id,payload,expires_at,state) VALUES('cb','s','{}',0,'pending');
		INSERT INTO metadata(key,value) VALUES('completion_trigger_key','k');
		INSERT INTO session_input_queue(sequence,session_id,id,payload,state) VALUES(39,'s','trigger:client','{}','paused'),(40,'s','normal','{}','queued'),(41,'s','completion:cb','{}','completion_queued')`)
	if err := migrateExtensions(ctx, db, 9); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM completion_triggers) + (SELECT count(*) FROM metadata WHERE key='completion_trigger_key') + (SELECT count(*) FROM session_input_queue WHERE id NOT IN ('normal','trigger:client'))`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("completion leftovers = %d, err = %v", count, err)
	}
	var clientState string
	if err := db.QueryRow(`SELECT state FROM session_input_queue WHERE id='trigger:client'`).Scan(&clientState); err != nil || clientState != "cancelled" {
		t.Fatalf("client trigger:-prefixed row = %q, err = %v", clientState, err)
	}
	// An automatically restored ext-8 daemon must still be able to deliver.
	execSQL(t, db, `INSERT INTO completion_triggers(id,session_id,payload,expires_at,state) VALUES('rollback','s','{}',0,'fired');
		INSERT INTO session_input_queue(session_id,id,payload,state) VALUES('s','completion:rollback','{}','completion_queued');
		DELETE FROM session_input_queue WHERE id='completion:rollback'; DELETE FROM completion_triggers;
		INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES('tr','s','session_watch','{}',0,'pending');
		INSERT INTO session_input_queue(session_id,id,payload,state) VALUES('s','trigger:tr','{}','trigger_queued')`)
	var sequence int
	if err := db.QueryRow(`SELECT sequence FROM session_input_queue WHERE id='trigger:tr'`).Scan(&sequence); err != nil || sequence != 43 {
		t.Fatalf("sequence high water mark lost: %d %v", sequence, err)
	}
	if err := migrateExtensions(ctx, db, 8); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM sqlite_master WHERE name='triggers') + (SELECT count(*) FROM session_input_queue WHERE id NOT IN ('normal','trigger:client')) + (SELECT count(*) FROM completion_triggers)`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("trigger leftovers after downgrade = %d, err = %v", count, err)
	}
}

func TestFollowupExtensionSkipsCompletedHistory(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 13); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO session_read_state(session_id,completed_sequence) VALUES('worker',123);
		INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES('watch','main','session_watch','{"watch_session_id":"worker","review":{"delegated":true}}',0,'fired')`)
	if err := ensureExtensions(ctx, db); err != nil {
		t.Fatal(err)
	}
	var through uint64
	if err := db.QueryRow("SELECT through FROM main_followup_runs WHERE trigger_id='watch' AND id=''").Scan(&through); err != nil || through != 123 {
		t.Fatalf("upgrade cursor %d: %v", through, err)
	}
	if err := migrateExtensions(ctx, db, 13); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM triggers WHERE id='watch' AND state='fired'").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestInboxExtensionDoesNotQueueExistingSummaries(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 12); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO main_context_runs(session_id,sequence,started_at,finished_at,summary) VALUES('old',1,1,2,'memory')`)
	if err := ensureExtensions(ctx, db); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM main_inbox) + (SELECT count(*) FROM main_inbox_batches)").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if err := migrateExtensions(ctx, db, 12); err != nil {
		t.Fatal(err)
	}
	var summary string
	if err := db.QueryRow("SELECT summary FROM main_context_runs WHERE session_id='old'").Scan(&summary); err != nil || summary != "memory" {
		t.Fatal(summary, err)
	}
}

func TestAutoTitleExtensionKeepsExistingTitles(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db := testDatabase(t, root)
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 9); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO session_organization(session_id,title,created_at,updated_at,activity_at)
		VALUES ('named','Release notes',1,1,1),('placeholder','New session',1,1,1),('untitled',NULL,1,1,1)`)
	if err := ensureExtensions(ctx, db); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"named": "2|0", "placeholder": "0|1", "untitled": "0|0"} {
		var stage int
		var automatic bool
		if err := db.QueryRow(`SELECT auto_title_stage, coalesce(title = auto_title, 0) FROM session_organization WHERE session_id=?`, id).Scan(&stage, &automatic); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%d|%d", stage, map[bool]int{false: 0, true: 1}[automatic]); got != want {
			t.Fatalf("%s: stage|automatic = %s, want %s", id, got, want)
		}
	}
	// An explicit downgrade drops the columns and keeps the titles.
	if err := migrateExtensions(ctx, db, 9); err != nil {
		t.Fatal(err)
	}
	var title string
	if err := db.QueryRow(`SELECT title FROM session_organization WHERE session_id='named'`).Scan(&title); err != nil || title != "Release notes" {
		t.Fatalf("title after downgrade = %q %v", title, err)
	}
}

func TestProfileExtensionLeavesOldUsageUntouched(t *testing.T) {
	ctx := context.Background()
	db := testDatabase(t, t.TempDir())
	if err := Migrate(ctx, db, 15); err != nil {
		t.Fatal(err)
	}
	if err := migrateExtensions(ctx, db, 14); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO turn_usage VALUES ('s','t','zotigo','shared','completed',0,0,7,0,0,0,7);
 INSERT INTO turn_usage_buckets VALUES(0,'shared','zotigo',0,1,7,0,0,0,7);
 CREATE TRIGGER no_touch BEFORE UPDATE ON turn_usage BEGIN SELECT RAISE(ABORT,'unexpected rewrite'); END;`)
	if err := ensureExtensions(ctx, db); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM turn_usage_profiles)+(SELECT COUNT(*) FROM turn_usage_profile_buckets)+COUNT(profile_name) FROM turn_usage`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected attribution %d %v", count, err)
	}
	if err := migrateExtensions(ctx, db, 14); err != nil {
		t.Fatal(err)
	}
}
