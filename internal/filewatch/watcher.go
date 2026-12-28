// Package filewatch turns native file events below the configured agent roots
// into bounded, serialized batches of work for the sync engine. It owns the
// platform backends, batching, retries, and polling handoffs, and knows
// nothing about the archive.
package filewatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type RecursiveWatchResult struct {
	Watched int
	// Allocated counts the native watches this registration installed. Watched
	// counts every directory the root covers, which includes directories an
	// earlier root already watches natively. Charging those to the shared
	// budget again spends capacity the process is not paying for, so a later
	// root that overlaps an earlier one can be refused coverage the kernel
	// already provides.
	Allocated int
	Unwatched int
	Err       error
	// MissingRootLifecycleOwned reports that the backend has durable native
	// coverage for a root reported missing in the startup plan. Callers do not
	// need a periodic polling obligation while this ownership is active.
	MissingRootLifecycleOwned bool
	BudgetExhausted           bool
	ResourceExhausted         bool
	ResourceExhaustedAt       string
}

const (
	// Callbacks hold at most 1+maxLivePathHandoffs batches while the event loop
	// accumulates the next. Bounding each batch keeps watcher backpressure to
	// that many bounded path sets plus the pending one, instead of allowing a
	// slow sync to retain an unbounded event storm.
	DefaultMaxEntries   = 8192
	DefaultMaxPathBytes = 2 << 20
)

type WatchItemType uint8

const (
	ItemIsUnknown WatchItemType = iota
	ItemIsFile
	ItemIsDir
)

type WatchRename struct {
	Path     string        `json:"path"`
	Root     string        `json:"root,omitempty"`
	Agent    string        `json:"agent,omitempty"`
	ItemType WatchItemType `json:"item_type,omitempty"`
}

// WatchBatch describes one serialized watcher callback. FullSync requests
// authoritative discovery across the available configured sources.
// LostEvents distinguishes overflow recovery from an ordinary authoritative
// reconciliation so freshness shortcuts can be invalidated only when needed.
type WatchBatch struct {
	Paths          []string      `json:"paths,omitempty"`
	Renames        []WatchRename `json:"renames,omitempty"`
	ReconcileRoots []string      `json:"reconcile_roots,omitempty"`
	FullSync       bool          `json:"full_sync,omitzero"`
	LostEvents     bool          `json:"lost_events,omitzero"`
	// Reasons are diagnostic and stay in-process; transport drops them.
	Reasons WatchSyncReasons `json:"-"`
	// StartupCatchup keeps a registration catch-up retry tied to its completion.
	StartupCatchup  bool `json:"-"`
	lifecycleTokens []backendLifecycleToken
	// PreparedBy is the engine that already invalidated its caches for this
	// recovery. Only that engine can reuse the proof; transport drops it.
	PreparedBy any `json:"-"`
}

// Keep nested live handoffs bounded while allowing a later path batch to pass
// an in-progress handoff.
const maxLivePathHandoffs = 1

// AllowsLiveHandoff reports whether batch holds only independent paths, which
// a pass that already holds the engine lock can take in between its own work.
func AllowsLiveHandoff(batch WatchBatch) bool {
	return len(batch.Paths) > 0 && len(batch.Renames) == 0 &&
		len(batch.ReconcileRoots) == 0 && !batch.FullSync && !batch.LostEvents &&
		len(batch.lifecycleTokens) == 0 && batch.PreparedBy == nil
}

type WatchCallback func(context.Context, WatchBatch) error

// PollingScope identifies one configured provider root within a polling obligation.
type PollingScope struct {
	Agent string
	Root  string
}

const FSNotifyFolderPollingPrefix = "fsnotify-folder:"

// PollingObligation identifies one independently releasable reason that a set
// of configured scopes needs authoritative polling coverage.
type PollingObligation struct {
	Key           string
	Scopes        []PollingScope
	ReleaseScopes []PollingScope // Original scopes reconciled once before folder polling ends.
	// Probe is the physical watcher path whose availability gates this
	// obligation's reconciliation Scopes. For nested provider roots (e.g.
	// Gemini's <root>/tmp) the physical path differs from the configured
	// reconciliation scope; probing the scope instead would let polling
	// authoritatively reconcile a present <root> while the missing physical
	// subtree holds every session, tombstoning all of them. Empty means the
	// Scopes' roots themselves are the physical paths to probe.
	Probe string
}

// WatcherOptions configures runtime ownership handoffs that are not needed by
// portable watcher backends.
type WatcherOptions struct {
	// LivePathHandoffs allows independent path batches to overlap a callback
	// whose engine can yield to them. Renames, roots, lifecycle work, retries,
	// and full syncs remain serialized.
	LivePathHandoffs   bool
	OnCoverageDegraded func([]string) error
	OnPollingRequired  func(PollingObligation) error
	OnPollingReleased  func(string) error
	// OnNativeEventsLost runs when a native stream lost events for one root
	// and that root is about to be reconciled on its own. A dropped
	// notification can hide a change that stat freshness cannot see, so the
	// consumer revokes freshness trust that only watcher events can revoke.
	// It runs on the backend's control worker, never on a native callback,
	// before the reconciliation is queued, and must return promptly.
	OnNativeEventsLost func()
	// MinIntervalOverride, when set, can shorten the minimum interval
	// between callbacks while the watcher runs.
	MinIntervalOverride *IntervalOverride
	// LiveInterval, when positive, is the pace for a client that is waiting.
	// While MinIntervalOverride holds anything, callbacks start at most this
	// far apart. It is also the first delay before a failed batch is retried,
	// doubling per further failure; zero uses the minimum interval. A watcher
	// whose minimum interval is long because nobody is waiting sets it, so the
	// pace a client gets comes from this watcher's settings.
	LiveInterval time.Duration
}

// WatchRetryError carries the authoritative reconciliation scope selected by a
// callback after it classifies a batch. The watcher consumes the retry scope
// from WatchRetryBatch; ordinary paths are replayed only when no narrower
// typed retry scope is available.
type WatchRetryError interface {
	error
	WatchRetryBatch() WatchBatch
}

// pendingWatchBatch bounds retained strings by both unique path count and the
// sum of their byte lengths. Map overhead is bounded separately by the entry
// limit. Once either limit would be exceeded, individual paths are discarded
// in favor of one full-sync marker until Take resets the accumulator.
type pendingWatchBatch struct {
	paths            map[string]struct{}
	orderedPaths     map[string]struct{}
	renames          map[WatchRename]struct{}
	backendRenames   map[pendingBackendRename]struct{}
	roots            map[string]struct{}
	strings          map[string]struct{}
	lifecycle        map[backendLifecycleToken]struct{}
	pathBytes        int
	maxEntries       int
	maxPathBytes     int
	fullSync         bool
	lostEvents       bool
	startupCatchup   bool
	reasons          WatchSyncReasons
	preparedRecovery any
	immediate        bool // Keep control urgency with the batch it belongs to.
	onOverflow       func(WatchBatchPromotionReason)
}

type pendingBackendRename struct {
	Path     string
	Root     string
	ItemType backendItemType
}

func newPendingWatchBatch(maxEntries, maxPathBytes int) *pendingWatchBatch {
	return &pendingWatchBatch{
		paths:          make(map[string]struct{}),
		orderedPaths:   make(map[string]struct{}),
		renames:        make(map[WatchRename]struct{}),
		backendRenames: make(map[pendingBackendRename]struct{}),
		roots:          make(map[string]struct{}),
		strings:        make(map[string]struct{}),
		lifecycle:      make(map[backendLifecycleToken]struct{}),
		maxEntries:     maxEntries,
		maxPathBytes:   maxPathBytes,
	}
}

func (p *pendingWatchBatch) Empty() bool {
	return !p.fullSync && len(p.paths) == 0 && len(p.renames) == 0 &&
		len(p.backendRenames) == 0 && len(p.roots) == 0 && len(p.lifecycle) == 0
}

func (p *pendingWatchBatch) Add(path string) {
	p.preparedRecovery = nil
	if _, exists := p.paths[path]; exists {
		return
	}
	if !p.retainStrings(path) {
		return
	}
	p.paths[path] = struct{}{}
}

// AddCreatedSubtreePath retains one file found under a newly created
// directory while reserving enough capacity for the owning-root fallback. If
// the file would consume that reserve, the root is retained instead and the
// caller stops enumerating. Unrelated pending work can still exhaust even the
// reserve, in which case the existing full-sync overflow contract applies.
func (p *pendingWatchBatch) AddCreatedSubtreePath(path, root string) bool {
	if p.fullSync {
		return false
	}
	if _, exists := p.paths[path]; exists {
		return true
	}
	if root == "" || p.canRetainStrings(path, root) {
		p.Add(path)
		return !p.fullSync
	}
	p.AddReconcileRoot(root)
	return false
}

