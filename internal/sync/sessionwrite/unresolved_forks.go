package sessionwrite

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	gosync "sync"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/parser"
)

type unresolvedCodexForkEntry struct {
	signature VerifiedSourceSignature
	ParentID  string
	SessionID string
	mtime     int64
}

// unresolvedCodexForkTracker remembers Codex-format forks whose replay parent
// was absent on a completed parse so later passes can verify file stat and
// parent-rollout absence in memory instead of re-reading and rewriting the
// rollout forever. It also maps each missing parent thread ID to waiting child
// paths so parent arrival wakes the child immediately.
type unresolvedCodexForkTracker struct {
	mu              gosync.Mutex
	epoch           uint64
	settled         map[VerifiedSourceKey]unresolvedCodexForkEntry
	settledPaths    map[string]int
	waitersByParent map[string]map[VerifiedSourceKey]struct{}
	waitersLoaded   bool
}

func (t *unresolvedCodexForkTracker) CurrentEpoch() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.epoch
}

func (t *unresolvedCodexForkTracker) Lookup(
	key VerifiedSourceKey, sig VerifiedSourceSignature,
) (unresolvedCodexForkEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.settled[key]
	if !ok || entry.signature != sig {
		return unresolvedCodexForkEntry{}, false
	}
	return entry, true
}

func (t *unresolvedCodexForkTracker) Record(
	key VerifiedSourceKey,
	sig VerifiedSourceSignature,
	epoch uint64,
	parentID, sessionID string,
	mtime int64,
) {
	if key.Agent == "" || key.Path == "" || parentID == "" {
		return
	}
	key.Path = filepath.Clean(key.Path)
	t.mu.Lock()
	defer t.mu.Unlock()
	if epoch != t.epoch {
		return
	}
	if prev, ok := t.settled[key]; ok {
		if prev.ParentID != parentID {
			t.removeWaiterLocked(prev.ParentID, key)
		}
	} else {
		if t.settledPaths == nil {
			t.settledPaths = make(map[string]int)
		}
		t.settledPaths[key.Path]++
	}
	if t.settled == nil {
		t.settled = make(map[VerifiedSourceKey]unresolvedCodexForkEntry)
	}
	t.settled[key] = unresolvedCodexForkEntry{
		signature: sig,
		ParentID:  parentID,
		SessionID: sessionID,
		mtime:     mtime,
	}
	t.addWaiterLocked(parentID, key)
}

func (t *unresolvedCodexForkTracker) deleteSettledLocked(key VerifiedSourceKey) (unresolvedCodexForkEntry, bool) {
	entry, ok := t.settled[key]
	if !ok {
		return unresolvedCodexForkEntry{}, false
	}
	delete(t.settled, key)
	if count := t.settledPaths[key.Path]; count <= 1 {
		delete(t.settledPaths, key.Path)
	} else {
		t.settledPaths[key.Path] = count - 1
	}
	return entry, true
}

