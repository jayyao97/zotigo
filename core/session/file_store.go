package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/gofrs/flock"
	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
)

const (
	displayLogTailScanBlockSize = 4096
	lockFileWriteGrace          = time.Second
)

var displayLogAppendMu sync.Mutex

// FileStore implements Store using the local filesystem.
// Sessions are stored as JSON files in a configurable directory.
type FileStore struct {
	rootDir      string
	registryPath string
	index        *sessionIndex
	mu           sync.RWMutex
}

// NewFileStore creates a new file-based session store.
// If rootDir is empty, it defaults to ~/.zotigo
func NewFileStore(rootDir string) (*FileStore, error) {
	if rootDir == "" {
		dir, err := config.StateDir()
		if err != nil {
			return nil, err
		}
		rootDir = dir
	}

	sessionsDir := filepath.Join(rootDir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create sessions directory: %w", err)
	}

	index, err := openSessionIndex(rootDir)
	if err != nil {
		return nil, err
	}

	store := &FileStore{
		rootDir:      rootDir,
		registryPath: filepath.Join(rootDir, "registry.json"),
		index:        index,
	}
	if err := store.bootstrapSessionIndex(); err != nil {
		_ = index.close()
		return nil, err
	}
	return store, nil
}

func (s *FileStore) RootDir() string {
	return s.rootDir
}

// Get retrieves a session by ID.
func (s *FileStore) Get(ctx context.Context, id string) (*Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	path := s.sessionPath(id)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read session file: %w", err)
	}

	var sess Session
	if err := decodeSession(data, &sess); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session: %w", err)
	}
	sess.EnsureInitialized()
	return &sess, nil
}

func decodeSession(data []byte, sess *Session) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(sess); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected data after session JSON")
	}
	return nil
}

// Put stores a session.
func (s *FileStore) Put(ctx context.Context, sess *Session) error {
	unlock, err := s.lockSessionWrite(ctx, sess.ID)
	if err != nil {
		return err
	}
	defer unlock()
	sess.EnsureInitialized()

	path := s.sessionPath(sess.ID)
	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal session: %w", err)
	}
	if err := writeFileAtomic(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write session file: %w", err)
	}
	if err := s.index.upsert(ctx, sess.Metadata); err != nil {
		return err
	}

	// Keep the legacy registry file updated for compatibility. List uses SQLite.
	if err := s.updateRegistry(sess.Metadata); err != nil {
		return err
	}
	return s.recordLegacyRegistryMTime(ctx)
}

// SwitchRuntime replaces provider-owned state in a single session file update.
// The caller holds the session lock and has checked for pending input and WAL.
// Display history, approval policy, capabilities and the catalog ID stay intact.
func (s *FileStore) SwitchRuntime(ctx context.Context, id, runtime, profile, model, effort, handoff string) error {
	return s.updateMetadata(ctx, id, func(sess *Session) metadataUpdatePlan {
		sess.Agent, sess.ProfileName, sess.Model, sess.ReasoningEffort = runtime, profile, model, effort
		sess.ConversationID, sess.BackendVersion, sess.BackendSyncVersion = "", "", 0
		sess.BackendUpdatedAt = time.Time{}
		sess.UpdatedAt = time.Now().UTC()
		sess.AgentSnapshot = agent.Snapshot{State: agent.StateIdle, CreatedAt: sess.UpdatedAt}
		sess.RuntimeHandoff = handoff
		sess.SnapshotVersion++
		sess.CommittedRuntimeWALID, sess.CommittedRuntimeWALSeq = "", 0
		sess.Turns = []Turn{}
		sess.ForkPoints = nil
		return metadataUpdatePlan{restoreAuthoritativeOnFailure: true}
	})
}

// UpdateProfile updates only profile metadata and restores every persisted view
// if a derived index or legacy registry write fails.
func (s *FileStore) UpdateProfile(ctx context.Context, id string, profileName string, updatedAt time.Time) error {
	return s.updateMetadata(ctx, id, func(sess *Session) metadataUpdatePlan {
		sess.ProfileName = profileName
		sess.UpdatedAt = updatedAt
		return metadataUpdatePlan{restoreAuthoritativeOnFailure: true}
	})
}