func (p *pendingWatchBatch) AddRename(rename WatchRename) {
	p.preparedRecovery = nil
	if rename.Path == "" {
		return
	}
	if _, exists := p.renames[rename]; exists {
		return
	}
	if len(p.renames)+1 > p.maxEntries {
		p.overflow(WatchBatchPromotionEntryLimit)
		return
	}
	if !p.retainStrings(rename.Path, rename.Root, rename.Agent) {
		return
	}
	p.renames[rename] = struct{}{}
}

func (p *pendingWatchBatch) AddReconcileRoot(root string) {
	p.preparedRecovery = nil
	if root == "" {
		return
	}
	if _, exists := p.roots[root]; exists {
		return
	}
	if !p.retainStrings(root) {
		return
	}
	p.roots[root] = struct{}{}
}

func (p *pendingWatchBatch) AddBackendEvent(event BackendEvent) bool {
	p.preparedRecovery = nil
	if event.Op == BackendOpUnknown {
		return !p.fullSync
	}
	wasFullSync := p.fullSync
	// Lifecycle acknowledgement remains necessary after a batch has already
	// been promoted to authoritative reconciliation. Record the token first so
	// sustained overflow cannot strand a backend gate.
	if event.Lifecycle.valid() {
		p.AddLifecycle(event.Lifecycle)
	}
	p.reasons |= event.Reasons
	if event.Op&BackendOpFullSync != 0 {
		if event.Reasons == 0 {
			p.reasons |= watchReasonBackendEventLoss
		}
		p.AddFullSync()
		return false
	}
	if event.Op&BackendOpReconcileRootChange != 0 {
		root := event.Root
		if root == "" {
			root = event.Path
		}
		p.AddReconcileRoot(root)
	}
	if event.Op&BackendOpRename != 0 {
		rename := pendingBackendRename{
			Path:     event.Path,
			Root:     event.Root,
			ItemType: event.ItemType,
		}
		if rename.Path == "" {
			return wasFullSync || !p.fullSync
		}
		if _, exists := p.backendRenames[rename]; exists {
			return true
		}
		if !p.retainStrings(rename.Path, rename.Root) {
			return false
		}
		p.backendRenames[rename] = struct{}{}
		return wasFullSync || !p.fullSync
	}
	if event.Op&BackendOpReconcileRootChange == 0 && event.Path != "" {
		p.Add(event.Path)
	}
	return wasFullSync || !p.fullSync
}

func (p *pendingWatchBatch) AddLifecycle(token backendLifecycleToken) {
	if !token.valid() {
		return
	}
	if _, exists := p.lifecycle[token]; exists {
		return
	}
	if len(p.strings)+len(p.lifecycle)+1 > p.maxEntries {
		p.overflow(WatchBatchPromotionEntryLimit)
		if len(p.lifecycle)+1 > p.maxEntries {
			return
		}
	}
	p.lifecycle[token] = struct{}{}
}

func (p *pendingWatchBatch) AddFullSync() {
	p.makeFullSync(true)
}

// retainFullSync adds a retry marker without discarding newer fine-grained
// work that arrived while the failed authoritative callback was running.
func (p *pendingWatchBatch) retainFullSync() {
	p.preparedRecovery = nil
	p.fullSync = true
}

// merge retains another bounded accumulator's observable work. The source is
// immutable for the duration of the call, which lets native callbacks publish
// through an atomic handoff while the watcher drains the primary accumulator.
func (p *pendingWatchBatch) merge(other *pendingWatchBatch) {
	if other == nil {
		return
	}
	prepared := other.preparedRecovery
	if !p.Empty() && p.preparedRecovery != prepared {
		prepared = nil
	}
	defer func() {
		if !p.fullSync {
			p.preparedRecovery = prepared
		}
	}()
	p.immediate = p.immediate || other.immediate
	p.startupCatchup = p.startupCatchup || other.startupCatchup
	p.reasons |= other.reasons
	if other.fullSync {
		p.makeFullSync(other.lostEvents)
	}
	for path := range other.paths {
		p.Add(path)
	}
	for rename := range other.renames {
		p.AddRename(rename)
	}
	for rename := range other.backendRenames {
		p.AddBackendEvent(BackendEvent{
			Path: rename.Path, Root: rename.Root,
			Op: BackendOpRename, ItemType: rename.ItemType,
		})
	}
	for root := range other.roots {
		p.AddReconcileRoot(root)
	}
	for token := range other.lifecycle {
		p.AddLifecycle(token)
	}
	for path := range other.orderedPaths {
		if _, ok := p.paths[path]; ok {
			p.orderedPaths[path] = struct{}{}
		}
	}
}

func (p *pendingWatchBatch) retainStrings(values ...string) bool {
	additionalEntries, additionalBytes := p.retainedStringCost(values...)
	if len(p.strings)+additionalEntries > p.maxEntries {
		p.overflow(WatchBatchPromotionEntryLimit)
		return false
	}
	if p.pathBytes+additionalBytes > p.maxPathBytes {
		p.overflow(WatchBatchPromotionByteLimit)
		return false
	}
	for _, value := range values {
		if value != "" {
			p.strings[value] = struct{}{}
		}
	}
	p.pathBytes += additionalBytes
	return true
}

func (p *pendingWatchBatch) canRetainStrings(values ...string) bool {
	additionalEntries, additionalBytes := p.retainedStringCost(values...)
	return len(p.strings)+additionalEntries <= p.maxEntries &&
		p.pathBytes+additionalBytes <= p.maxPathBytes
}

func (p *pendingWatchBatch) retainedStringCost(values ...string) (int, int) {
	additionalEntries := 0
	additionalBytes := 0
	for i, value := range values {
		if value == "" {
			continue
		}
		if _, exists := p.strings[value]; exists {
			continue
		}
		duplicate := slices.Contains(values[:i], value)
		if duplicate {
			continue
		}
		additionalEntries++
		additionalBytes += len(value)
	}
	return additionalEntries, additionalBytes
}

func (p *pendingWatchBatch) overflow(reason WatchBatchPromotionReason) {
	switch reason {
	case WatchBatchPromotionEntryLimit:
		p.reasons |= watchReasonPendingEntries
	case WatchBatchPromotionByteLimit:
		p.reasons |= watchReasonPendingBytes
	}
	if !p.fullSync && p.onOverflow != nil {
		p.onOverflow(reason)
	}
	p.makeFullSync(true)
}

func (p *pendingWatchBatch) makeFullSync(lostEvents bool) {
	p.preparedRecovery = nil
	clear(p.paths)
	clear(p.orderedPaths)
	clear(p.renames)
	clear(p.backendRenames)
	clear(p.roots)
	clear(p.strings)
	p.pathBytes = 0
	p.fullSync = true
	p.lostEvents = p.lostEvents || lostEvents
}

func (p *pendingWatchBatch) Take() (WatchBatch, bool) {
	return p.TakeWithRootAgents(nil)
}

func (p *pendingWatchBatch) TakeWithRootAgents(
	agentsForRoot func(string) []string,
) (WatchBatch, bool) {
	if p.Empty() {
		return WatchBatch{}, false
	}
	p.immediate = false
	startupCatchup := p.startupCatchup
	p.startupCatchup = false
	if p.fullSync {
		p.preparedRecovery = nil
		p.fullSync = false
		lostEvents := p.lostEvents
		p.lostEvents = false
		tokens := p.takeLifecycleTokens()
		return WatchBatch{
			FullSync: true, LostEvents: lostEvents, Reasons: p.takeReasons(),
			StartupCatchup: startupCatchup, lifecycleTokens: tokens,
		}, true
	}
	for rename := range p.backendRenames {
		agents := []string{""}
		if agentsForRoot != nil {
			agents = agentsForRoot(rename.Root)
			if len(agents) == 0 {
				agents = []string{""}
			}
		}
		for _, agent := range agents {
			p.AddRename(WatchRename{
				Path:     rename.Path,
				Root:     rename.Root,
				Agent:    agent,
				ItemType: watchItemType(rename.ItemType),
			})
			if p.fullSync {
				p.fullSync = false
				lostEvents := p.lostEvents
				p.lostEvents = false
				tokens := p.takeLifecycleTokens()
				return WatchBatch{
					FullSync: true, LostEvents: lostEvents, Reasons: p.takeReasons(),
					StartupCatchup: startupCatchup, lifecycleTokens: tokens,
				}, true
			}
		}
	}

	paths := make([]string, 0, len(p.paths))
	for path := range p.paths {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	renames := make([]WatchRename, 0, len(p.renames))
	for rename := range p.renames {
		renames = append(renames, rename)
	}
	slices.SortFunc(renames, func(a, b WatchRename) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := strings.Compare(a.Root, b.Root); c != 0 {
			return c
		}
		if c := strings.Compare(a.Agent, b.Agent); c != 0 {
			return c
		}
		return int(a.ItemType) - int(b.ItemType)
	})
	roots := make([]string, 0, len(p.roots))
	for root := range p.roots {
		roots = append(roots, root)
	}
	slices.Sort(roots)
	clear(p.paths)
	clear(p.orderedPaths)
	clear(p.renames)
	clear(p.backendRenames)
	clear(p.roots)
	clear(p.strings)
	tokens := p.takeLifecycleTokens()
	p.pathBytes = 0
	lostEvents := p.lostEvents
	p.lostEvents = false
	prepared := p.preparedRecovery
	p.preparedRecovery = nil
	return WatchBatch{
		Paths: paths, Renames: renames, ReconcileRoots: roots,
		LostEvents: lostEvents, StartupCatchup: startupCatchup, Reasons: p.takeReasons(),
		lifecycleTokens: tokens, PreparedBy: prepared,
	}, true
}

