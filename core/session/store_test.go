package session

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/internal/testutil/catalogtest"
)

func TestFileStore_PutGet(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	// Create a session
	sess := &Session{
		Metadata: Metadata{
			ID:               "test_session_1",
			WorkingDirectory: "/tmp/test",
			ProfileName:      "gpt-high",
			ApprovalPolicy:   agent.ApprovalPolicyBypass,
			PromptConfig: PromptConfig{
				AgentInstructions:    "Answer for the support team.",
				ApprovalInstructions: "Ask before network writes.",
				ReviewAllTools:       true,
				Revision:             7,
			},
			Capabilities: Capabilities{ChannelToolsVersion: 1},
			LastPrompt:   "Hello world",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		},
		AgentSnapshot: agent.Snapshot{
			State: agent.StateIdle,
			UserContextState: &prompt.UserContextState{
				Version:  1,
				Sections: map[string]string{"environment": "digest"},
			},
			CreatedAt: time.Now(),
		},
		Turns: []Turn{
			{
				ID:                "turn_1",
				CreatedAt:         time.Now(),
				UpdatedAt:         time.Now(),
				UserPromptSummary: "hello",
				SafetyEvents: []SafetyEvent{
					{
						Timestamp:      time.Now(),
						TurnID:         "turn_1",
						ToolName:       "shell",
						DecisionSource: SafetyDecisionSourceClassifier,
						Decision:       SafetyDecisionAskUser,
						ContextSummary: ContextSummary{RequestContext: &protocol.RequestContext{
							Source: "feishu", Actor: protocol.RequestActor{ID: "ou_owner", Role: "owner"},
						}},
					},
				},
			},
		},
	}

	// Put
	err = store.Put(ctx, sess)
	if err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	// Get
	loaded, err := store.Get(ctx, "test_session_1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if loaded == nil {
		t.Fatal("Get returned nil")
	}
	if loaded.ID != sess.ID {
		t.Errorf("ID mismatch: got %s, want %s", loaded.ID, sess.ID)
	}
	if loaded.LastPrompt != sess.LastPrompt {
		t.Errorf("LastPrompt mismatch: got %s, want %s", loaded.LastPrompt, sess.LastPrompt)
	}
	if loaded.ProfileName != sess.ProfileName {
		t.Errorf("ProfileName mismatch: got %s, want %s", loaded.ProfileName, sess.ProfileName)
	}
	if loaded.ApprovalPolicy != agent.ApprovalPolicyBypass {
		t.Errorf("ApprovalPolicy mismatch: got %s, want %s", loaded.ApprovalPolicy, agent.ApprovalPolicyBypass)
	}
	if loaded.PromptConfig != sess.PromptConfig {
		t.Fatalf("PromptConfig mismatch: got %#v, want %#v", loaded.PromptConfig, sess.PromptConfig)
	}
	if loaded.AgentSnapshot.UserContextState == nil ||
		loaded.AgentSnapshot.UserContextState.Sections["environment"] != "digest" {
		t.Fatalf("user context state did not round-trip: %#v", loaded.AgentSnapshot.UserContextState)
	}
	if len(loaded.Turns) != 1 {
		t.Fatalf("Expected 1 turn, got %d", len(loaded.Turns))
	}
	if len(loaded.Turns[0].SafetyEvents) != 1 {
		t.Fatalf("Expected 1 safety event, got %d", len(loaded.Turns[0].SafetyEvents))
	}
	requestContext := loaded.Turns[0].SafetyEvents[0].ContextSummary.RequestContext
	if requestContext == nil || requestContext.Actor.ID != "ou_owner" || requestContext.Actor.Role != "owner" {
		t.Fatalf("request context did not round-trip: %+v", requestContext)
	}
}

func TestFileStoreGetRejectsTrailingJSON(t *testing.T) {
	rootDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sess := &Session{Metadata: Metadata{ID: "trailing-json"}}
	if err := store.Put(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rootDir, "sessions", sess.ID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte(` {}`)...), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), sess.ID); err == nil {
		t.Fatal("expected trailing JSON to be rejected")
	}
}

func TestFileStoreUpdateProfileRestoresSessionWhenIndexUpdateFails(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	now := time.Now().UTC()
	sess := &Session{Metadata: Metadata{
		ID:          "profile-rollback",
		ProfileName: "old",
		CreatedAt:   now,
		UpdatedAt:   now,
	}}
	if err := store.Put(context.Background(), sess); err != nil {
		t.Fatalf("put initial session: %v", err)
	}
	if err := store.index.close(); err != nil {
		t.Fatalf("close index: %v", err)
	}
	if err := store.UpdateProfile(context.Background(), sess.ID, "new", now.Add(time.Minute)); err == nil {
		t.Fatal("expected index update failure")
	}
	loaded, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("get rolled back session: %v", err)
	}
	if loaded == nil || loaded.ProfileName != "old" || !loaded.UpdatedAt.Equal(now) {
		t.Fatalf("expected previous session after failed put, got %#v", loaded)
	}
}