// UpdateApprovalPolicy updates approval policy metadata in a fail-safe order so
// interrupted writes can only make derived views overestimate runtime access.
func (s *FileStore) UpdateApprovalPolicy(ctx context.Context, id string, policy agent.ApprovalPolicy, updatedAt time.Time) error {
	return s.updateMetadata(ctx, id, func(sess *Session) metadataUpdatePlan {
		loweringPermissions := sess.ApprovalPolicy == agent.ApprovalPolicyBypass && policy == agent.ApprovalPolicyAuto
		sess.ApprovalPolicy = policy
		sess.UpdatedAt = updatedAt
		// During upgrades, publish the more-dangerous derived view before the
		// authoritative runtime value. During downgrades, do the reverse. A crash
		// can therefore only make clients overestimate the effective permission.
		return metadataUpdatePlan{authoritativeLast: !loweringPermissions}
	})
}

func (s *FileStore) UpdateCodexSettings(ctx context.Context, id string, model string, reasoningEffort string, updatedAt time.Time) error {
	return s.updateMetadata(ctx, id, func(sess *Session) metadataUpdatePlan {
		sess.Model = model
		sess.ReasoningEffort = reasoningEffort
		sess.UpdatedAt = updatedAt
		return metadataUpdatePlan{restoreAuthoritativeOnFailure: true}
	})
}

func (s *FileStore) UpdateBackendActivity(ctx context.Context, id string, updatedAt time.Time, syncVersion int) error {
	return s.updateMetadata(ctx, id, func(sess *Session) metadataUpdatePlan {
		if updatedAt.After(sess.BackendUpdatedAt) {
			sess.BackendUpdatedAt = updatedAt
		}
		if syncVersion > sess.BackendSyncVersion {
			sess.BackendSyncVersion = syncVersion
		}
		if updatedAt.After(sess.UpdatedAt) {
			sess.UpdatedAt = updatedAt
		}
		return metadataUpdatePlan{restoreAuthoritativeOnFailure: true}
	})
}