func (p *pendingWatchBatch) takeLifecycleTokens() []backendLifecycleToken {
	if len(p.lifecycle) == 0 {
		return nil
	}
	tokens := make([]backendLifecycleToken, 0, len(p.lifecycle))
	for token := range p.lifecycle {
		tokens = append(tokens, token)
	}
	clear(p.lifecycle)
	return tokens
}

// EventSink holds the work a watcher has collected but not yet handed to its
// callback. While a callback holds the engine lock, that callback can take
// urgent paths from it; see LiveInboxFrom.
type EventSink struct {
	mu      sync.Mutex
	pending *pendingWatchBatch
	// retry holds failed work apart from pending so fresh events neither wait
	// for nor reset the failed work's backoff.
	retry     *pendingWatchBatch
	handoff   atomic.Pointer[pendingWatchBatch]
	overflows boundedCounter
	wake      chan struct{}
	// liveWake nudges the pass holding the engine lock to take pending paths.
	liveWake atomic.Pointer[func()]
	// liveReleased lets that pass take pending paths once. The watcher sets it
	// only when the paths are due under its minimum interval, and any take of
	// pending work clears it, so later paths wait for a new release.
	liveReleased bool
	flushLive    *FlushWork
}

// releaseLive lets the pass holding the engine lock take the pending
// independent paths and wakes it. It reports whether any were pending.
func (s *EventSink) releaseLive() bool {
	s.mu.Lock()
	s.absorbHandoff()
	s.liveReleased = !s.pending.startupCatchup && len(s.pending.independentPaths()) > 0
	released := s.liveReleased
	s.mu.Unlock()
	if released {
		s.signalLive()
	}
	return released
}

// revokeLive withdraws a release the pass did not use.
func (s *EventSink) revokeLive() {
	s.mu.Lock()
	s.liveReleased = false
	s.mu.Unlock()
}

// TakeReleasedPaths takes the pending independent paths if the watcher
// released them, and consumes the release.
func (s *EventSink) TakeReleasedPaths() (WatchBatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveReleased {
		return WatchBatch{}, false
	}
	return s.takePathsOnlyLocked()
}

type liveInboxKey struct{}

// LiveInboxFrom returns the watcher's pending work for the callback that ctx
// belongs to, or nil when the callback may not take any.
func LiveInboxFrom(ctx context.Context) *EventSink {
	sink, _ := ctx.Value(liveInboxKey{}).(*EventSink)
	return sink
}

// BindWake sets the function that wakes the pass holding the engine lock.
func (s *EventSink) BindWake(wake func()) { s.liveWake.Store(&wake) }

// signalLive wakes the pass holding the engine lock, if a callback bound one.
func (s *EventSink) signalLive() {
	if wake := s.liveWake.Load(); wake != nil {
		(*wake)()
	}
}

// FlushWork is a flush's batch for the pass holding the engine lock. The
// pass sends the result on done.
type FlushWork struct {
	Batch WatchBatch
	Done  chan error
}

// OfferFlush hands a flush to the pass holding the engine lock and wakes it.
func (s *EventSink) OfferFlush(work *FlushWork) {
	s.mu.Lock()
	s.flushLive = work
	s.mu.Unlock()
	s.signalLive()
}

// TakeFlush takes the offered flush, or returns nil when there is none.
func (s *EventSink) TakeFlush() *FlushWork {
	s.mu.Lock()
	defer s.mu.Unlock()
	work := s.flushLive
	s.flushLive = nil
	return work
}

// splitFlushPaths keeps paths overlapping ordered work in the flush batch.
func splitFlushPaths(batch *WatchBatch) WatchBatch {
	if batch.FullSync || batch.LostEvents || batch.StartupCatchup ||
		batch.PreparedBy != nil || len(batch.lifecycleTokens) > 0 {
		return WatchBatch{}
	}
	index := watchPathIndex{scopes: make(map[string]struct{}), ancestors: make(map[string]struct{})}
	for _, root := range batch.ReconcileRoots {
		index.add(root)
	}
	for _, rename := range batch.Renames {
		index.add(rename.Path)
	}
	var live, ordered []string
	for _, path := range batch.Paths {
		if index.overlaps(path) {
			ordered = append(ordered, path)
		} else {
			live = append(live, path)
		}
	}
	batch.Paths = ordered
	return WatchBatch{Paths: live}
}

type boundedCounter struct {
	value atomic.Uint32
}

func (c *boundedCounter) Add(delta uint32) {
	for delta > 0 {
		current := c.value.Load()
		if current == math.MaxUint32 {
			return
		}
		remaining := math.MaxUint32 - current
		increment := min(delta, remaining)
		if c.value.CompareAndSwap(current, current+increment) {
			return
		}
	}
}

func (c *boundedCounter) Inc() { c.Add(1) }

func (c *boundedCounter) Load() uint32 { return c.value.Load() }

// NewEventSink returns a sink that turns fine-grained work into a full sync
// once it holds more than maxEntries strings or maxPathBytes bytes.
func NewEventSink(maxEntries, maxPathBytes int) *EventSink {
	sink := &EventSink{
		pending: newPendingWatchBatch(maxEntries, maxPathBytes),
		wake:    make(chan struct{}, 1),
	}
	sink.pending.onOverflow = func(WatchBatchPromotionReason) { sink.overflows.Inc() }
	sink.resetRetry()
	return sink
}

func (s *EventSink) resetRetry() {
	s.retry = newPendingWatchBatch(s.pending.maxEntries, s.pending.maxPathBytes)
	s.retry.onOverflow = func(WatchBatchPromotionReason) { s.overflows.Inc() }
}

func (s *EventSink) TryAccumulate(
	accumulate func(add func(BackendEvent) bool) bool,
) bool {
	batch := newPendingWatchBatch(s.pending.maxEntries, s.pending.maxPathBytes)
	batch.onOverflow = func(WatchBatchPromotionReason) { s.overflows.Inc() }
	meaningful := accumulate(batch.AddBackendEvent)
	if batch.Empty() {
		return true
	}
	s.publishHandoff(batch)
	if meaningful {
		s.signal()
	}
	return true
}

func (s *EventSink) Add(event BackendEvent) {
	s.mu.Lock()
	s.absorbHandoff()
	s.pending.AddBackendEvent(event)
	s.mu.Unlock()
}

func (s *EventSink) AddCreatedSubtreePath(path, root string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHandoff()
	return s.pending.AddCreatedSubtreePath(path, root)
}

// RetainAuthoritative records a lifecycle-bearing full reconciliation through
// the same lock-free bounded handoff used by native callbacks.
func (s *EventSink) RetainAuthoritative(token backendLifecycleToken, reasons WatchSyncReasons) {
	batch := newPendingWatchBatch(s.pending.maxEntries, s.pending.maxPathBytes)
	batch.AddFullSync()
	batch.reasons |= reasons
	batch.AddLifecycle(token)
	batch.immediate = true
	s.publishHandoff(batch)
	s.signal()
}

func (s *EventSink) Empty() bool {
	if s.handoff.Load() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending.Empty() && s.retry.Empty()
}

// PendingEmpty reports whether fresh work, excluding retained retries, waits.
func (s *EventSink) PendingEmpty() bool {
	if s.handoff.Load() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending.Empty()
}

func (s *EventSink) RetryEmpty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retry.Empty()
}

func (s *EventSink) RetryNeedsReconciliation() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retry.fullSync || len(s.retry.roots) > 0
}

// Take drains fresh work together with any retained retry.
func (s *EventSink) Take(
	agentsForRoot func(string) []string,
) (WatchBatch, bool) {
	return s.take(agentsForRoot, true)
}

// TakePending drains fresh work and leaves retained retries for their backoff.
func (s *EventSink) TakePending(
	agentsForRoot func(string) []string,
) (WatchBatch, bool) {
	return s.take(agentsForRoot, false)
}

