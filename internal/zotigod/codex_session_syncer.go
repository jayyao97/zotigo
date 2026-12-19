package zotigod

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	zotigosession "github.com/jayyao97/zotigo/core/session"
	zotigoworkspace "github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/zotigod/codexworker"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

const (
	codexSessionSyncInterval = 10 * time.Second
	codexSessionSyncVersion  = 4
)

type codexSessionSyncFailure struct {
	sessionID string
	err       error
}

func (e *codexSessionSyncFailure) Error() string {
	return fmt.Sprintf("sync session %s: %v", e.sessionID, e.err)
}

func (e *codexSessionSyncFailure) Unwrap() error { return e.err }

type codexSessionSyncer struct {
	host       codexapp.HostProvider
	store      zotigosession.Store
	items      sessionlog.ItemSource
	catalog    *zotigoworkspace.Store
	registry   *sessionRegistry
	sessionOps *sessionOperationLocks
	mu         sync.Mutex
	lastCheck  time.Time
	// onTurnsSynced runs after completed turns were imported for a session.
	onTurnsSynced func(sessionID string)
}

type backendActivityUpdater interface {
	UpdateBackendActivity(context.Context, string, time.Time, int) error
}

func newCodexSessionSyncer(host codexapp.HostProvider, store zotigosession.Store, items sessionlog.ItemSource, catalog *zotigoworkspace.Store, registry *sessionRegistry, sessionOps *sessionOperationLocks) *codexSessionSyncer {
	return &codexSessionSyncer{host: host, store: store, items: items, catalog: catalog, registry: registry, sessionOps: sessionOps}
}

func (s *codexSessionSyncer) Sync(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.lastCheck) < codexSessionSyncInterval {
		return nil
	}
	metadata, err := s.store.List(ctx, zotigosession.ListFilter{OrderBy: zotigosession.OrderByUpdatedDesc})
	if err != nil {
		return fmt.Errorf("list sessions for Codex sync: %w", err)
	}
	candidates := make([]zotigosession.Metadata, 0)
	for _, meta := range metadata {
		if meta.Agent != "codex" || meta.ConversationID == "" {
			continue
		}
		candidates = append(candidates, meta)
	}
	if len(candidates) == 0 {
		s.lastCheck = time.Now()
		return nil
	}

	lease, err := s.host.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire Codex metadata connection: %w", err)
	}
	defer func() { _ = lease.Release() }()
	activity, err := codexworker.ListThreadActivity(ctx, lease.RPC, candidates)
	if err != nil {
		return err
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return activity[candidates[i].ConversationID].Before(activity[candidates[j].ConversationID])
	})
	var syncErrors []error
	for _, meta := range candidates {
		backendUpdatedAt, ok := activity[meta.ConversationID]
		if !ok || (!backendUpdatedAt.After(meta.BackendUpdatedAt) && meta.BackendSyncVersion >= codexSessionSyncVersion) {
			continue
		}
		if err := s.syncCandidate(ctx, lease.RPC, meta); err != nil {
			syncErrors = append(syncErrors, &codexSessionSyncFailure{sessionID: meta.ID, err: err})
		}
	}
	result := errors.Join(syncErrors...)
	if result == nil {
		s.lastCheck = time.Now()
	}
	return result
}

func (s *codexSessionSyncer) syncCandidate(ctx context.Context, rpc codexapp.RPC, meta zotigosession.Metadata) error {
	unlockOperation := func() {}
	if s.sessionOps != nil {
		unlockOperation = s.sessionOps.lock(meta.ID)
	}
	defer unlockOperation()
	// The candidate list predates the session lock. A runtime switch may
	// have retired this thread, even if the user has already switched back.
	if s.sessionOps != nil {
		current, err := s.store.Get(ctx, meta.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Agent != "codex" || current.ConversationID != meta.ConversationID {
			return nil
		}
	}
	locker, ok := s.store.(interface {
		LockHistorySync(context.Context, string) (func(), error)
	})
	if !ok {
		return errors.New("session store does not support isolated history sync locking")
	}
	unlock, err := locker.LockHistorySync(ctx, meta.ID)
	if err != nil {
		return fmt.Errorf("lock session history sync: %w", err)
	}
	defer unlock()
	return s.syncSession(ctx, rpc, meta)
}

func (s *codexSessionSyncer) syncSession(ctx context.Context, rpc codexapp.RPC, meta zotigosession.Metadata) error {
	snapshotUpdatedAt, err := s.importHistory(ctx, rpc, meta, false)
	if err != nil {
		return err
	}
	updater, ok := s.store.(backendActivityUpdater)
	if !ok {
		return fmt.Errorf("session store does not support backend activity updates")
	}
	if s.catalog != nil {
		if _, err := s.catalog.RecordSessionActivity(ctx, meta.ID, snapshotUpdatedAt); err != nil {
			return fmt.Errorf("record catalog activity: %w", err)
		}
	}
	if err := updater.UpdateBackendActivity(ctx, meta.ID, snapshotUpdatedAt, codexSessionSyncVersion); err != nil {
		return fmt.Errorf("persist backend activity: %w", err)
	}
	// Turns finished in Codex's own apps never send this daemon an idle
	// message, so imported history is named here.
	if s.onTurnsSynced != nil {
		s.onTurnsSynced(meta.ID)
	}
	return nil
}

// The caller owns the session and history locks. A handoff also requires
// every source turn to be terminal before detaching the Codex thread.
func (s *codexSessionSyncer) importHistory(ctx context.Context, rpc codexapp.RPC, meta zotigosession.Metadata, switching bool) (time.Time, error) {
	var history codexworker.ThreadSnapshot
	if err := rpc.Call(ctx, "thread/read", map[string]any{
		"threadId": meta.ConversationID, "includeTurns": false,
	}, &history); err != nil {
		return time.Time{}, fmt.Errorf("read changed thread: %w", err)
	}
	if history.Thread.ID != meta.ConversationID {
		return time.Time{}, fmt.Errorf("read changed thread: got thread %q, want %q", history.Thread.ID, meta.ConversationID)
	}
	if history.Thread.UpdatedAt <= 0 {
		return time.Time{}, fmt.Errorf("read changed thread: missing updatedAt")
	}
	snapshotUpdatedAt := time.Unix(history.Thread.UpdatedAt, 0).UTC()
	turns, err := codexworker.ReadThreadHistory(ctx, rpc, meta.ConversationID)
	if err != nil {
		return time.Time{}, err
	}
	if switching {
		for _, turn := range turns {
			switch turn.Status {
			case "completed", "failed", "interrupted":
			default:
				return time.Time{}, errors.New("unfinished turn in Codex thread")
			}
		}
	}
	if err := codexworker.SyncCompletedTurns(ctx, s.items, meta.ID, snapshotUpdatedAt, turns); err != nil {
		return time.Time{}, err
	}
	return snapshotUpdatedAt, nil
}

// Bypass the catalog sync throttle and second-resolution activity timestamps.
// Check the bound thread both before summarizing and before committing.
func (s *codexSessionSyncer) syncForSwitch(ctx context.Context, store *zotigosession.FileStore, meta zotigosession.Metadata) error {
	if s == nil || s.host == nil {
		return errors.New("cannot access Codex history")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lease, err := s.host.Acquire(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lease.Release() }()
	unlock, err := store.LockHistorySync(ctx, meta.ID)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = s.importHistory(ctx, lease.RPC, meta, true)
	return err
}