// UpdateBackendBinding atomically binds a runtime conversation when the
// authoritative session still has the expected value. Replaying the same
// binding is idempotent; a different existing conversation is a conflict.
func (s *FileStore) UpdateBackendBinding(ctx context.Context, id string, agentName string, expectedConversationID string, conversationID string, backendVersion string) error {
	if id == "" || agentName == "" || conversationID == "" {
		return fmt.Errorf("invalid backend binding")
	}
	unlock, err := s.lockSessionWrite(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	path := s.sessionPath(id)
	previousData, exists, err := readOptionalFile(path)
	if err != nil {
		return fmt.Errorf("read backend binding session: %w", err)
	}
	if !exists {
		return fmt.Errorf("session not found: %s", id)
	}
	previousRegistry, previousRegistryExists, err := readOptionalFile(s.registryPath)
	if err != nil {
		return fmt.Errorf("read backend binding registry: %w", err)
	}
	var previous Session
	if err := decodeSession(previousData, &previous); err != nil {
		return fmt.Errorf("decode backend binding session: %w", err)
	}
	previous.EnsureInitialized()
	if previous.Agent != agentName {
		return fmt.Errorf("backend binding agent mismatch")
	}
	if previous.ConversationID == conversationID {
		return nil
	}
	if previous.ConversationID != expectedConversationID {
		return fmt.Errorf("backend binding conflict")
	}
	updated := previous
	updated.ConversationID = conversationID
	updated.BackendVersion = backendVersion
	updated.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(&updated, "", "  ")
	if err != nil {
		return fmt.Errorf("encode backend binding session: %w", err)
	}
	if err := writeFileAtomic(path, data, 0o644); err != nil {
		return fmt.Errorf("write backend binding session: %w", err)
	}
	if err := s.index.upsert(ctx, updated.Metadata); err != nil {
		return s.rollbackMetadataUpdateLocked(ctx, err, true, path, previousData, &previous, previousRegistry, previousRegistryExists)
	}
	if err := s.updateRegistry(updated.Metadata); err != nil {
		return s.rollbackMetadataUpdateLocked(ctx, err, true, path, previousData, &previous, previousRegistry, previousRegistryExists)
	}
	if err := s.recordLegacyRegistryMTime(ctx); err != nil {
		return s.rollbackMetadataUpdateLocked(ctx, err, true, path, previousData, &previous, previousRegistry, previousRegistryExists)
	}
	return nil
}

type metadataUpdatePlan struct {
	authoritativeLast             bool
	restoreAuthoritativeOnFailure bool
}

func (s *FileStore) updateMetadata(ctx context.Context, id string, update func(*Session) metadataUpdatePlan) error {
	unlock, err := s.lockSessionWrite(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	path := s.sessionPath(id)
	previousData, previousExists, err := readOptionalFile(path)
	if err != nil {
		return fmt.Errorf("read previous session file: %w", err)
	}
	if !previousExists {
		return fmt.Errorf("session not found: %s", id)
	}
	previousSession := &Session{}
	if err := decodeSession(previousData, previousSession); err != nil {
		return fmt.Errorf("unmarshal previous session: %w", err)
	}
	previousRegistry, previousRegistryExists, err := readOptionalFile(s.registryPath)
	if err != nil {
		return fmt.Errorf("read previous registry: %w", err)
	}
	updatedSession := *previousSession
	plan := update(&updatedSession)
	data, err := json.MarshalIndent(&updatedSession, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal updated session: %w", err)
	}
	if !plan.authoritativeLast {
		if err := writeFileAtomic(path, data, 0644); err != nil {
			return fmt.Errorf("write updated session: %w", err)
		}
	}
	if err := s.index.upsert(ctx, updatedSession.Metadata); err != nil {
		return s.rollbackMetadataUpdateLocked(ctx, err, plan.restoreAuthoritativeOnFailure, path, previousData, previousSession, previousRegistry, previousRegistryExists)
	}
	if err := s.updateRegistry(updatedSession.Metadata); err != nil {
		return s.rollbackMetadataUpdateLocked(ctx, err, plan.restoreAuthoritativeOnFailure, path, previousData, previousSession, previousRegistry, previousRegistryExists)
	}
	if err := s.recordLegacyRegistryMTime(ctx); err != nil {
		return s.rollbackMetadataUpdateLocked(ctx, err, plan.restoreAuthoritativeOnFailure, path, previousData, previousSession, previousRegistry, previousRegistryExists)
	}
	if plan.authoritativeLast {
		if err := writeFileAtomic(path, data, 0644); err != nil {
			return s.rollbackMetadataUpdateLocked(ctx, err, false, path, previousData, previousSession, previousRegistry, previousRegistryExists)
		}
	}
	return nil
}

func (s *FileStore) rollbackMetadataUpdateLocked(ctx context.Context, cause error, restoreAuthoritative bool, path string, previousData []byte, previousSession *Session, previousRegistry []byte, previousRegistryExists bool) error {
	rollbackCtx := context.WithoutCancel(ctx)
	cancel := func() {}
	if deadline, ok := ctx.Deadline(); ok {
		rollbackCtx, cancel = context.WithDeadline(rollbackCtx, deadline)
	}
	defer cancel()
	ctx = rollbackCtx
	rollbackErrors := []error{cause}
	if restoreAuthoritative {
		if err := restoreFile(path, previousData, true); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore session file: %w", err))
		}
	}
	if err := s.index.upsert(ctx, previousSession.Metadata); err != nil {
		rollbackErrors = append(rollbackErrors, fmt.Errorf("restore session index: %w", err))
	}
	if err := restoreFile(s.registryPath, previousRegistry, previousRegistryExists); err != nil {
		rollbackErrors = append(rollbackErrors, fmt.Errorf("restore registry: %w", err))
	} else if previousRegistryExists {
		if err := s.recordLegacyRegistryMTime(ctx); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore registry mtime: %w", err))
		}
	}
	joined := errors.Join(rollbackErrors...)
	if restoreAuthoritative && len(rollbackErrors) > 1 {
		return errors.Join(ErrProfileStateUncertain, joined)
	}
	return joined
}

func readOptionalFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func restoreFile(path string, data []byte, exists bool) error {
	if !exists {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return writeFileAtomic(path, data, 0644)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	return errors.Join(syncErr, closeErr)
}

func (s *FileStore) AppendDisplayItem(ctx context.Context, id string, item DisplayItem) (DisplayItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.appendDisplayItemLocked(ctx, id, item, nil)
}

// AppendDisplayItems appends a group as one rollback-safe display-log write.
func (s *FileStore) AppendDisplayItems(ctx context.Context, id string, items []DisplayItem) ([]DisplayItem, error) {
	return s.appendDisplayItems(ctx, id, nil, items)
}

// AppendDisplayItemsAfter appends a group only if the display projection is still current.
func (s *FileStore) AppendDisplayItemsAfter(ctx context.Context, id string, expectedSequence uint64, items []DisplayItem) ([]DisplayItem, error) {
	return s.appendDisplayItems(ctx, id, &expectedSequence, items)
}

func (s *FileStore) appendDisplayItems(ctx context.Context, id string, expectedSequence *uint64, items []DisplayItem) ([]DisplayItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(items) == 0 {
		return nil, nil
	}
	if _, err := os.Stat(s.sessionPath(id)); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("session not found: %s", id)
		}
		return nil, fmt.Errorf("stat session file: %w", err)
	}
	displayLogAppendMu.Lock()
	defer displayLogAppendMu.Unlock()
	unlock, err := s.lockDisplayLogAppendLocked(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	lastSequence, completeEndOffset, err := s.lastDisplaySequenceLocked(id)
	if err != nil {
		return nil, err
	}
	if completeEndOffset >= 0 {
		if err := s.truncateDisplayLogTailLocked(id, completeEndOffset); err != nil {
			return nil, err
		}
	}
	if expectedSequence != nil && lastSequence != *expectedSequence {
		return nil, ErrDisplayLogChanged
	}
	stored := append([]DisplayItem(nil), items...)
	var data bytes.Buffer
	for index := range stored {
		stored[index].ActivityTimeKnown = stored[index].isDialogue()
		stored[index].Sequence = lastSequence + uint64(index) + 1
		if stored[index].ID == "" {
			stored[index].ID = fmt.Sprintf("item_%s_%d", id, stored[index].Sequence)
		}
		if stored[index].CreatedAt.IsZero() {
			stored[index].CreatedAt = time.Now().UTC()
		}
		encoded, err := sonic.Marshal(stored[index])
		if err != nil {
			return nil, fmt.Errorf("marshal display item: %w", err)
		}
		data.Write(encoded)
		data.WriteByte('\n')
	}
	path := s.displayLogPath(id)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("open display log: %w", err)
	}
	originalSize, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("seek display log: %w", err)
	}
	if _, err := file.Write(data.Bytes()); err != nil {
		_ = file.Truncate(originalSize)
		_ = file.Close()
		return nil, fmt.Errorf("write display log batch: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Truncate(path, originalSize)
		return nil, fmt.Errorf("close display log batch: %w", err)
	}
	// The log is authoritative: do not report a failed append after it has
	// committed. A stale index fails closed and background repair catches up.
	_ = s.syncDisplayIndex(ctx, id)
	return stored, nil
}

func (s *FileStore) AppendDisplayItemIf(ctx context.Context, id string, item DisplayItem, condition func([]DisplayItem) error) (DisplayItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.appendDisplayItemLocked(ctx, id, item, condition)
}

// AppendDisplayItemAtomically derives and appends one item while holding the
// same per-session lock used by every display-log writer. Returning appendItem
// false lets callers implement idempotent replay without adding another line.
func (s *FileStore) AppendDisplayItemAtomically(ctx context.Context, id string, build func([]DisplayItem) (item DisplayItem, appendItem bool, err error)) (DisplayItem, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := os.Stat(s.sessionPath(id)); err != nil {
		if os.IsNotExist(err) {
			return DisplayItem{}, false, fmt.Errorf("session not found: %s", id)
		}
		return DisplayItem{}, false, fmt.Errorf("stat session file: %w", err)
	}
	displayLogAppendMu.Lock()
	defer displayLogAppendMu.Unlock()
	unlock, err := s.lockDisplayLogAppendLocked(ctx, id)
	if err != nil {
		return DisplayItem{}, false, err
	}
	defer unlock()

	items, err := s.readDisplayItemsLocked(id)
	if err != nil {
		return DisplayItem{}, false, err
	}
	item, appendItem, err := build(items)
	if err != nil || !appendItem {
		return item, false, err
	}
	stored, err := s.appendDisplayItemDataLocked(id, item)
	return stored, err == nil, err
}