func (s *EventSink) take(
	agentsForRoot func(string) []string, includeRetry bool,
) (WatchBatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.liveReleased = false
	s.absorbHandoff()
	if includeRetry && !s.retry.Empty() {
		retry := s.retry
		s.resetRetry()
		if retry.fullSync {
			// merge would clear fresh paths that a full sync may not cover, such
			// as files under an outer root beside an unavailable nested root.
			s.pending.retainFullSync()
			retry.fullSync = false
		}
		s.pending.merge(retry)
		// merge carries lostEvents only with a full sync; a scoped retry keeps it too.
		s.pending.lostEvents = s.pending.lostEvents || retry.lostEvents
	}
	return s.pending.TakeWithRootAgents(agentsForRoot)
}

// watchPathIndex answers whether a path overlaps an ordered scope without
// comparing every pending path against every scope.
type watchPathIndex struct {
	scopes    map[string]struct{}
	ancestors map[string]struct{}
}

func visitWatchPathPrefixes(path string, visit func(string)) {
	path = filepath.Clean(path)
	if path == "." || path == "" {
		return
	}
	visit(path)
	for i := range len(path) {
		if !IsPathBoundary(path[i]) {
			continue
		}
		prefix := path[:i]
		if i == 0 && path[i] == byte(filepath.Separator) {
			prefix = string(filepath.Separator)
		}
		if prefix != "" && prefix != "." && filepath.Clean(prefix) == prefix {
			visit(prefix)
		}
	}
}

func (index *watchPathIndex) add(path string) {
	path = filepath.Clean(path)
	if path == "." || path == "" {
		return
	}
	index.scopes[path] = struct{}{}
	visitWatchPathPrefixes(path, func(prefix string) { index.ancestors[prefix] = struct{}{} })
}

func (index *watchPathIndex) overlaps(path string) bool {
	path = filepath.Clean(path)
	if _, ok := index.ancestors[path]; ok {
		return true
	}
	found := false
	visitWatchPathPrefixes(path, func(prefix string) {
		if _, ok := index.scopes[prefix]; ok {
			found = true
		}
	})
	return found
}

// independentPaths returns fresh paths outside pending ordered work.
func (p *pendingWatchBatch) independentPaths() []string {
	index := watchPathIndex{scopes: make(map[string]struct{}), ancestors: make(map[string]struct{})}
	for path := range p.orderedPaths {
		index.add(path)
	}
	for root := range p.roots {
		index.add(root)
	}
	for rename := range p.renames {
		index.add(rename.Path)
	}
	for rename := range p.backendRenames {
		index.add(rename.Path)
	}
	var paths []string
	for path := range p.paths {
		if !index.overlaps(path) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

// PathsOnlyPending reports whether independent fresh paths can run now.
func (s *EventSink) PathsOnlyPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHandoff()
	return !s.pending.startupCatchup && len(s.pending.independentPaths()) > 0
}

func (s *EventSink) TakePathsOnly() (WatchBatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takePathsOnlyLocked()
}

func (s *EventSink) takePathsOnlyLocked() (WatchBatch, bool) {
	s.liveReleased = false
	s.absorbHandoff()
	p := s.pending
	if p.startupCatchup {
		return WatchBatch{}, false
	}
	paths := p.independentPaths()
	if len(paths) == 0 {
		return WatchBatch{}, false
	}
	for _, path := range paths {
		delete(p.paths, path)
	}
	// Rebuild the unique-string budget for the ordered work left behind.
	clear(p.strings)
	p.pathBytes = 0
	for path := range p.paths {
		p.retainStrings(path)
	}
	for root := range p.roots {
		p.retainStrings(root)
	}
	for rename := range p.renames {
		p.retainStrings(rename.Path, rename.Root, rename.Agent)
	}
	for rename := range p.backendRenames {
		p.retainStrings(rename.Path, rename.Root)
	}
	if p.Empty() {
		p.immediate = false
		p.preparedRecovery = nil
	}
	return WatchBatch{Paths: paths}, true
}

// RetainRetry keeps failed work in the retry slot until its backoff expires.
func (s *EventSink) RetainRetry(retry WatchBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHandoff()
	retainWatchRetry(s.retry, retry)
}

func (s *EventSink) RetainRetryImmediate(retry WatchBatch) {
	s.mu.Lock()
	s.absorbHandoff()
	retainWatchRetry(s.pending, retry)
	for _, path := range retry.Paths {
		if _, ok := s.pending.paths[path]; ok {
			s.pending.orderedPaths[path] = struct{}{}
		}
	}
	s.pending.immediate = true
	s.mu.Unlock()
	s.signal()
}

func (s *EventSink) MarkImmediate() {
	s.mu.Lock()
	s.absorbHandoff()
	if !s.pending.Empty() {
		for path := range s.pending.paths {
			s.pending.orderedPaths[path] = struct{}{}
		}
		s.pending.immediate = true
	}
	s.mu.Unlock()
}

func (s *EventSink) publishHandoff(batch *pendingWatchBatch) {
	for {
		current := s.handoff.Load()
		if current == nil {
			if s.handoff.CompareAndSwap(nil, batch) {
				return
			}
			continue
		}

		merged := newPendingWatchBatch(current.maxEntries, current.maxPathBytes)
		merged.merge(current)
		merged.merge(batch)
		capacityOverflow := !current.fullSync && !batch.fullSync && merged.fullSync
		if s.handoff.CompareAndSwap(current, merged) {
			if capacityOverflow {
				s.overflows.Inc()
			}
			return
		}
	}
}

// absorbHandoff runs only while mu is held. Native callbacks never acquire mu:
// they publish one independently bounded accumulator and return immediately.
func (s *EventSink) absorbHandoff() bool {
	batch := s.handoff.Swap(nil)
	if batch == nil {
		return false
	}
	s.pending.merge(batch)
	return true
}

func (s *EventSink) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *EventSink) immediatePending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absorbHandoff()
	return s.pending.immediate && !s.pending.Empty()
}

// Watcher schedules backend changes into serialized callbacks with short-burst
// batching and a dispatch floor.
type Watcher struct {
	onChange           WatchCallback
	livePathHandoffs   bool
	onCoverageDegraded func([]string) error
	onPollingRequired  func(PollingObligation) error
	callbackCtx        context.Context
	callbackCancel     context.CancelFunc
	backend            Backend
	eventSink          *EventSink
	batchDelay         time.Duration
	minInterval        time.Duration
	intervalOverride   *IntervalOverride
	liveInterval       time.Duration
	maxEntries         int
	dispatchEnabled    atomic.Bool
	dispatchMu         sync.Mutex
	rootAgentsMu       sync.RWMutex
	rootAgents         map[string][]string
	// rootScopes retains the full WatchScope set per physical root path,
	// including scopes with empty Agent strings. The start-failure path uses
	// this to emit PollingScope{Root: scope.SyncDir} rather than the physical
	// path, so the coordinator's overlap check can match the configured dir.
	rootScopes          map[string][]WatchScope
	registeredSyncRoots []string
	stopping            bool
	lifecycleMu         sync.Mutex
	lifecycle           watcherLifecycle
	startErr            error
	stop                chan struct{}
	done                chan struct{}
	flushRequests       chan flushRequest
	backendStopOnce     sync.Once
	doneOnce            sync.Once
}

// completeRootPlanBackend owns lifecycle coverage for roots that may not
// exist yet. Portable backends continue using Watcher's per-root fallback.
type completeRootPlanBackend interface {
	RegisterRoots([]WatchRoot, int) []RecursiveWatchResult
}

type watcherLifecycle uint8

const (
	watcherNew watcherLifecycle = iota
	watcherCollecting
	watcherDispatching
	watcherStopped
)

// NewWatcher creates a file watcher that uses delay for both batching and the
// minimum interval between callbacks.
func NewWatcher(delay time.Duration, onChange func(batch WatchBatch), excludes []string) (*Watcher, error) {
	return NewWatcherWithInterval(delay, delay, onChange, excludes)
}

// NewWatcherWithInterval creates a file watcher with separate batching and
// minimum callback intervals.
func NewWatcherWithInterval(
	batchDelay, minInterval time.Duration,
	onChange func(batch WatchBatch), excludes []string,
) (*Watcher, error) {
	return newWatcherWithLimits(
		batchDelay,
		minInterval,
		onChange,
		excludes,
		DefaultMaxEntries,
		DefaultMaxPathBytes,
	)
}

// NewWatcherWithCallback creates a watcher whose serialized callback reports
// whether an authoritative reconciliation succeeded. Failed reconciliation
// markers remain pending for a later callback attempt.
func NewWatcherWithCallback(
	batchDelay, minInterval time.Duration,
	onChange WatchCallback, excludes []string, options WatcherOptions,
) (*Watcher, error) {
	backend, err := newWatchBackend(excludes)
	if err != nil {
		return nil, err
	}
	return NewWatcherWithBackendOptions(
		batchDelay, minInterval, onChange, backend,
		DefaultMaxEntries, DefaultMaxPathBytes,
		options,
	)
}