func TestFileStoreUpdateApprovalPolicyFailsSafeWhenIndexUpdateFails(t *testing.T) {
	tests := []struct {
		name              string
		initial           agent.ApprovalPolicy
		target            agent.ApprovalPolicy
		wantAuthoritative agent.ApprovalPolicy
		wantDerived       agent.ApprovalPolicy
	}{
		{
			name:              "upgrade keeps auto authoritative",
			initial:           agent.ApprovalPolicyAuto,
			target:            agent.ApprovalPolicyBypass,
			wantAuthoritative: agent.ApprovalPolicyAuto,
			wantDerived:       agent.ApprovalPolicyAuto,
		},
		{
			name:              "downgrade keeps auto authoritative",
			initial:           agent.ApprovalPolicyBypass,
			target:            agent.ApprovalPolicyAuto,
			wantAuthoritative: agent.ApprovalPolicyAuto,
			wantDerived:       agent.ApprovalPolicyBypass,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rootDir := catalogtest.NewRoot(t)
			store, err := NewFileStore(rootDir)
			if err != nil {
				t.Fatalf("create store: %v", err)
			}
			now := time.Now().UTC()
			sess := &Session{Metadata: Metadata{
				ID:             "approval-policy-fail-safe",
				ApprovalPolicy: tt.initial,
				CreatedAt:      now,
				UpdatedAt:      now,
			}}
			if err := store.Put(context.Background(), sess); err != nil {
				t.Fatalf("put initial session: %v", err)
			}
			if err := store.index.close(); err != nil {
				t.Fatalf("close index: %v", err)
			}
			if err := store.UpdateApprovalPolicy(context.Background(), sess.ID, tt.target, now.Add(time.Minute)); err == nil {
				t.Fatal("expected index update failure")
			}
			loaded, err := store.Get(context.Background(), sess.ID)
			if err != nil {
				t.Fatalf("get session: %v", err)
			}
			if loaded == nil || loaded.ApprovalPolicy != tt.wantAuthoritative {
				t.Fatalf("authoritative policy = %#v, want %q", loaded, tt.wantAuthoritative)
			}
			reg, err := store.loadRegistryStrict()
			if err != nil {
				t.Fatalf("load registry: %v", err)
			}
			if len(reg.Sessions) != 1 || reg.Sessions[0].ApprovalPolicy != tt.wantDerived {
				t.Fatalf("registry policy = %#v, want %q", reg.Sessions, tt.wantDerived)
			}

			reopened, err := NewFileStore(rootDir)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			defer reopened.Close()
			listed, err := reopened.List(context.Background(), ListFilter{})
			if err != nil {
				t.Fatalf("list reopened store: %v", err)
			}
			if len(listed) != 1 || listed[0].ApprovalPolicy != tt.wantDerived {
				t.Fatalf("indexed policy = %#v, want %q", listed, tt.wantDerived)
			}
			if tt.initial == agent.ApprovalPolicyBypass {
				if err := reopened.UpdateApprovalPolicy(context.Background(), sess.ID, agent.ApprovalPolicyAuto, now.Add(2*time.Minute)); err != nil {
					t.Fatalf("repair derived policy: %v", err)
				}
				listed, err = reopened.List(context.Background(), ListFilter{})
				if err != nil || len(listed) != 1 || listed[0].ApprovalPolicy != agent.ApprovalPolicyAuto {
					t.Fatalf("repaired indexed policy = %#v, err = %v", listed, err)
				}
			}
		})
	}
}

func TestFileStore_GetNotFound(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	// Get non-existent session
	sess, err := store.Get(ctx, "nonexistent")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sess != nil {
		t.Error("Expected nil for non-existent session")
	}
}