func (s *FileStore) appendDisplayItemLocked(ctx context.Context, id string, item DisplayItem, condition func([]DisplayItem) error) (DisplayItem, error) {
	if _, err := os.Stat(s.sessionPath(id)); err != nil {
		if os.IsNotExist(err) {
			return DisplayItem{}, fmt.Errorf("session not found: %s", id)
		}
		return DisplayItem{}, fmt.Errorf("stat session file: %w", err)
	}
	displayLogAppendMu.Lock()
	defer displayLogAppendMu.Unlock()
	unlock, err := s.lockDisplayLogAppendLocked(ctx, id)
	if err != nil {
		return DisplayItem{}, err
	}
	defer unlock()

	if condition != nil {
		items, err := s.readDisplayItemsLocked(id)
		if err != nil {
			return DisplayItem{}, err
		}
		if err := condition(items); err != nil {
			return DisplayItem{}, err
		}
	}

	return s.appendDisplayItemDataLocked(id, item)
}

func (s *FileStore) appendDisplayItemDataLocked(id string, item DisplayItem) (DisplayItem, error) {
	lastSequence, completeEndOffset, err := s.lastDisplaySequenceLocked(id)
	if err != nil {
		return DisplayItem{}, err
	}
	if completeEndOffset >= 0 {
		if err := s.truncateDisplayLogTailLocked(id, completeEndOffset); err != nil {
			return DisplayItem{}, err
		}
	}
	sequence := lastSequence + 1
	item.ActivityTimeKnown = item.isDialogue()
	item.Sequence = sequence
	if item.ID == "" {
		item.ID = fmt.Sprintf("item_%s_%d", id, sequence)
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}

	data, err := sonic.Marshal(item)
	if err != nil {
		return DisplayItem{}, fmt.Errorf("marshal display item: %w", err)
	}
	file, err := os.OpenFile(s.displayLogPath(id), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return DisplayItem{}, fmt.Errorf("open display log: %w", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(append(data, '\n')); err != nil {
		return DisplayItem{}, fmt.Errorf("write display log: %w", err)
	}
	_ = s.syncDisplayIndex(context.Background(), id)
	return item, nil
}

func (s *FileStore) ListDisplayItems(ctx context.Context, id string) ([]DisplayItem, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, err := os.Stat(s.sessionPath(id)); err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stat session file: %w", err)
	}
	items, err := s.readDisplayItemsLocked(id)
	if err != nil {
		return nil, true, err
	}
	return items, true, nil
}

func (s *FileStore) ListDisplayItemsFromOffset(ctx context.Context, id string, offset int64, maxLines int) ([]DisplayItem, bool, int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if offset < 0 {
		return nil, false, offset, fmt.Errorf("offset must be non-negative")
	}
	if _, err := os.Stat(s.sessionPath(id)); err != nil {
		if os.IsNotExist(err) {
			return nil, false, offset, nil
		}
		return nil, false, offset, fmt.Errorf("stat session file: %w", err)
	}
	items, nextOffset, err := s.readDisplayItemsFromOffsetLocked(id, offset, maxLines)
	if err != nil {
		return nil, true, offset, err
	}
	return items, true, nextOffset, nil
}

// Delete removes a session by ID.
func (s *FileStore) Delete(ctx context.Context, id string) error {
	unlock, err := s.lockSessionWrite(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	// Leave the JSON in place until all SQL statements have succeeded.
	path := s.sessionPath(id)
	if err := s.index.delete(ctx, id, func() error {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to delete session file: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Remove lock file if exists
	lockPath := s.lockPath(id)
	_ = os.Remove(lockPath)
	_ = os.Remove(s.displayLogPath(id))
	_ = os.Remove(s.displayLogAppendLockPath(id))
	_ = os.Remove(s.runtimeWALPath(id))
	if err := os.RemoveAll(s.imageBlobDir(id)); err != nil {
		return fmt.Errorf("failed to delete session image blobs: %w", err)
	}
	// Keep the legacy registry file updated for compatibility. List uses SQLite.
	if err := s.removeFromRegistry(id); err != nil {
		return err
	}
	return s.recordLegacyRegistryMTime(ctx)
}

// List returns all sessions matching the filter.
func (s *FileStore) List(ctx context.Context, filter ListFilter) ([]Metadata, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.index.list(ctx, filter)
}

// PutImageRefs indexes image blobs accepted by a session message.
func (s *FileStore) PutImageRefs(ctx context.Context, refs []ImageRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.index.upsertImageRefs(ctx, refs)
}

// DeleteImageRefs removes image blob index rows for a session.
func (s *FileStore) DeleteImageRefs(ctx context.Context, sessionID string, names []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.index.deleteImageRefs(ctx, sessionID, names)
}

// GetImageRef retrieves one indexed image blob reference.
func (s *FileStore) GetImageRef(ctx context.Context, sessionID string, name string) (ImageRef, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.index.getImageRef(ctx, sessionID, name)
}

// Lock acquires an exclusive lock on a session.
func (s *FileStore) Lock(ctx context.Context, id string) error {
	lockPath := s.lockPath(id)
	pid := fmt.Sprintf("%d", os.Getpid())
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		file, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			if _, err := file.WriteString(pid); err != nil {
				_ = file.Close()
				_ = os.Remove(lockPath)
				return err
			}
			return file.Close()
		}
		if !os.IsExist(err) {
			return err
		}
		locked, err := s.IsLocked(ctx, id)
		if err != nil {
			return err
		}
		if locked {
			return fmt.Errorf("%w: session %s is already locked", ErrSessionLocked, id)
		}
	}
}

// Unlock releases the lock on a session.
func (s *FileStore) Unlock(ctx context.Context, id string) error {
	lockPath := s.lockPath(id)
	err := os.Remove(lockPath)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// IsLocked checks if a session is currently locked.
func (s *FileStore) IsLocked(ctx context.Context, id string) (bool, error) {
	return isPIDLockActive(s.lockPath(id))
}

func isPIDLockActive(lockPath string) (bool, error) {
	data, err := os.ReadFile(lockPath)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, nil // Cannot read, assume locked for safety
	}

	pidStr := string(data)
	if pidStr == "" {
		info, statErr := os.Stat(lockPath)
		if statErr != nil {
			return true, nil
		}
		if time.Since(info.ModTime()) < lockFileWriteGrace {
			return true, nil
		}
		if removeErr := os.Remove(lockPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return true, fmt.Errorf("remove empty lock file: %w", removeErr)
		}
		return false, nil
	}

	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		// Corrupt lock file, clean it up
		if removeErr := os.Remove(lockPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return true, fmt.Errorf("remove corrupt lock file: %w", removeErr)
		}
		return false, nil
	}

	running, err := pidRunning(pid)
	if err != nil {
		return true, err
	}
	if running {
		return true, nil // Process is running
	}

	// Process is dead, clean up stale lock
	if removeErr := os.Remove(lockPath); removeErr != nil && !os.IsNotExist(removeErr) {
		return true, fmt.Errorf("remove stale lock file: %w", removeErr)
	}
	return false, nil
}

// Close releases any resources.
func (s *FileStore) Close() error {
	if s.index != nil {
		return s.index.close()
	}
	return nil
}

// Helper methods

func (s *FileStore) sessionPath(id string) string {
	return filepath.Join(s.rootDir, "sessions", id+".json")
}

func (s *FileStore) displayLogPath(id string) string {
	return filepath.Join(s.rootDir, "sessions", id+".display.jsonl")
}

func (s *FileStore) displayLogAppendLockPath(id string) string {
	return filepath.Join(s.rootDir, "sessions", id+".display.lock")
}

func (s *FileStore) historySyncLockPath(id string) string {
	return filepath.Join(s.rootDir, "sessions", id+".history-sync.lock")
}

func (s *FileStore) imageBlobDir(id string) string {
	return filepath.Join(s.rootDir, "sessions", id+".images")
}

func (s *FileStore) lockPath(id string) string {
	return filepath.Join(s.rootDir, "sessions", id+".lock")
}

// Serialize replacement and deletion of a session JSON across store
// instances. This is separate from the long-lived runtime ownership lock,
// which the caller may already hold.
func (s *FileStore) lockSessionWrite(ctx context.Context, id string) (func(), error) {
	// Keep a bounded set of stable lock files. Never unlink a lock another
	// process may still have open. The OS releases it even on abnormal exit.
	bucket := byte(crc32.ChecksumIEEE([]byte(id)))
	lock := flock.New(filepath.Join(s.rootDir, fmt.Sprintf("session-write-%02x.lock", bucket)))
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	locked, err := lock.TryLockContext(lockCtx, 10*time.Millisecond)
	if err != nil || !locked {
		_ = lock.Close()
		return nil, fmt.Errorf("acquire session write lock: %w", errors.Join(err, lockCtx.Err()))
	}
	// Avoid blocking unrelated readers while waiting on another process.
	s.mu.Lock()
	return func() {
		s.mu.Unlock()
		_ = lock.Close()
	}, nil
}

func (s *FileStore) lockDisplayLogAppendLocked(ctx context.Context, id string) (func(), error) {
	return lockPIDFile(ctx, s.displayLogAppendLockPath(id), "display log append")
}

// LockHistorySync serializes history projections without taking runtime writer ownership.
func (s *FileStore) LockHistorySync(ctx context.Context, id string) (func(), error) {
	return lockPIDFile(ctx, s.historySyncLockPath(id), "history sync")
}

func lockPIDFile(ctx context.Context, lockPath string, operation string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pid := fmt.Sprintf("%d", os.Getpid())
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		file, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			if _, err := file.WriteString(pid); err != nil {
				_ = file.Close()
				_ = os.Remove(lockPath)
				return nil, fmt.Errorf("write %s lock: %w", operation, err)
			}
			if err := file.Close(); err != nil {
				_ = os.Remove(lockPath)
				return nil, fmt.Errorf("close %s lock: %w", operation, err)
			}
			return func() {
				_ = os.Remove(lockPath)
			}, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("create display log append lock: %w", err)
		}
		locked, err := isPIDLockActive(lockPath)
		if err != nil {
			return nil, err
		}
		if !locked {
			continue
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *FileStore) readDisplayItemsLocked(id string) ([]DisplayItem, error) {
	data, err := os.ReadFile(s.displayLogPath(id))
	if os.IsNotExist(err) {
		return []DisplayItem{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read display log: %w", err)
	}

	var items []DisplayItem
	lines := bytes.Split(data, []byte{'\n'})
	endedWithNewline := len(data) == 0 || data[len(data)-1] == '\n'
	for idx, line := range lines {
		if idx == len(lines)-1 && !endedWithNewline {
			break
		}
		if len(line) == 0 {
			continue
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		var item DisplayItem
		if err := sonic.Unmarshal(line, &item); err != nil {
			return nil, fmt.Errorf("unmarshal display log item: %w", err)
		}
		items = append(items, item)
	}
	return items, nil
}

func (s *FileStore) readDisplayItemsFromOffsetLocked(id string, offset int64, maxLines int) ([]DisplayItem, int64, error) {
	path := s.displayLogPath(id)
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return []DisplayItem{}, offset, nil
	}
	if err != nil {
		return nil, offset, fmt.Errorf("open display log: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, offset, fmt.Errorf("stat display log: %w", err)
	}
	if offset > info.Size() {
		return nil, offset, fmt.Errorf("offset exceeds display log size")
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, fmt.Errorf("seek display log: %w", err)
	}

	reader := bufio.NewReader(file)
	nextOffset := offset
	items := make([]DisplayItem, 0)
	for maxLines <= 0 || len(items) < maxLines {
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 && errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, nextOffset, fmt.Errorf("read display log line: %w", err)
		}
		if errors.Is(err, io.EOF) && (len(line) == 0 || line[len(line)-1] != '\n') {
			break
		}
		nextOffset += int64(len(line))
		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) == 0 {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		var item DisplayItem
		if err := sonic.Unmarshal(line, &item); err != nil {
			return nil, nextOffset, fmt.Errorf("unmarshal display log item: %w", err)
		}
		item.LogOffset = nextOffset
		items = append(items, item)
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return items, nextOffset, nil
}

func (s *FileStore) lastDisplaySequenceLocked(id string) (uint64, int64, error) {
	path := s.displayLogPath(id)
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return 0, -1, nil
	}
	if err != nil {
		return 0, -1, fmt.Errorf("open display log: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return 0, -1, fmt.Errorf("stat display log: %w", err)
	}
	size := info.Size()
	if size == 0 {
		return 0, 0, nil
	}

	completeEndOffset := size
	lastByte, err := readFileByte(file, size-1)
	if err != nil {
		return 0, -1, err
	}
	if lastByte != '\n' {
		newlineOffset, err := previousDisplayLogNewline(file, size-1)
		if err != nil {
			return 0, -1, err
		}
		if newlineOffset < 0 {
			return 0, 0, nil
		}
		completeEndOffset = newlineOffset + 1
	}

	lineEnd := completeEndOffset
	for lineEnd > 0 {
		b, err := readFileByte(file, lineEnd-1)
		if err != nil {
			return 0, -1, err
		}
		if b != '\n' && b != '\r' {
			break
		}
		lineEnd--
	}
	if lineEnd == 0 {
		return 0, completeEndOffset, nil
	}

	lineStart, err := previousDisplayLogNewline(file, lineEnd)
	if err != nil {
		return 0, -1, err
	}
	lineStart++

	line := make([]byte, lineEnd-lineStart)
	if _, err := file.ReadAt(line, lineStart); err != nil {
		return 0, -1, fmt.Errorf("read display log tail: %w", err)
	}
	line = bytes.TrimSuffix(line, []byte{'\r'})

	var item DisplayItem
	if err := sonic.Unmarshal(line, &item); err != nil {
		return 0, -1, fmt.Errorf("unmarshal display log tail item: %w", err)
	}
	return item.Sequence, completeEndOffset, nil
}

func (s *FileStore) truncateDisplayLogTailLocked(id string, completeEndOffset int64) error {
	path := s.displayLogPath(id)
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat display log: %w", err)
	}
	if info.Size() <= completeEndOffset {
		return nil
	}
	if err := os.Truncate(path, completeEndOffset); err != nil {
		return fmt.Errorf("truncate display log tail: %w", err)
	}
	return nil
}

func previousDisplayLogNewline(file *os.File, before int64) (int64, error) {
	for offset := before; offset > 0; {
		readSize := int64(displayLogTailScanBlockSize)
		if offset < readSize {
			readSize = offset
		}
		start := offset - readSize
		buf := make([]byte, readSize)
		if _, err := file.ReadAt(buf, start); err != nil {
			return -1, fmt.Errorf("scan display log tail: %w", err)
		}
		for idx := len(buf) - 1; idx >= 0; idx-- {
			if buf[idx] == '\n' {
				return start + int64(idx), nil
			}
		}
		offset = start
	}
	return -1, nil
}

func readFileByte(file *os.File, offset int64) (byte, error) {
	var buf [1]byte
	if _, err := file.ReadAt(buf[:], offset); err != nil {
		return 0, fmt.Errorf("read display log byte: %w", err)
	}
	return buf[0], nil
}

// Registry represents the index file structure.
type registry struct {
	Sessions []Metadata `json:"sessions"`
}

func (s *FileStore) loadRegistry() (*registry, error) {
	data, err := os.ReadFile(s.registryPath)
	if os.IsNotExist(err) {
		return &registry{Sessions: []Metadata{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read registry: %w", err)
	}

	var reg registry
	if err := json.Unmarshal(data, &reg); err != nil {
		// If corrupt, return empty
		return &registry{Sessions: []Metadata{}}, nil
	}
	return &reg, nil
}

func (s *FileStore) loadRegistryStrict() (*registry, error) {
	data, err := os.ReadFile(s.registryPath)
	if os.IsNotExist(err) {
		return &registry{Sessions: []Metadata{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read registry: %w", err)
	}
	var reg registry
	if err := json.Unmarshal(data, &reg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal registry: %w", err)
	}
	return &reg, nil
}

func (s *FileStore) updateRegistry(meta Metadata) error {
	reg, err := s.loadRegistry()
	if err != nil {
		return err
	}

	found := false
	for i, m := range reg.Sessions {
		if m.ID == meta.ID {
			reg.Sessions[i] = meta
			found = true
			break
		}
	}
	if !found {
		reg.Sessions = append(reg.Sessions, meta)
	}

	return s.saveRegistry(reg)
}

func (s *FileStore) removeFromRegistry(id string) error {
	reg, err := s.loadRegistry()
	if err != nil {
		return err
	}

	newSessions := make([]Metadata, 0, len(reg.Sessions))
	for _, m := range reg.Sessions {
		if m.ID != id {
			newSessions = append(newSessions, m)
		}
	}
	reg.Sessions = newSessions

	return s.saveRegistry(reg)
}

func (s *FileStore) saveRegistry(reg *registry) error {
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal registry: %w", err)
	}
	return writeFileAtomic(s.registryPath, data, 0644)
}

// Ensure FileStore implements Store
var _ Store = (*FileStore)(nil)