func newWatcherWithLimits(
	batchDelay, minInterval time.Duration,
	onChange func(batch WatchBatch), excludes []string,
	maxEntries, maxPathBytes int,
) (*Watcher, error) {
	if onChange == nil {
		return nil, fmt.Errorf("onChange callback is nil: %w", os.ErrInvalid)
	}

	backend, err := newWatchBackend(excludes)
	if err != nil {
		return nil, err
	}
	return newWatcherWithBackend(
		batchDelay,
		minInterval,
		func(_ context.Context, batch WatchBatch) error {
			for _, rename := range batch.Renames {
				if !slices.Contains(batch.Paths, rename.Path) {
					batch.Paths = append(batch.Paths, rename.Path)
				}
			}
			slices.Sort(batch.Paths)
			onChange(batch)
			return nil
		},
		backend,
		maxEntries,
		maxPathBytes,
	)
}

func newWatcherWithBackend(
	batchDelay, minInterval time.Duration,
	onChange WatchCallback, backend Backend,
	maxEntries, maxPathBytes int,
) (*Watcher, error) {
	return NewWatcherWithBackendOptions(
		batchDelay, minInterval, onChange, backend, maxEntries, maxPathBytes,
		WatcherOptions{},
	)
}

// NewWatcherWithBackendOptions creates a watcher on a given backend, so a
// caller can drive it with its own events.
func NewWatcherWithBackendOptions(
	batchDelay, minInterval time.Duration,
	onChange WatchCallback, backend Backend,
	maxEntries, maxPathBytes int,
	options WatcherOptions,
) (*Watcher, error) {
	if onChange == nil {
		return nil, fmt.Errorf("onChange callback is nil: %w", os.ErrInvalid)
	}
	if backend == nil {
		return nil, fmt.Errorf("watch backend is nil: %w", os.ErrInvalid)
	}

	callbackCtx, callbackCancel := context.WithCancel(context.Background())
	w := &Watcher{
		onChange:           onChange,
		livePathHandoffs:   options.LivePathHandoffs,
		onCoverageDegraded: options.OnCoverageDegraded,
		onPollingRequired:  options.OnPollingRequired,
		callbackCtx:        callbackCtx,
		callbackCancel:     callbackCancel,
		backend:            backend,
		eventSink:          NewEventSink(maxEntries, maxPathBytes),
		batchDelay:         batchDelay,
		minInterval:        minInterval,
		intervalOverride:   options.MinIntervalOverride,
		liveInterval:       options.LiveInterval,
		maxEntries:         maxEntries,
		rootAgents:         make(map[string][]string),
		rootScopes:         make(map[string][]WatchScope),
		stop:               make(chan struct{}),
		done:               make(chan struct{}),
		flushRequests:      make(chan flushRequest),
	}
	if direct, ok := backend.(directEventBackend); ok {
		direct.bindEventSink(w.eventSink)
	}
	if degraded, ok := backend.(coverageDegradationBackend); ok {
		degraded.bindCoverageDegraded(options.OnCoverageDegraded)
	}
	if ownership, ok := backend.(pollingOwnershipBackend); ok {
		ownership.bindPollingOwnership(
			options.OnPollingRequired, options.OnPollingReleased,
		)
	}
	if loss, ok := backend.(nativeEventLossBackend); ok {
		loss.bindNativeEventsLost(options.OnNativeEventsLost)
	}
	return w, nil
}

// SetRootAgents records the exact configured agents that own a logical watch
// root. It must be called before Start for roots whose rename events need
// indexed descendant classification.
func (w *Watcher) SetRootAgents(root string, agents []string) {
	w.rootAgentsMu.Lock()
	defer w.rootAgentsMu.Unlock()
	owners := append([]string(nil), agents...)
	slices.Sort(owners)
	owners = slices.Compact(owners)
	w.rootAgents[filepath.Clean(root)] = owners
}

func (w *Watcher) agentsForRoot(root string) []string {
	w.rootAgentsMu.RLock()
	defer w.rootAgentsMu.RUnlock()
	return append([]string(nil), w.rootAgents[filepath.Clean(root)]...)
}

// setRootScopes records the complete WatchScope set for a physical root,
// including scopes with empty Agent strings. It is called from RegisterRoots
// alongside SetRootAgents so the start-failure emission can use scope.SyncDir
// rather than the physical path.
func (w *Watcher) setRootScopes(root string, scopes []WatchScope) {
	w.rootAgentsMu.Lock()
	defer w.rootAgentsMu.Unlock()
	stored := append([]WatchScope(nil), scopes...)
	w.rootScopes[filepath.Clean(root)] = stored
}

// WatchRecursive walks a directory tree and adds all
// subdirectories to the watch list. Returns the number
// of directories watched and unwatched (failed to add).
func (w *Watcher) WatchRecursive(root string) (watched int, unwatched int, err error) {
	result := w.WatchRecursiveBudgeted(root, math.MaxInt)
	return result.Watched, result.Unwatched, result.Err
}

// WatchRecursiveBudgeted walks a directory tree and adds at most
// budget subdirectories to the watch list. The walk stops as soon
// as the budget is exhausted or fsnotify reports resource
// exhaustion, so the caller can degrade the rest of the tree to
// polling without continuing to traverse it.
func (w *Watcher) WatchRecursiveBudgeted(root string, budget int) RecursiveWatchResult {
	return w.backend.AddRecursive(root, budget)
}

// WatchShallow adds only the root directory to the watch list,
// without recursing into subdirectories. Use this for directories
// with many subdirectories where periodic sync handles changes.
// Returns true if the directory was successfully watched.
func (w *Watcher) WatchShallow(root string) bool {
	return w.backend.AddShallow(root) == nil
}

// Start begins processing file events and dispatching callbacks. Callers that
// need to cover a startup scan use StartCollecting followed by OpenDispatch.
func (w *Watcher) Start() error {
	return w.start(true)
}

// StartCollecting begins draining the native backend into the bounded event
// sink without invoking callbacks.
func (w *Watcher) StartCollecting() error {
	return w.start(false)
}

func (w *Watcher) start(openDispatch bool) error {
	w.lifecycleMu.Lock()

	if w.lifecycle == watcherCollecting && openDispatch {
		w.lifecycle = watcherDispatching
		w.dispatchEnabled.Store(true)
		w.lifecycleMu.Unlock()
		w.eventSink.signal()
		return nil
	}
	if w.lifecycle != watcherNew {
		err := w.startErr
		w.lifecycleMu.Unlock()
		return err
	}

	backendErr := w.backend.Start()
	if backendErr != nil {
		w.lifecycle = watcherStopped
		w.beginStopping()
		w.stopBackend()
		w.finish()

		// Snapshot the callback obligations under the lock so the external
		// callbacks run after lifecycleMu is released. A callback that calls
		// w.Stop(), w.Start(), or w.OpenDispatch() must be able to re-acquire
		// lifecycleMu without deadlocking.
		//
		// Lock order: lifecycleMu → rootAgentsMu.RLock is safe; rootAgentsMu
		// is never acquired while lifecycleMu is held by other callers.
		type startFailureEntry struct {
			path   string
			scopes []WatchScope
		}
		var obligations []PollingObligation
		var fallbackRoots []string
		if w.onPollingRequired != nil {
			// Backend start failed while onPollingRequired is set. The
			// caller's pre-start obligations (watchPollingObligations) only
			// cover roots with known problems; cleanly-registered roots have
			// none and would otherwise go dark. Emit one obligation per
			// registered root so native-backend failure never silently drops
			// clean roots.
			//
			// Use the full WatchScope set from rootScopes (not just agent
			// names from rootAgents) so each scope's SyncDir becomes the
			// PollingScope Root. The physical path is used only for the
			// obligation Key and Probe; when the two differ (the common case
			// for nested provider roots), using the physical path would leave
			// the configured dir with no authoritative polling coverage.
			//
			// Preserve the invariant that a root whose scopes genuinely have
			// no agent still gets one empty-agent scope so coverage is never
			// silently dropped, but do NOT synthesise an extra empty-agent
			// scope for a root that already has named scopes.
			w.rootAgentsMu.RLock()
			entries := make([]startFailureEntry, 0, len(w.rootScopes))
			for path, scopes := range w.rootScopes {
				entries = append(entries, startFailureEntry{
					path:   path,
					scopes: append([]WatchScope(nil), scopes...),
				})
			}
			w.rootAgentsMu.RUnlock()
			for _, e := range entries {
				var pollScopes []PollingScope
				for _, scope := range e.scopes {
					root := scope.SyncDir
					if root == "" {
						root = e.path
					}
					pollScopes = append(pollScopes, PollingScope{
						Agent: scope.Agent,
						Root:  root,
					})
				}
				if len(pollScopes) == 0 {
					// No scopes at all: emit a synthetic empty-agent scope so
					// this root is not silently dropped by the coordinator.
					pollScopes = []PollingScope{{Root: e.path}}
				}
				obligations = append(obligations, PollingObligation{
					Key:    "startfailure:" + e.path,
					Scopes: pollScopes,
					Probe:  e.path,
				})
			}
		} else if w.onCoverageDegraded != nil && len(w.registeredSyncRoots) > 0 {
			fallbackRoots = append([]string(nil), w.registeredSyncRoots...)
		}

		// Set startErr to a preliminary value before releasing lifecycleMu so
		// any concurrent Start()/Stop() call observes failure and returns a
		// non-nil error rather than seeing a nil startErr.
		prelimErr := fmt.Errorf("starting %s backend: %w", w.backend.Name(), backendErr)
		w.startErr = prelimErr
		log.Printf("watcher: %v", prelimErr)
		w.lifecycleMu.Unlock()

		// Invoke all external callbacks after releasing lifecycleMu.
		var callbackErr error
		for _, ob := range obligations {
			callbackErr = errors.Join(callbackErr, w.onPollingRequired(ob))
		}
		if len(fallbackRoots) > 0 {
			callbackErr = errors.Join(callbackErr, w.onCoverageDegraded(fallbackRoots))
		}

		if callbackErr == nil {
			return prelimErr
		}
		// Incorporate callback errors into the final startErr so callers that
		// retry Start() see the complete failure reason.
		finalErr := fmt.Errorf("starting %s backend: %w",
			w.backend.Name(), errors.Join(backendErr, callbackErr))
		w.lifecycleMu.Lock()
		w.startErr = finalErr
		w.lifecycleMu.Unlock()
		return finalErr
	}

	w.lifecycle = watcherCollecting
	go w.loop()
	if openDispatch {
		w.lifecycle = watcherDispatching
		w.dispatchEnabled.Store(true)
	}
	w.lifecycleMu.Unlock()
	return nil
}