func TestFileStoreDeleteRemovesTriggerReceipts(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	for _, id := range []string{"deleted", "kept"} {
		if err := store.Put(ctx, &Session{Metadata: Metadata{ID: id, CreatedAt: time.Now(), UpdatedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
		for _, state := range []string{"pending", "fired", "cancelled"} {
			if _, err := store.index.db.ExecContext(ctx, `INSERT INTO triggers(id,session_id,kind,payload,expires_at,state) VALUES(?,?,'callback',?,?,?)`, id+state, id, `{"on_fire":"private instruction","callback_text":"private results"}`, time.Now().Unix(), state); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Delete(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{"deleted": 0, "kept": 3} {
		var count int
		if err := store.index.db.QueryRowContext(ctx, `SELECT count(*) FROM triggers WHERE session_id=?`, id).Scan(&count); err != nil || count != want {
			t.Fatalf("receipts for %s = %d want %d: %v", id, count, want, err)
		}
	}
}

func TestFileStoreDeleteRedactsPendingInboxBatch(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if err := store.Put(ctx, &Session{Metadata: Metadata{ID: "source", CreatedAt: time.Now(), UpdatedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.index.db.ExecContext(ctx, `INSERT INTO main_inbox(session_id,sequence) VALUES('source',1);
 INSERT INTO main_inbox_batches(id,entries,started_at,state,message) VALUES
 ('related','[{"session":"source","through":1}]',1,'pending','private'),('other','[{"session":"kept","through":1}]',2,'pending','keep')`); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "source"); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := store.index.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM main_inbox) +
 (SELECT count(*) FROM main_inbox_batches WHERE message='private' OR (id='related' AND state='pending') OR (id='other' AND message<>'keep'))`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal(remaining, err)
	}
}

func TestFileStore_Delete(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	// Create a session
	sess := &Session{
		Metadata: Metadata{
			ID:               "test_delete",
			WorkingDirectory: "/tmp/test",
			CreatedAt:        time.Now(),
			UpdatedAt:        time.Now(),
		},
	}

	// Put
	err = store.Put(ctx, sess)
	if err != nil {
		t.Fatalf("Put failed: %v", err)
	}
	imageDir := filepath.Join(tmpDir, "sessions", "test_delete.images")
	if err := os.MkdirAll(imageDir, 0700); err != nil {
		t.Fatalf("Create image dir failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(imageDir, "image.png"), []byte("image"), 0600); err != nil {
		t.Fatalf("Write image blob failed: %v", err)
	}
	if err := store.PutImageRefs(ctx, []ImageRef{{
		SessionID: sess.ID,
		Name:      "image.png",
		BlobPath:  filepath.Join("sessions", sess.ID+".images", "image.png"),
		MimeType:  "image/png",
	}}); err != nil {
		t.Fatalf("Put image ref failed: %v", err)
	}

	// Delete
	err = store.Delete(ctx, "test_delete")
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	// Get should return nil
	loaded, err := store.Get(ctx, "test_delete")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if loaded != nil {
		t.Error("Session should be deleted")
	}
	listed, err := store.List(ctx, ListFilter{WorkingDirectory: "/tmp/test"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("Deleted session should be removed from index, got %#v", listed)
	}
	if _, err := os.Stat(imageDir); !os.IsNotExist(err) {
		t.Fatalf("Image blob directory should be deleted, got err=%v", err)
	}
	if _, ok, err := store.GetImageRef(ctx, sess.ID, "image.png"); err != nil {
		t.Fatalf("Get image ref failed: %v", err)
	} else if ok {
		t.Fatalf("Image ref should be deleted with session")
	}
}

func TestFileStore_List(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	// Create multiple sessions
	sessions := []*Session{
		{
			Metadata: Metadata{
				ID:               "sess_1",
				WorkingDirectory: "/project/a",
				CreatedAt:        time.Now().Add(-2 * time.Hour),
				UpdatedAt:        time.Now().Add(-2 * time.Hour),
			},
		},
		{
			Metadata: Metadata{
				ID:               "sess_2",
				WorkingDirectory: "/project/a",
				CreatedAt:        time.Now().Add(-1 * time.Hour),
				UpdatedAt:        time.Now().Add(-1 * time.Hour),
			},
		},
		{
			Metadata: Metadata{
				ID:               "sess_3",
				WorkingDirectory: "/project/b",
				CreatedAt:        time.Now(),
				UpdatedAt:        time.Now(),
			},
		},
	}

	for _, s := range sessions {
		if err := store.Put(ctx, s); err != nil {
			t.Fatalf("Put failed: %v", err)
		}
	}

	// List all
	all, err := store.List(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("Expected 3 sessions, got %d", len(all))
	}

	// List by working directory
	projectA, err := store.List(ctx, ListFilter{WorkingDirectory: "/project/a"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(projectA) != 2 {
		t.Errorf("Expected 2 sessions for /project/a, got %d", len(projectA))
	}

	// List with limit
	limited, err := store.List(ctx, ListFilter{Limit: 1})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(limited) != 1 {
		t.Errorf("Expected 1 session, got %d", len(limited))
	}
}

func TestFileStore_ListUsesSQLiteIndex(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	sess := &Session{
		Metadata: Metadata{
			ID:               "sqlite_indexed",
			WorkingDirectory: "/project/sqlite",
			ProfileName:      "sqlite-profile",
			ApprovalPolicy:   agent.ApprovalPolicyBypass,
			PromptConfig: PromptConfig{
				AgentInstructions:    "Use the channel tone.",
				ApprovalInstructions: "Only allow workspace reads.",
				ReviewAllTools:       true,
				Revision:             4,
			},
			LastPrompt: "hello sqlite",
			CreatedAt:  time.Now().Add(-time.Hour),
			UpdatedAt:  time.Now(),
		},
	}
	if err := store.Put(ctx, sess); err != nil {
		t.Fatalf("Put failed: %v", err)
	}
	if err := os.WriteFile(store.registryPath, []byte(`{"sessions":[]}`), 0644); err != nil {
		t.Fatalf("overwrite legacy registry: %v", err)
	}

	listed, err := store.List(ctx, ListFilter{WorkingDirectory: "/project/sqlite"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("Expected 1 indexed session, got %d", len(listed))
	}
	if listed[0].ID != "sqlite_indexed" {
		t.Fatalf("Expected sqlite_indexed, got %s", listed[0].ID)
	}
	if listed[0].LastPrompt != "hello sqlite" {
		t.Fatalf("Expected LastPrompt to round trip, got %q", listed[0].LastPrompt)
	}
	if listed[0].ProfileName != "sqlite-profile" {
		t.Fatalf("Expected ProfileName to round trip, got %q", listed[0].ProfileName)
	}
	if listed[0].ApprovalPolicy != agent.ApprovalPolicyBypass {
		t.Fatalf("Expected ApprovalPolicy to round trip, got %q", listed[0].ApprovalPolicy)
	}
	if listed[0].PromptConfig != sess.PromptConfig {
		t.Fatalf("Expected PromptConfig to round trip through SQLite, got %#v", listed[0].PromptConfig)
	}
	if listed[0].Capabilities != sess.Capabilities {
		t.Fatalf("Expected Capabilities to round trip through SQLite, got %#v", listed[0].Capabilities)
	}
}

func TestFileStore_SQLiteIndexMigratesProfileName(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "session_index.sqlite"))
	if err != nil {
		t.Fatalf("open legacy index: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		working_directory TEXT NOT NULL,
		last_prompt TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatalf("create legacy sessions table: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy index: %v", err)
	}

	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("open migrated store: %v", err)
	}
	defer store.Close()
	now := time.Now()
	if err := store.Put(context.Background(), &Session{Metadata: Metadata{
		ID:               "migrated-profile",
		WorkingDirectory: "/project/migrated",
		ProfileName:      "gpt-high",
		CreatedAt:        now,
		UpdatedAt:        now,
	}}); err != nil {
		t.Fatalf("put migrated session: %v", err)
	}
	listed, err := store.List(context.Background(), ListFilter{})
	if err != nil {
		t.Fatalf("list migrated sessions: %v", err)
	}
	if len(listed) != 1 || listed[0].ProfileName != "gpt-high" {
		t.Fatalf("expected migrated profile name, got %#v", listed)
	}
	if listed[0].ApprovalPolicy != agent.ApprovalPolicyAuto {
		t.Fatalf("expected migrated approval policy auto, got %#v", listed)
	}
	if listed[0].PromptConfig != (PromptConfig{}) {
		t.Fatalf("expected migrated prompt config to use zero defaults, got %#v", listed[0].PromptConfig)
	}
}

func TestFileStore_RuntimeMetadataAndBackendBindingRoundTrip(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Now().UTC()
	session := &Session{Metadata: Metadata{
		ID: "codex-session", WorkingDirectory: t.TempDir(), Agent: "codex",
		ProfileName: "__zotigo_backend__:codex", Model: "gpt-5.6-luna", ReasoningEffort: "medium",
		CreatedAt: now, UpdatedAt: now,
	}}
	if err := store.Put(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateBackendBinding(ctx, session.ID, "codex", "", "thread-1", "codex-test"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateBackendBinding(ctx, session.ID, "codex", "", "thread-1", "codex-test"); err != nil {
		t.Fatalf("idempotent binding replay: %v", err)
	}
	if err := store.UpdateBackendBinding(ctx, session.ID, "codex", "", "thread-2", "codex-test"); err == nil {
		t.Fatal("expected conflicting conversation binding to fail")
	}
	loaded, err := store.Get(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent != "codex" || loaded.Model != "gpt-5.6-luna" || loaded.ReasoningEffort != "medium" || loaded.ConversationID != "thread-1" {
		t.Fatalf("loaded runtime metadata = %#v", loaded.Metadata)
	}
	listed, err := store.List(ctx, ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ConversationID != "thread-1" || listed[0].Agent != "codex" {
		t.Fatalf("listed runtime metadata = %#v", listed)
	}
}

func TestFileStore_GetDefaultsMissingApprovalPolicyToAuto(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC()
	data, err := json.Marshal(&Session{Metadata: Metadata{ID: "legacy-policy", CreatedAt: now, UpdatedAt: now}})
	if err != nil {
		t.Fatalf("marshal legacy session: %v", err)
	}
	if err := os.WriteFile(store.sessionPath("legacy-policy"), data, 0644); err != nil {
		t.Fatalf("write legacy session: %v", err)
	}
	loaded, err := store.Get(context.Background(), "legacy-policy")
	if err != nil {
		t.Fatalf("get legacy session: %v", err)
	}
	if loaded.ApprovalPolicy != agent.ApprovalPolicyAuto {
		t.Fatalf("approval policy = %q, want auto", loaded.ApprovalPolicy)
	}
}

func TestFileStore_SQLiteIndexOrdersAndLimits(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	base := time.Now().Add(-3 * time.Hour)
	for idx, id := range []string{"oldest", "middle", "newest"} {
		if err := store.Put(ctx, &Session{Metadata: Metadata{
			ID:               id,
			WorkingDirectory: "/project/order",
			CreatedAt:        base.Add(time.Duration(idx) * time.Hour),
			UpdatedAt:        base.Add(time.Duration(idx) * time.Hour),
		}}); err != nil {
			t.Fatalf("Put %s failed: %v", id, err)
		}
	}

	listed, err := store.List(ctx, ListFilter{
		WorkingDirectory: "/project/order",
		OrderBy:          OrderByUpdatedDesc,
		Limit:            2,
	})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("Expected 2 sessions, got %d", len(listed))
	}
	if listed[0].ID != "newest" || listed[1].ID != "middle" {
		t.Fatalf("Unexpected order: %s, %s", listed[0].ID, listed[1].ID)
	}
}

func TestFileStore_SQLiteIndexOrdersZeroAndNonZeroNanosecondTimes(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	earlier := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	later := time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC)
	for _, meta := range []Metadata{
		{ID: "earlier_zero_nano", WorkingDirectory: "/project/time", CreatedAt: earlier, UpdatedAt: earlier},
		{ID: "later_one_nano", WorkingDirectory: "/project/time", CreatedAt: later, UpdatedAt: later},
	} {
		if err := store.Put(ctx, &Session{Metadata: meta}); err != nil {
			t.Fatalf("Put %s failed: %v", meta.ID, err)
		}
	}

	desc, err := store.List(ctx, ListFilter{WorkingDirectory: "/project/time", OrderBy: OrderByUpdatedDesc})
	if err != nil {
		t.Fatalf("List desc failed: %v", err)
	}
	if desc[0].ID != "later_one_nano" || desc[1].ID != "earlier_zero_nano" {
		t.Fatalf("Unexpected desc order: %s, %s", desc[0].ID, desc[1].ID)
	}
	asc, err := store.List(ctx, ListFilter{WorkingDirectory: "/project/time", OrderBy: OrderByCreatedAsc})
	if err != nil {
		t.Fatalf("List asc failed: %v", err)
	}
	if asc[0].ID != "earlier_zero_nano" || asc[1].ID != "later_one_nano" {
		t.Fatalf("Unexpected asc order: %s, %s", asc[0].ID, asc[1].ID)
	}
}

func TestFileStore_SQLiteIndexOrdersEqualTimestampsByID(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"sess_a", "sess_c", "sess_b"} {
		if err := store.Put(ctx, &Session{Metadata: Metadata{
			ID:               id,
			WorkingDirectory: "/project/tie",
			CreatedAt:        ts,
			UpdatedAt:        ts,
		}}); err != nil {
			t.Fatalf("Put %s failed: %v", id, err)
		}
	}

	desc, err := store.List(ctx, ListFilter{WorkingDirectory: "/project/tie", OrderBy: OrderByUpdatedDesc})
	if err != nil {
		t.Fatalf("List desc failed: %v", err)
	}
	if desc[0].ID != "sess_c" || desc[1].ID != "sess_b" || desc[2].ID != "sess_a" {
		t.Fatalf("Unexpected desc tiebreak order: %#v", desc)
	}
	asc, err := store.List(ctx, ListFilter{WorkingDirectory: "/project/tie", OrderBy: OrderByCreatedAsc})
	if err != nil {
		t.Fatalf("List asc failed: %v", err)
	}
	if asc[0].ID != "sess_a" || asc[1].ID != "sess_b" || asc[2].ID != "sess_c" {
		t.Fatalf("Unexpected asc tiebreak order: %#v", asc)
	}
}

func TestFileStore_SQLiteImageRefs(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	ref := ImageRef{
		SessionID: "sess_images",
		Name:      "image.png",
		BlobPath:  filepath.Join("sessions", "sess_images.images", "image.png"),
		MimeType:  "image/png",
		SizeBytes: 10,
		Width:     1,
		Height:    2,
		CreatedAt: time.Now(),
	}
	if err := store.PutImageRefs(ctx, []ImageRef{ref}); err != nil {
		t.Fatalf("PutImageRefs failed: %v", err)
	}
	got, ok, err := store.GetImageRef(ctx, "sess_images", "image.png")
	if err != nil {
		t.Fatalf("GetImageRef failed: %v", err)
	}
	if !ok {
		t.Fatalf("Expected image ref")
	}
	if got.BlobPath != ref.BlobPath || got.MimeType != ref.MimeType || got.SizeBytes != ref.SizeBytes || got.Width != ref.Width || got.Height != ref.Height {
		t.Fatalf("Unexpected image ref: %#v", got)
	}
	if err := store.DeleteImageRefs(ctx, "sess_images", []string{"image.png"}); err != nil {
		t.Fatalf("DeleteImageRefs failed: %v", err)
	}
	if _, ok, err := store.GetImageRef(ctx, "sess_images", "image.png"); err != nil {
		t.Fatalf("GetImageRef after delete failed: %v", err)
	} else if ok {
		t.Fatalf("Expected image ref to be deleted")
	}
}

func TestFileStore_SQLiteIndexRepairsExistingSessionFiles(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsDir := filepath.Join(tmpDir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		t.Fatalf("Create sessions dir failed: %v", err)
	}
	sess := &Session{Metadata: Metadata{
		ID:               "legacy_file",
		WorkingDirectory: "/project/legacy",
		CreatedAt:        time.Now().Add(-time.Hour),
		UpdatedAt:        time.Now(),
	}}
	data, err := json.Marshal(sess)
	if err != nil {
		t.Fatalf("Marshal session failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "legacy_file.json"), data, 0644); err != nil {
		t.Fatalf("Write legacy session failed: %v", err)
	}

	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	listed, err := store.List(context.Background(), ListFilter{WorkingDirectory: "/project/legacy"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "legacy_file" {
		t.Fatalf("Expected repaired legacy_file index row, got %#v", listed)
	}
}

func TestFileStore_SQLiteIndexBootstrapSkipsCorruptSessionFiles(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsDir := filepath.Join(tmpDir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		t.Fatalf("Create sessions dir failed: %v", err)
	}
	valid := &Session{Metadata: Metadata{
		ID:               "valid_file",
		WorkingDirectory: "/project/bootstrap",
		CreatedAt:        time.Now().Add(-time.Hour),
		UpdatedAt:        time.Now(),
	}}
	data, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("Marshal session failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "valid_file.json"), data, 0644); err != nil {
		t.Fatalf("Write valid session failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "corrupt.json"), []byte(`{not-json`), 0644); err != nil {
		t.Fatalf("Write corrupt session failed: %v", err)
	}

	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store with corrupt bootstrap file: %v", err)
	}
	defer store.Close()

	listed, err := store.List(context.Background(), ListFilter{WorkingDirectory: "/project/bootstrap"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "valid_file" {
		t.Fatalf("Expected valid_file index row, got %#v", listed)
	}
}

func TestFileStore_SQLiteIndexSyncsLegacyRegistryAfterBootstrap(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	ctx := context.Background()
	existing := Metadata{
		ID:               "existing",
		WorkingDirectory: "/project/existing",
		CreatedAt:        time.Now().Add(-2 * time.Hour),
		UpdatedAt:        time.Now().Add(-2 * time.Hour),
	}
	if err := store.Put(ctx, &Session{Metadata: existing}); err != nil {
		t.Fatalf("Put existing failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	legacy := Metadata{
		ID:               "legacy_after_rollback",
		WorkingDirectory: "/project/legacy-after-rollback",
		LastPrompt:       "created by old version",
		CreatedAt:        time.Now().Add(-time.Hour),
		UpdatedAt:        time.Now(),
	}
	sessData, err := json.Marshal(&Session{Metadata: legacy})
	if err != nil {
		t.Fatalf("Marshal legacy session failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "sessions", "legacy_after_rollback.json"), sessData, 0644); err != nil {
		t.Fatalf("Write legacy session failed: %v", err)
	}
	regData, err := json.Marshal(registry{Sessions: []Metadata{existing, legacy}})
	if err != nil {
		t.Fatalf("Marshal registry failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "registry.json"), regData, 0644); err != nil {
		t.Fatalf("Write legacy registry failed: %v", err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(tmpDir, "registry.json"), future, future); err != nil {
		t.Fatalf("Chtimes registry failed: %v", err)
	}

	reopened, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Reopen store failed: %v", err)
	}
	defer reopened.Close()

	listed, err := reopened.List(ctx, ListFilter{WorkingDirectory: "/project/legacy-after-rollback"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "legacy_after_rollback" {
		t.Fatalf("Expected legacy registry session in SQLite index, got %#v", listed)
	}
	if listed[0].LastPrompt != "created by old version" {
		t.Fatalf("Expected LastPrompt from legacy registry, got %q", listed[0].LastPrompt)
	}
}

func TestFileStore_SQLiteIndexDoesNotResyncOwnLegacyRegistryWrite(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsDir := filepath.Join(tmpDir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		t.Fatalf("Create sessions dir failed: %v", err)
	}
	existing := &Session{Metadata: Metadata{
		ID:               "existing_from_files",
		WorkingDirectory: "/project/bootstrap-existing",
		CreatedAt:        time.Now().Add(-2 * time.Hour),
		UpdatedAt:        time.Now().Add(-2 * time.Hour),
	}}
	data, err := json.Marshal(existing)
	if err != nil {
		t.Fatalf("Marshal existing session failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "existing_from_files.json"), data, 0644); err != nil {
		t.Fatalf("Write existing session failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "registry.json"), []byte(`{not-json`), 0644); err != nil {
		t.Fatalf("Write invalid registry failed: %v", err)
	}

	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Create store failed: %v", err)
	}
	ctx := context.Background()
	createdByNewVersion := &Session{Metadata: Metadata{
		ID:               "created_by_new_version",
		WorkingDirectory: "/project/bootstrap-existing",
		LastPrompt:       "new write",
		CreatedAt:        time.Now().Add(-time.Hour),
		UpdatedAt:        time.Now(),
	}}
	if err := store.Put(ctx, createdByNewVersion); err != nil {
		t.Fatalf("Put new session failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	reopened, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Reopen store failed: %v", err)
	}
	defer reopened.Close()

	listed, err := reopened.List(ctx, ListFilter{WorkingDirectory: "/project/bootstrap-existing"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	ids := make(map[string]bool)
	for _, meta := range listed {
		ids[meta.ID] = true
	}
	if !ids["existing_from_files"] || !ids["created_by_new_version"] {
		t.Fatalf("Expected bootstrap and new sessions to remain indexed, got %#v", listed)
	}
}

func TestFileStore_Lock(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	// Lock
	err = store.Lock(ctx, "test_lock")
	if err != nil {
		t.Fatalf("Lock failed: %v", err)
	}

	// IsLocked should return true
	locked, err := store.IsLocked(ctx, "test_lock")
	if err != nil {
		t.Fatalf("IsLocked failed: %v", err)
	}
	if !locked {
		t.Error("Expected session to be locked")
	}

	// Lock again should fail
	err = store.Lock(ctx, "test_lock")
	if err == nil {
		t.Error("Expected error when locking already locked session")
	}

	// Unlock
	err = store.Unlock(ctx, "test_lock")
	if err != nil {
		t.Fatalf("Unlock failed: %v", err)
	}

	// IsLocked should return false
	locked, err = store.IsLocked(ctx, "test_lock")
	if err != nil {
		t.Fatalf("IsLocked failed: %v", err)
	}
	if locked {
		t.Error("Expected session to be unlocked")
	}
}

func TestFileStore_LockAcrossProcesses(t *testing.T) {
	if os.Getenv("ZOTIGO_LOCK_HELPER") == "1" {
		root := os.Getenv("ZOTIGO_LOCK_ROOT")
		store, err := NewFileStore(root)
		if err != nil {
			t.Fatalf("create helper store: %v", err)
		}
		defer store.Close()
		if err := store.Lock(context.Background(), "cross-process"); err != nil {
			t.Fatalf("lock helper session: %v", err)
		}
		fmt.Fprintln(os.Stdout, "ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		if err := store.Unlock(context.Background(), "cross-process"); err != nil {
			t.Fatalf("unlock helper session: %v", err)
		}
		return
	}

	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	cmd := exec.Command(executable, "-test.run=^TestFileStore_LockAcrossProcesses$")
	cmd.Env = append(os.Environ(), "ZOTIGO_LOCK_HELPER=1", "ZOTIGO_LOCK_ROOT="+root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("open helper stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("open helper stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("wait for helper lock: line=%q err=%v", scanner.Text(), scanner.Err())
	}
	store, err := NewFileStore(root)
	if err != nil {
		t.Fatalf("create parent store: %v", err)
	}
	defer store.Close()
	if err := store.Lock(context.Background(), "cross-process"); !errors.Is(err, ErrSessionLocked) {
		t.Fatalf("expected cross-process session lock, got %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatalf("release helper: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait helper: %v", err)
	}
}

func TestFileStore_LockCleansStalePID(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	if err := os.WriteFile(store.lockPath("stale_lock"), []byte("99999999"), 0644); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}

	if err := store.Lock(ctx, "stale_lock"); err != nil {
		t.Fatalf("expected stale lock to be cleaned up: %v", err)
	}
	defer func() { _ = store.Unlock(ctx, "stale_lock") }()

	data, err := os.ReadFile(store.lockPath("stale_lock"))
	if err != nil {
		t.Fatalf("read refreshed lock: %v", err)
	}
	if string(data) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("expected refreshed lock pid %d, got %q", os.Getpid(), string(data))
	}
}

func TestFileStore_LockIsExclusive(t *testing.T) {
	tmpDir := catalogtest.NewRoot(t)
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	var success atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.Lock(ctx, "exclusive_lock"); err == nil {
				success.Add(1)
			}
		}()
	}
	wg.Wait()
	defer func() { _ = store.Unlock(ctx, "exclusive_lock") }()

	if got := success.Load(); got != 1 {
		t.Fatalf("expected exactly one lock acquisition, got %d", got)
	}
}

func TestFileStore_Get_BackfillsMissingTurns(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer store.Close()

	raw := `{
  "id": "legacy_session",
  "working_directory": "/tmp/test",
  "created_at": "2026-01-01T00:00:00Z",
  "updated_at": "2026-01-01T00:00:00Z",
  "agent_snapshot": {
    "state": "idle",
    "created_at": "2026-01-01T00:00:00Z"
  }
}`
	sessionPath := store.sessionPath("legacy_session")
	if err := os.WriteFile(sessionPath, []byte(raw), 0644); err != nil {
		t.Fatalf("Failed to write legacy session: %v", err)
	}

	loaded, err := store.Get(context.Background(), "legacy_session")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if loaded == nil {
		t.Fatal("Expected loaded session")
	}
	if loaded.Turns == nil {
		t.Fatal("Expected missing turns to be backfilled")
	}
	if len(loaded.Turns) != 0 {
		t.Fatalf("Expected no turns, got %d", len(loaded.Turns))
	}
}

func TestSwitchRuntimeRestoresSourceAfterIndexFailure(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sess := &Session{Metadata: Metadata{ID: "switch-rollback", Agent: "codex", Model: "initial", ReasoningEffort: "medium", ConversationID: "source", CreatedAt: now, UpdatedAt: now}, RuntimeHandoff: "source history", SnapshotVersion: 9}
	if err := store.Put(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if err := store.index.close(); err != nil {
		t.Fatal(err)
	}
	if err := store.SwitchRuntime(t.Context(), sess.ID, "zotigo", "local", "", "", "new history"); err == nil {
		t.Fatal("expected failed switch")
	}
	got, err := store.Get(t.Context(), sess.ID)
	if err != nil || got == nil || got.Agent != "codex" || got.ConversationID != "source" || got.RuntimeHandoff != sess.RuntimeHandoff || got.SnapshotVersion != 9 {
		t.Fatalf("lost original session after failed switch: %+v %v", got, err)
	}
}

func TestDeleteRollsBackAllCatalogRowsAndCanRetry(t *testing.T) {
	store, err := NewFileStore(catalogtest.NewRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if err := store.Put(ctx, &Session{Metadata: Metadata{ID: "retry", CreatedAt: time.Now(), UpdatedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	db := store.index.db
	if _, err = db.Exec(`INSERT INTO display_items(session_id,sequence,message_at,dialogue,offset,length) VALUES('retry',1,1,1,0,1);
	INSERT INTO display_index_files(session_id,size,mtime) VALUES('retry',1,1);
	INSERT INTO session_read_state(session_id) VALUES('retry');
	CREATE TRIGGER interrupt_delete BEFORE DELETE ON session_read_state BEGIN SELECT RAISE(ABORT,'interrupted'); END;`); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var n int
		err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM sessions WHERE id='retry') +
			(SELECT COUNT(*) FROM display_items WHERE session_id='retry') +
			(SELECT COUNT(*) FROM display_index_files WHERE session_id='retry') +
			(SELECT COUNT(*) FROM session_read_state WHERE session_id='retry')`).Scan(&n)
		if err != nil || n != want {
			t.Fatalf("catalog rows = %d, want %d: %v", n, want, err)
		}
	}
	if err = store.Delete(ctx, "retry"); err == nil {
		t.Fatal("expected interrupted delete")
	}
	check(4)
	if got, err := store.Get(ctx, "retry"); err != nil || got == nil || got.ID != "retry" {
		t.Fatalf("session not readable after rollback: %v %v", got, err)
	}
	if _, err = db.Exec("DROP TRIGGER interrupt_delete"); err != nil {
		t.Fatal(err)
	}
	if err = store.Delete(ctx, "retry"); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestSessionWritersSerializeAcrossStores(t *testing.T) {
	root := catalogtest.NewRoot(t)
	first, err := NewFileStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewFileStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ctx := t.Context()
	session := &Session{Metadata: Metadata{ID: "shared", CreatedAt: time.Now(), UpdatedAt: time.Now()}}
	if err := first.Put(ctx, session); err != nil {
		t.Fatal(err)
	}
	unlock, err := first.lockSessionWrite(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer unlock()
		for _, write := range []func(context.Context) error{
			func(ctx context.Context) error { return second.Put(ctx, session) },
			func(ctx context.Context) error { return second.Delete(ctx, session.ID) },
			func(ctx context.Context) error { return second.UpdateProfile(ctx, session.ID, "new", time.Now()) },
			func(ctx context.Context) error {
				return second.UpdateBackendBinding(ctx, session.ID, "zotigo", "", "c", "1")
			},
		} {
			wait, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
			err := write(wait)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("writer bypassed lock: %v", err)
			}
		}
	}()
	if err := second.Delete(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	if err := first.Put(ctx, session); err != nil {
		t.Fatal(err)
	}
	if got, err := second.Get(ctx, session.ID); err != nil || got == nil {
		t.Fatalf("replacement missing: %v", err)
	}
}
