package sync

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// WatchScope identifies one configured provider root whose changes are covered
// by a logical watcher root. A physical root may cover multiple configured
// directories or providers, so registration must preserve every exact scope.
type WatchScope struct {
	Agent   string
	SyncDir string
}

// WatchRoot is one desired logical watcher root. Exists describes startup
// state, not whether the root remains desired: missing roots stay in the plan
// so a lifecycle-aware backend can establish ancestor coverage later.
type WatchRoot struct {
	Path      string
	Recursive bool
	// MaxDepth limits a recursive root to directories at most MaxDepth
	// levels below Path; zero means no limit.
	MaxDepth int
	// ExtraDirectories lists directories relative to Path that stay watched
	// below MaxDepth. Segments are separated by "/". "*" matches one
	// directory name. Ignored when MaxDepth is zero.
	ExtraDirectories []string
	Exists           bool
	Scopes           []WatchScope
}

// MergeExtraDirectories unions the extra-directory lists of two plans for the
// same path. Order follows the first plan, then any pattern only the second
// plan requested.
func MergeExtraDirectories(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := append([]string(nil), a...)
	for _, pattern := range b {
		if pattern == "" || slices.Contains(out, pattern) {
			continue
		}
		out = append(out, pattern)
	}
	return out
}

// MergeWatchDepth combines the depth limits of two plans for the same path.
// Only recursive plans contribute: an unlimited recursive plan wins, otherwise
// the deeper limit wins so neither plan loses coverage it asked for.
func MergeWatchDepth(
	recursiveA bool, depthA int, recursiveB bool, depthB int,
) int {
	switch {
	case recursiveA && recursiveB:
		if depthA == 0 || depthB == 0 {
			return 0
		}
		return max(depthA, depthB)
	case recursiveA:
		return depthA
	case recursiveB:
		return depthB
	default:
		return 0
	}
}

// RegisterRoots passes the complete desired root plan to the watcher before
// its backend starts. The current fsnotify backend activates existing roots;
// later lifecycle-aware backends can also retain pending missing roots without
// changing the daemon-side plan contract.
func (w *Watcher) RegisterRoots(
	roots []WatchRoot,
	recursiveBudget int,
) []RecursiveWatchResult {
	for _, root := range roots {
		for _, scope := range root.Scopes {
			if scope.SyncDir != "" {
				w.registeredSyncRoots = append(w.registeredSyncRoots, scope.SyncDir)
			}
		}
	}
	slices.Sort(w.registeredSyncRoots)
	w.registeredSyncRoots = slices.Compact(w.registeredSyncRoots)
	if observer, ok := w.backend.(watchRootPlanObserver); ok {
		observer.setWatchRootPlan(roots)
	}
	if backend, ok := w.backend.(completeRootPlanBackend); ok {
		for _, root := range roots {
			agents := make([]string, 0, len(root.Scopes))
			for _, scope := range root.Scopes {
				if scope.Agent != "" && !slices.Contains(agents, scope.Agent) {
					agents = append(agents, scope.Agent)
				}
			}
			w.SetRootAgents(root.Path, agents)
			w.setRootScopes(root.Path, root.Scopes)
		}
		return backend.RegisterRoots(roots, recursiveBudget)
	}
	results := make([]RecursiveWatchResult, len(roots))
	remaining := recursiveBudget
	for i, root := range roots {
		agents := make([]string, 0, len(root.Scopes))
		for _, scope := range root.Scopes {
			if scope.Agent != "" && !slices.Contains(agents, scope.Agent) {
				agents = append(agents, scope.Agent)
			}
		}
		w.SetRootAgents(root.Path, agents)
		w.setRootScopes(root.Path, root.Scopes)
		if !root.Exists {
			continue
		}
		if !root.Recursive {
			err := w.backend.AddShallow(root.Path)
			results[i].Err = err
			if err == nil {
				results[i].Watched = 1
			} else {
				results[i].Unwatched = 1
			}
			continue
		}
		results[i] = w.backend.AddRecursive(root.Path, remaining)
		remaining -= results[i].Allocated
	}
	return results
}

type backendItemType uint8

const (
	backendItemUnknown backendItemType = iota
	backendItemFile
	backendItemDirectory
)

type backendOp uint8

const backendOpUnknown backendOp = 0

const (
	backendOpCreate backendOp = 1 << iota
	backendOpWrite
	backendOpRemove
	backendOpRename
	backendOpReconcileRootChange
	backendOpFullSync
)