// QueueRetryBatch enqueues a retry batch into the watcher's event sink
// through the same retention path a failed callback uses, preserving the
// batch's LostEvents value: an ordinary queued full sync must not clear
// freshness caches the way a watcher-overflow full sync does. During
// collecting mode the batch dispatches when OpenDispatch fires; afterwards it
// dispatches like any backend event and follows the callback retry machinery
// on failure. The daemon uses it to hand a failed startup gap reconciliation
// to the watcher instead of leaving the affected roots undiscovered until an
// unrelated event, manual sync, or audit.
func (w *Watcher) QueueRetryBatch(batch WatchBatch) {
	if !batch.FullSync && len(batch.ReconcileRoots) == 0 &&
		len(batch.Paths) == 0 {
		return
	}
	w.eventSink.RetainRetryImmediate(batch)
}

// OpenDispatch transitions a collecting watcher to callback dispatch. It is
// idempotent and has no effect after Stop.
func (w *Watcher) OpenDispatch() {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	if w.lifecycle != watcherCollecting {
		return
	}
	w.lifecycle = watcherDispatching
	w.dispatchEnabled.Store(true)
	w.eventSink.MarkImmediate()
	w.eventSink.signal()
}

// PauseDispatch returns a dispatching watcher to collecting. Changes keep
// accumulating under the usual bounds, a callback already running finishes,
// and nothing new is delivered until OpenDispatch. A paused watcher starts no
// timers, so it costs nothing beyond receiving events.
func (w *Watcher) PauseDispatch() {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	if w.lifecycle != watcherDispatching {
		return
	}
	w.lifecycle = watcherCollecting
	w.dispatchEnabled.Store(false)
}

// flushRequest asks the dispatch loop to sync its fresh work now. With
// includeRetry, the retained retry goes with it instead of waiting out its
// backoff.
type flushRequest struct {
	result       chan error
	includeRetry bool
}

// FlushPending waits for the current callback and a snapshot of fresh work,
// including backend deliveries already ready when the request is handled.
// The dispatch loop owns both callbacks; retained retries keep their backoff.
func (w *Watcher) FlushPending(ctx context.Context) error {
	return w.flush(ctx, false)
}

// FlushPendingAndRetry is FlushPending for a caller that asked for a sync
// now: work that failed and waits for its retry is synced too.
func (w *Watcher) FlushPendingAndRetry(ctx context.Context) error {
	return w.flush(ctx, true)
}

func (w *Watcher) flush(ctx context.Context, includeRetry bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.dispatchEnabled.Load() {
		return errors.New("watcher dispatch is not open")
	}
	result := make(chan error, 1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return os.ErrClosed
	case w.flushRequests <- flushRequest{result: result, includeRetry: includeRetry}:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return os.ErrClosed
	case err := <-result:
		return err
	}
}

// Stop stops the watcher and waits for it to finish.
func (w *Watcher) Stop() {
	w.lifecycleMu.Lock()
	if w.lifecycle == watcherStopped {
		done := w.done
		w.lifecycleMu.Unlock()
		<-done
		return
	}
	wasRunning := w.lifecycle == watcherCollecting ||
		w.lifecycle == watcherDispatching
	w.lifecycle = watcherStopped
	w.dispatchEnabled.Store(false)
	w.beginStopping()
	w.stopBackend()
	if !wasRunning {
		w.finish()
	}
	done := w.done
	w.lifecycleMu.Unlock()
	<-done
}

func (w *Watcher) beginStopping() {
	w.dispatchMu.Lock()
	defer w.dispatchMu.Unlock()
	if w.stopping {
		return
	}
	w.stopping = true
	// Publish shutdown before cancellation can release the worker and let a
	// queued flush complete as if the watcher were still running.
	close(w.stop)
	w.callbackCancel()
}

func (w *Watcher) stopBackend() {
	w.backendStopOnce.Do(w.backend.Stop)
}

func (w *Watcher) finish() {
	w.doneOnce.Do(func() { close(w.done) })
}

// liveHandoffOpen reports whether independent paths may pass a running callback.
func (w *Watcher) liveHandoffOpen(callbackBusy bool) bool {
	return w.livePathHandoffs && callbackBusy
}

// liveCtx lets a callback's engine take pending paths when no slot is free.
func (w *Watcher) liveCtx() context.Context {
	if !w.livePathHandoffs {
		return w.callbackCtx
	}
	return context.WithValue(w.callbackCtx, liveInboxKey{}, w.eventSink)
}