func (t *unresolvedCodexForkTracker) HasSettledPath(path string) bool {
	if path == "" {
		return false
	}
	clean := filepath.Clean(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.settledPaths[clean] > 0
}

func (t *unresolvedCodexForkTracker) resolve(agent parser.AgentType, path string) {
	if agent == "" || path == "" {
		return
	}
	key := VerifiedSourceKey{Agent: agent, Path: filepath.Clean(path)}
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry, ok := t.deleteSettledLocked(key); ok {
		t.removeWaiterLocked(entry.ParentID, key)
		return
	}
	for parentID, waiters := range t.waitersByParent {
		if _, ok := waiters[key]; ok {
			t.removeWaiterLocked(parentID, key)
		}
	}
}

func (t *unresolvedCodexForkTracker) Invalidate(key VerifiedSourceKey) {
	if key.Agent == "" || key.Path == "" {
		return
	}
	key.Path = filepath.Clean(key.Path)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.deleteSettledLocked(key)
}

func (t *unresolvedCodexForkTracker) ForgetPath(path string) {
	if path == "" {
		return
	}
	clean := filepath.Clean(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, entry := range t.settled {
		if key.Path == clean {
			t.removeWaiterLocked(entry.ParentID, key)
			t.deleteSettledLocked(key)
		}
	}
	for parentID, waiters := range t.waitersByParent {
		for key := range waiters {
			if key.Path == clean {
				t.removeWaiterLocked(parentID, key)
			}
		}
	}
}

func (t *unresolvedCodexForkTracker) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.epoch++
	t.settled = nil
	t.settledPaths = nil
	t.waitersByParent = nil
	t.waitersLoaded = false
}

func (t *unresolvedCodexForkTracker) addWaiterLocked(parentID string, key VerifiedSourceKey) {
	if parentID == "" {
		return
	}
	if t.waitersByParent == nil {
		t.waitersByParent = make(map[string]map[VerifiedSourceKey]struct{})
	}
	waiters := t.waitersByParent[parentID]
	if waiters == nil {
		waiters = make(map[VerifiedSourceKey]struct{})
		t.waitersByParent[parentID] = waiters
	}
	waiters[key] = struct{}{}
}

func (t *unresolvedCodexForkTracker) removeWaiterLocked(parentID string, key VerifiedSourceKey) {
	waiters := t.waitersByParent[parentID]
	if waiters == nil {
		return
	}
	delete(waiters, key)
	if len(waiters) == 0 {
		delete(t.waitersByParent, parentID)
	}
}

func (t *unresolvedCodexForkTracker) ensureWaitersLoaded(ctx context.Context, database *archivedb.DB) {
	t.mu.Lock()
	loaded := t.waitersLoaded
	epoch := t.epoch
	t.mu.Unlock()
	if loaded || database == nil {
		return
	}
	sources, err := database.ListUnresolvedCodexForkSources(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("list unresolved Codex forks: %v", err)
		}
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.waitersLoaded || t.epoch != epoch {
		return
	}
	for _, src := range sources {
		if src.Agent == "" || src.FilePath == "" || src.ParentID == "" {
			continue
		}
		t.addWaiterLocked(src.ParentID, VerifiedSourceKey{
			Agent: parser.AgentType(src.Agent),
			Path:  filepath.Clean(src.FilePath),
		})
	}
	t.waitersLoaded = true
}

func (t *unresolvedCodexForkTracker) WaitersForParent(
	ctx context.Context, database *archivedb.DB, parentID string,
) []VerifiedSourceKey {
	if parentID == "" {
		return nil
	}
	t.ensureWaitersLoaded(ctx, database)
	t.mu.Lock()
	defer t.mu.Unlock()
	waiters := t.waitersByParent[parentID]
	if len(waiters) == 0 {
		return nil
	}
	keys := make([]VerifiedSourceKey, 0, len(waiters))
	for key := range waiters {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b VerifiedSourceKey) int {
		if a.Path != b.Path {
			if a.Path < b.Path {
				return -1
			}
			return 1
		}
		if a.Agent < b.Agent {
			return -1
		}
		if a.Agent > b.Agent {
			return 1
		}
		return 0
	})
	return keys
}

func (w *Writer) RecordUnresolvedCodexForksAfterWrite(
	pending []PendingWrite, written []bool,
) {
	if w.ArchiveStore != nil {
		return
	}
	for i, pw := range pending {
		if i >= len(written) || !written[i] || pw.Sess.CodexFork == nil {
			continue
		}
		if pw.Sess.CodexFork.Resolved {
			w.UnresolvedCodexForks.resolve(pw.Sess.Agent, pw.Sess.File.Path)
			continue
		}
		if pw.VerifiedStateOK && pw.Sess.CodexFork.ParentID != "" {
			w.UnresolvedCodexForks.Record(
				pw.VerifiedCapture.Key,
				pw.VerifiedCapture.Signature,
				pw.UnresolvedForkEpoch,
				pw.Sess.CodexFork.ParentID,
				pw.Sess.ID,
				pw.VerifiedMtime,
			)
		}
	}
}