type backendEvent struct {
	Path      string
	Root      string
	Op        backendOp
	ItemType  backendItemType
	Lifecycle backendLifecycleToken
}

type backendLifecycleGate interface {
	acknowledgeLifecycle(uint64)
}

type backendLifecycleToken struct {
	gate       backendLifecycleGate
	generation uint64
}

func (t backendLifecycleToken) valid() bool { return t.gate != nil }

type watchBackend interface {
	Events() <-chan backendEvent
	Errors() <-chan error
	AddRecursive(root string, budget int) RecursiveWatchResult
	AddShallow(root string) error
	Remove(root string) error
	Start() error
	Stop()
	Name() string
}

// directBackendEventSink lets a native callback publish a complete native
// delivery through the watcher's bounded handoff. Implementations must return
// promptly without waiting for consumer ownership. Capacity overflow becomes
// one authoritative full-sync marker; ordinary consumer activity does not.
// Control workers use RetainAuthoritative when the marker must carry a durable
// lifecycle acknowledgement token.
type directBackendEventSink interface {
	TryAccumulate(func(add func(backendEvent) bool) bool) bool
	RetainAuthoritative(backendLifecycleToken)
}

// directEventBackend is implemented by backends whose native delivery already
// provides burst coalescing. Binding the direct sink also tells Watcher not to
// add its Go batch delay after the native latency; the dispatch floor remains.
type directEventBackend interface {
	bindEventSink(directBackendEventSink)
}

// coverageDegradationBackend accepts runtime roots that must be transferred to
// a completeness backstop before native recursive coverage can be retired.
type coverageDegradationBackend interface {
	bindCoverageDegraded(func([]string) error)
}

// watchRootPlanObserver retains logical-root to configured-scope ownership for
// backends that can lose coverage after startup and must transfer the exact
// affected scopes to polling.
type watchRootPlanObserver interface {
	setWatchRootPlan([]WatchRoot)
}

// createdSubtreePathFilter marks portable backends whose directory-create
// events need a bounded userspace walk to surface files that existed before
// the new subtree entered a watched root. Native direct-callback backends do
// not implement this contract, so their callbacks never perform filesystem
// work.
type createdSubtreePathFilter interface {
	shouldEnumerateCreatedSubtree(root, path string) bool
	includeCreatedSubtreePath(root, path string, isDir bool) bool
}

// nativeEventLossBackend reports that a native stream lost events for one
// root, so event-dependent freshness trust can be revoked before that root is
// reconciled without the archive-wide reset of lost-events recovery.
type nativeEventLossBackend interface {
	bindNativeEventsLost(func())
}

// pollingOwnershipBackend reports independently keyed polling obligations so
// overlapping configured roots cannot release one another's coverage.
type pollingOwnershipBackend interface {
	bindPollingOwnership(
		func(PollingObligation) error,
		func(string) error,
	)
}

func normalizeExcludePatterns(patterns []string) []string {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(filepath.Clean(pattern))
		if pattern == "" || pattern == "." {
			continue
		}
		if !slices.Contains(out, pattern) {
			out = append(out, pattern)
		}
	}
	return out
}

func pathAtOrBelow(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." ||
		(rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func shouldExcludeForRoot(excludes []string, path string, root string) bool {
	if len(excludes) == 0 {
		return false
	}
	clean := filepath.Clean(path)
	root = filepath.Clean(root)
	rel, err := filepath.Rel(root, clean)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	rel = filepath.Clean(rel)
	if rel == "." {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))

	for _, pattern := range excludes {
		directoryOnly := strings.HasSuffix(pattern, string(filepath.Separator))
		pattern = strings.TrimSuffix(pattern, string(filepath.Separator))
		candidatePath := rel
		candidateParts := parts
		if directoryOnly {
			info, err := os.Stat(clean)
			if err != nil || !info.IsDir() {
				candidatePath = filepath.Dir(rel)
				candidateParts = parts[:len(parts)-1]
			}
		}
		if strings.Contains(pattern, string(filepath.Separator)) {
			for candidate := candidatePath; candidate != "."; candidate = filepath.Dir(candidate) {
				if ok, _ := filepath.Match(pattern, candidate); ok {
					return true
				}
			}
			continue
		}
		for _, part := range candidateParts {
			if ok, _ := filepath.Match(pattern, part); ok {
				return true
			}
		}
	}
	return false
}