func (w *Watcher) loop() {
	type callbackResult struct {
		batch     WatchBatch
		startedAt time.Time
		err       error
		secondary bool
		retry     bool
	}
	callbackDone := make(chan callbackResult, 1+maxLivePathHandoffs)
	var worker sync.WaitGroup
	var lastDispatch time.Time
	startCallback := func(batch WatchBatch, secondary, retry bool) {
		startedAt := time.Now()
		lastDispatch = startedAt
		worker.Go(func() {
			if batch.FullSync {
				log.Printf(
					"watcher: authoritative full sync requested (pending overflows=%d lost_events=%t reasons=%s)",
					w.eventSink.overflows.Load(), batch.LostEvents, batch.reconciliationReasons(),
				)
			} else {
				log.Printf("watcher: %d file(s) changed, triggering sync", len(batch.Paths))
			}
			err := w.onChange(w.liveCtx(), batch)
			select {
			case callbackDone <- callbackResult{batch: batch, startedAt: startedAt, err: err, secondary: secondary, retry: retry}:
			case <-w.stop:
			}
		})
	}

	var firstPendingAt time.Time
	var firstLivePendingAt time.Time
	pendingDelay := w.batchDelay
	consecutiveFailures := 0
	var timer *time.Timer
	var timerC <-chan time.Time
	callbackBusy := false
	liveBusy := 0
	// retryDueAt gates the sink's retained retry; fresh work keeps its own delay.
	var retryDueAt time.Time
	retrySplitPending := false
	immediatePending := false
	var flush chan error
	var flushDrainDone <-chan error
	// flushRetry marks a flush batch that carries the retained retry.
	flushRetry := false
	minInterval := w.minInterval
	var intervalChanged <-chan struct{}
	refreshInterval := func() {
		if w.intervalOverride == nil {
			return
		}
		var override time.Duration
		override, intervalChanged = w.intervalOverride.Current()
		minInterval = effectiveInterval(w.minInterval, override)
		if override > 0 && w.liveInterval > 0 {
			minInterval = min(minInterval, w.liveInterval)
		}
	}
	refreshInterval()
	var flushBatch WatchBatch
	var flushHasBatch bool
	var flushErr error
	flushStarted := false

	stopTimer := func() {
		if timer != nil {
			timer.Stop()
		}
		timer = nil
		timerC = nil
	}
	defer func() {
		stopTimer()
		worker.Wait()
		w.finish()
	}()

	schedule := func() {
		if !w.dispatchEnabled.Load() || timerC != nil || flush != nil {
			return
		}
		var deadline time.Time
		if callbackBusy || liveBusy > 0 {
			if !w.liveHandoffOpen(callbackBusy) {
				return
			}
			if !w.eventSink.PathsOnlyPending() {
				firstLivePendingAt = time.Time{}
				return
			}
			if firstLivePendingAt.IsZero() {
				firstLivePendingAt = time.Now()
			}
			deadline = firstLivePendingAt.Add(w.batchDelay)
		} else {
			firstLivePendingAt = time.Time{}
			if !w.eventSink.PendingEmpty() {
				deadline = firstPendingAt.Add(pendingDelay)
			}
			if !w.eventSink.RetryEmpty() && (deadline.IsZero() || retryDueAt.Before(deadline)) {
				deadline = retryDueAt
			}
		}
		if deadline.IsZero() {
			return
		}
		// Paths handed past a running callback are watcher-triggered syncs
		// too, so they wait out the same minimum interval.
		if !lastDispatch.IsZero() {
			floor := lastDispatch.Add(minInterval)
			if floor.After(deadline) {
				deadline = floor
			}
		}
		timer = time.NewTimer(time.Until(deadline))
		timerC = timer.C
	}

	dispatch := func() bool {
		if !w.dispatchEnabled.Load() || w.eventSink.Empty() || flush != nil {
			return true
		}
		w.dispatchMu.Lock()
		defer w.dispatchMu.Unlock()
		if w.stopping {
			return false
		}
		if callbackBusy || liveBusy > 0 {
			if !w.liveHandoffOpen(callbackBusy) {
				firstLivePendingAt = time.Time{}
				return true
			}
			if liveBusy >= maxLivePathHandoffs {
				// Every callback slot is busy. Let the pass holding the engine
				// lock take the pending paths once its running reads finish.
				firstLivePendingAt = time.Time{}
				if w.eventSink.releaseLive() {
					lastDispatch = time.Now()
				}
				return true
			}
			batch, ok := w.eventSink.TakePathsOnly()
			if !ok {
				firstLivePendingAt = time.Time{}
				schedule()
				return true
			}
			firstLivePendingAt = time.Time{}
			if w.eventSink.PendingEmpty() {
				firstPendingAt = time.Time{}
				pendingDelay = w.batchDelay
				immediatePending = false
			}
			liveBusy++
			startCallback(batch, true, false)
			return true
		}
		// Urgent work carries any retained retry with it, as before the split.
		includeRetry := !time.Now().Before(retryDueAt) ||
			w.eventSink.immediatePending()
		retryWaiting := !w.eventSink.RetryEmpty()
		var batch WatchBatch
		var ok bool
		// Let one fresh batch go first, then give the retry a turn even under steady writes.
		pathsOnly := includeRetry && retryWaiting && w.eventSink.RetryNeedsReconciliation() && !retrySplitPending && !immediatePending && !w.eventSink.immediatePending() && w.eventSink.PathsOnlyPending()
		if pathsOnly {
			batch, ok = w.eventSink.TakePathsOnly()
		} else if includeRetry {
			batch, ok = w.eventSink.Take(w.agentsForRoot)
		} else {
			batch, ok = w.eventSink.TakePending(w.agentsForRoot)
		}
		if !ok {
			schedule()
			return true
		}
		dispatchedRetry := includeRetry && retryWaiting && !pathsOnly
		if pathsOnly {
			retrySplitPending = true
		} else if dispatchedRetry {
			retrySplitPending = false
		}
		firstPendingAt = time.Time{}
		pendingDelay = w.batchDelay
		immediatePending = false
		callbackBusy = true
		startCallback(batch, false, dispatchedRetry)
		return true
	}

	for {
		if flush != nil && !callbackBusy && liveBusy == 0 && flushDrainDone == nil {
			if flushStarted || !flushHasBatch {
				flush <- flushErr
				flush, flushErr = nil, nil
				flushStarted = false
				schedule()
			} else {
				w.dispatchMu.Lock()
				if w.stopping {
					w.dispatchMu.Unlock()
					return
				}
				callbackBusy, flushStarted = true, true
				startCallback(flushBatch, false, flushRetry)
				w.dispatchMu.Unlock()
			}
		}
		requests := w.flushRequests
		if flush != nil {
			requests = nil
		}
		// Give shutdown priority over ready event and timer channels. Pending
		// changes are recovered by the next startup sync.
		select {
		case <-w.stop:
			return
		default:
		}
		select {
		case <-w.stop:
			return

		case request := <-requests:
			flush = request.result
			stopTimer()
			// A ready backend send can lose the select to this request. Include
			// the buffered snapshot, or one waiting unbuffered sender, before
			// taking the sink. Later deliveries must not extend the handoff.
			events := w.backend.Events()
		drainReady:
			for range max(1, len(events)) {
				select {
				case event, ok := <-events:
					if !ok {
						return
					}
					if event.Op != BackendOpUnknown &&
						(event.Path != "" || event.Op&BackendOpFullSync != 0) {
						w.accumulateBackendEvent(event)
					}
				default:
					break drainReady
				}
			}
			take := w.eventSink.TakePending
			flushRetry = request.includeRetry && !w.eventSink.RetryEmpty()
			if flushRetry {
				take = w.eventSink.Take
				retrySplitPending = false
			}
			flushBatch, flushHasBatch = take(w.agentsForRoot)
			if flushHasBatch && !flushRetry && w.livePathHandoffs && callbackBusy {
				live := splitFlushPaths(&flushBatch)
				if len(live.Paths) > 0 {
					flushHasBatch = len(flushBatch.Paths) > 0 || len(flushBatch.Renames) > 0 || len(flushBatch.ReconcileRoots) > 0
					if liveBusy < maxLivePathHandoffs {
						liveBusy++
						startCallback(live, true, false)
					} else {
						done := make(chan error, 1)
						flushDrainDone = done
						w.eventSink.OfferFlush(&FlushWork{Batch: live, Done: done})
					}
				}
			}
			firstPendingAt = time.Time{}
			pendingDelay = w.batchDelay
			immediatePending = false

		case event, ok := <-w.backend.Events():
			if !ok {
				return
			}
			if event.Op == BackendOpUnknown ||
				(event.Path == "" && event.Op&BackendOpFullSync == 0) {
				continue
			}
			if w.eventSink.PendingEmpty() {
				firstPendingAt = time.Now()
				pendingDelay = w.batchDelay
				// A running timer can only be the retained retry's; fresh work
				// keeps the normal delay rather than waiting for that backoff.
				stopTimer()
			}
			w.accumulateBackendEvent(event)
			schedule()

		case <-w.eventSink.wake:
			immediatePending = immediatePending || w.eventSink.immediatePending()
			if w.eventSink.PendingEmpty() {
				continue
			}
			if firstPendingAt.IsZero() {
				firstPendingAt = time.Now()
			}
			pendingDelay = 0
			stopTimer()
			schedule()

		case err, ok := <-w.backend.Errors():
			if !ok {
				return
			}
			log.Printf("watcher error: %v", err)

		case <-intervalChanged:
			// A shorter interval can make a waiting sync due now.
			refreshInterval()
			stopTimer()
			schedule()

		case <-timerC:
			timer = nil
			timerC = nil
			select {
			case <-w.stop:
				return
			default:
			}
			if !dispatch() {
				return
			}

		case err := <-flushDrainDone:
			flushErr = errors.Join(flushErr, err)
			flushDrainDone = nil

		case result := <-callbackDone:
			if result.secondary {
				liveBusy--
			} else {
				callbackBusy = false
				// A release the finished pass did not take must not let the
				// next pass drain paths before they are due.
				w.eventSink.revokeLive()
			}
			if flush != nil {
				flushErr = errors.Join(flushErr, result.err)
			}
			if flushDrainDone != nil {
				if work := w.eventSink.TakeFlush(); work != nil {
					flushDrainDone = nil
					if callbackBusy && liveBusy < maxLivePathHandoffs {
						liveBusy++
						startCallback(work.Batch, true, false)
					} else {
						flushBatch.Paths = append(flushBatch.Paths, work.Batch.Paths...)
						flushHasBatch = true
					}
				}
			}
			if result.err != nil {
				lastDispatch = time.Now()
				consecutiveFailures++
				log.Printf("watcher callback: %v", result.err)
				wasEmpty := w.eventSink.PendingEmpty()
				olderRetryWaiting := !w.eventSink.RetryEmpty()
				deferOnly := IsDeferOnly(result.err)
				if deferOnly {
					// Discovery and root reconciliation completed cleanly; only
					// individual deferred sources remain to retry. Acknowledge
					// lifecycle tokens so native watch recovery can finish and
					// release fallback polling.
					for _, token := range result.batch.lifecycleTokens {
						token.gate.acknowledgeLifecycle(token.generation)
					}
				}
				retryRetained := false
				if retry, ok := RetryBatch(result.err); ok {
					retry.Reasons |= result.batch.Reasons | watchReasonCallbackRetry
					if !deferOnly {
						retry.lifecycleTokens = append(
							[]backendLifecycleToken(nil), result.batch.lifecycleTokens...,
						)
					}
					w.eventSink.RetainRetry(retry)
					retryRetained = true
				} else if result.batch.StartupCatchup {
					retry := WatchBatch{
						Paths: append([]string(nil), result.batch.Paths...),
						ReconcileRoots: append(
							[]string(nil), result.batch.ReconcileRoots...,
						),
						LostEvents:     result.batch.LostEvents,
						Reasons:        result.batch.Reasons | watchReasonCallbackRetry,
						StartupCatchup: true,
					}
					if !deferOnly {
						retry.lifecycleTokens = result.batch.lifecycleTokens
					}
					if result.batch.FullSync || len(result.batch.Renames) > 0 {
						retry.Paths = nil
						retry.ReconcileRoots = nil
						retry.FullSync = true
					}
					w.eventSink.RetainRetry(retry)
					retryRetained = true
				} else {
					var lifecycleTokens []backendLifecycleToken
					if !deferOnly {
						lifecycleTokens = result.batch.lifecycleTokens
					}
					switch {
					case result.batch.FullSync:
						w.eventSink.RetainRetry(WatchBatch{
							FullSync:        true,
							LostEvents:      result.batch.LostEvents,
							Reasons:         result.batch.Reasons | watchReasonCallbackRetry,
							lifecycleTokens: lifecycleTokens,
						})
						retryRetained = true
					case renameBatchNeedsFullRetry(result.batch.Renames):
						// Classification did not report its result, so an ambiguous
						// rename must conservatively retain full reconciliation.
						w.eventSink.RetainRetry(WatchBatch{
							FullSync:        true,
							LostEvents:      result.batch.LostEvents,
							Reasons:         result.batch.Reasons | watchReasonCallbackRetry | watchReasonAmbiguousRename,
							lifecycleTokens: lifecycleTokens,
						})
						retryRetained = true
					case len(result.batch.ReconcileRoots) > 0:
						w.eventSink.RetainRetry(WatchBatch{
							ReconcileRoots:  result.batch.ReconcileRoots,
							LostEvents:      result.batch.LostEvents,
							Reasons:         result.batch.Reasons | watchReasonCallbackRetry,
							lifecycleTokens: lifecycleTokens,
						})
						retryRetained = true
					}
				}
				if !retryRetained && w.eventSink.RetryEmpty() {
					consecutiveFailures = 0
				}
				switch {
				case retryRetained:
					immediatePending = immediatePending ||
						w.eventSink.immediatePending()
					dueAt := time.Now()
					if !immediatePending {
						base := w.minInterval
						if w.liveInterval > 0 {
							base = w.liveInterval
						}
						dueAt = dueAt.Add(watcherRetryDelay(
							max(w.batchDelay, base), consecutiveFailures,
						))
					}
					// A failing fresh batch must not postpone older retained work,
					// or a source that keeps failing would starve it.
					if !olderRetryWaiting || dueAt.Before(retryDueAt) {
						retryDueAt = dueAt
					}
				case wasEmpty && !w.eventSink.PendingEmpty():
					firstPendingAt = time.Now()
					pendingDelay = 0
				}
			} else {
				if result.startedAt.After(lastDispatch) {
					lastDispatch = result.startedAt
				}
				// A fresh batch succeeding says nothing about the retry still waiting.
				if result.retry || w.eventSink.RetryEmpty() {
					consecutiveFailures = 0
				}
				for _, token := range result.batch.lifecycleTokens {
					token.gate.acknowledgeLifecycle(token.generation)
				}
			}
			schedule()
		}
	}
}

func (w *Watcher) accumulateBackendEvent(event BackendEvent) {
	filter, enumerate := w.backend.(createdSubtreePathFilter)
	if !enumerate || event.Op&BackendOpCreate == 0 ||
		event.Op&(BackendOpRemove|BackendOpRename) != 0 ||
		event.ItemType != backendItemDirectory ||
		!filter.shouldEnumerateCreatedSubtree(event.Root, event.Path) {
		w.eventSink.Add(event)
		return
	}
	root := event.Root
	if root == "" {
		root = event.Path
	}
	// Preserve the directory-create event itself for behavior parity with the
	// portable backend. Descendant enumeration supplements that event; it does
	// not replace the path that caused the backend to install new watches.
	w.eventSink.Add(event)
	visits := 0
	visitBudgetExceeded := false
	canceled := false
	err := filepath.WalkDir(event.Path, func(
		path string, entry os.DirEntry, walkErr error,
	) error {
		if w.callbackCtx.Err() != nil {
			canceled = true
			return filepath.SkipAll
		}
		if walkErr != nil {
			return walkErr
		}
		visits++
		if visits > w.maxEntries {
			visitBudgetExceeded = true
			return filepath.SkipAll
		}
		if path == event.Path {
			return nil
		}
		if !filter.includeCreatedSubtreePath(root, path, entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !w.eventSink.AddCreatedSubtreePath(path, root) {
			return filepath.SkipAll
		}
		return nil
	})
	if canceled || w.callbackCtx.Err() != nil {
		return
	}
	if visitBudgetExceeded || err != nil {
		w.eventSink.Add(BackendEvent{
			Path: root, Root: root, Op: BackendOpReconcileRootChange,
		})
	}
}

// RetryBatch returns the work that a callback error asks the watcher to retry.
func RetryBatch(err error) (WatchBatch, bool) {
	retryErr, hasRetryErr := errors.AsType[WatchRetryError](err)
	if !hasRetryErr {
		return WatchBatch{}, false
	}
	retry := retryErr.WatchRetryBatch()
	if retry.FullSync {
		return WatchBatch{
			FullSync: true, LostEvents: retry.LostEvents,
			StartupCatchup: retry.StartupCatchup, Reasons: retry.Reasons,
		}, true
	}
	if len(retry.Paths) == 0 && len(retry.ReconcileRoots) == 0 {
		return WatchBatch{}, false
	}
	return WatchBatch{
		Paths:          append([]string(nil), retry.Paths...),
		ReconcileRoots: append([]string(nil), retry.ReconcileRoots...),
		LostEvents:     retry.LostEvents, StartupCatchup: retry.StartupCatchup,
		Reasons: retry.Reasons, PreparedBy: retry.PreparedBy,
	}, true
}

func retainWatchRetry(pending *pendingWatchBatch, retry WatchBatch) {
	pending.reasons |= retry.Reasons
	prepared := retry.PreparedBy
	if !pending.Empty() && pending.preparedRecovery != prepared {
		prepared = nil
	}
	pending.startupCatchup = pending.startupCatchup || retry.StartupCatchup
	if retry.FullSync {
		pending.retainFullSync()
	} else {
		for _, path := range retry.Paths {
			pending.Add(path)
		}
		for _, root := range retry.ReconcileRoots {
			pending.AddReconcileRoot(root)
		}
	}
	pending.lostEvents = pending.lostEvents || retry.LostEvents
	for _, token := range retry.lifecycleTokens {
		pending.AddLifecycle(token)
	}
	if !pending.fullSync {
		pending.preparedRecovery = prepared
	}
}

const watcherRetryMaxDelay = 2 * time.Minute

func watcherRetryDelay(base time.Duration, failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	if base <= 0 {
		base = time.Millisecond
	}
	delay := base
	for range failures - 1 {
		if delay >= watcherRetryMaxDelay/2 {
			return watcherRetryMaxDelay
		}
		delay *= 2
	}
	return min(delay, watcherRetryMaxDelay)
}

func renameBatchNeedsFullRetry(renames []WatchRename) bool {
	return slices.ContainsFunc(renames, func(rename WatchRename) bool {
		return rename.ItemType != ItemIsFile
	})
}

func watchItemType(itemType backendItemType) WatchItemType {
	switch itemType {
	case backendItemFile:
		return ItemIsFile
	case backendItemDirectory:
		return ItemIsDir
	default:
		return ItemIsUnknown
	}
}

// IsPathBoundary reports whether b ends a path element. "#" separates a
// container file from the session stored inside it.
func IsPathBoundary(b byte) bool {
	return b == byte(filepath.Separator) || b == '#'
}
