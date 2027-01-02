package remotesync

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/codex"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/kit/atomicfile"
)

var (
	ErrDuplicateMirrorLock = errors.New("duplicate mirror lock identity")
	ErrPreparedInUse       = errors.New("prepared remote sources are in use")
	ErrPreparedClosed      = errors.New("prepared remote sources are closing or closed")
)

type rebuildCachePersistError struct{ err error }

func (e *rebuildCachePersistError) Error() string { return e.err.Error() }
func (e *rebuildCachePersistError) Unwrap() error { return e.err }

// HostError attributes a remote preparation failure to its configured host.
// The cause remains available to errors.Is and errors.As callers.
type HostError struct {
	Host      string
	Operation string
	Err       error
}

func (e *HostError) Error() string {
	if e.Operation == "" {
		return fmt.Sprintf("remote host %q: %v", e.Host, e.Err)
	}
	return fmt.Sprintf("remote host %q %s: %v", e.Host, e.Operation, e.Err)
}

func (e *HostError) Unwrap() error { return e.Err }

// PreparedRemoteSyncs owns a deterministically prepared group of remote sources.
// Source ownership stays internal so locks and temporary roots can only be
// released as a group.
type PreparedRemoteSyncs struct {
	mu                    sync.Mutex
	sources               []*PreparedRemote
	unavailableIDPrefixes []string
	closing               bool
	borrows               int
}

// PrepareRemoteSyncs prepares up to four remote hosts concurrently. Persistent
// mirror locks are acquired in canonical path order; results retain that order,
// with legacy temporary sources ordered by host/URL. Callbacks are serialized.
// It copies the input so callers retain their original ordering. When both the
// preparation and its unwind fail, the returned set is nonnil and callers must
// retry Close even though err is also nonnil.
func PrepareRemoteSyncs(
	ctx context.Context, syncs []RemoteSync,
) (*PreparedRemoteSyncs, error) {
	prepared, _, err := prepareRemoteSyncsWithUnavailable(ctx, syncs, false, func(
		ctx context.Context, hs RemoteSync,
	) (*PreparedRemote, error) {
		return hs.Prepare(ctx)
	})
	return prepared, err
}

// PrepareAvailableRemoteSyncs prepares every reachable remote host. Unavailable
// hosts are omitted; other failures retain the all-or-nothing cleanup behavior
// of PrepareRemoteSyncs.
func PrepareAvailableRemoteSyncs(
	ctx context.Context, syncs []RemoteSync,
) (*PreparedRemoteSyncs, error) {
	prepared, _, err := prepareRemoteSyncsWithUnavailable(ctx, syncs, true, func(
		ctx context.Context, hs RemoteSync,
	) (*PreparedRemote, error) {
		return hs.Prepare(ctx)
	})
	return prepared, err
}

func prepareRemoteSyncs(
	ctx context.Context,
	syncs []RemoteSync,
	prepare func(context.Context, RemoteSync) (*PreparedRemote, error),
) (*PreparedRemoteSyncs, error) {
	prepared, _, err := prepareRemoteSyncsWithUnavailable(
		ctx, syncs, false, prepare,
	)
	return prepared, err
}

func prepareRemoteSyncsWithUnavailable(
	ctx context.Context,
	syncs []RemoteSync,
	skipUnavailable bool,
	prepare func(context.Context, RemoteSync) (*PreparedRemote, error),
) (*PreparedRemoteSyncs, []*HostError, error) {
	type orderedSync struct {
		sync    RemoteSync
		sortKey string
		advance func()
	}
	ordered := make([]orderedSync, 0, len(syncs))
	seenLocks := make(map[string]RemoteSync, len(syncs))
	for _, hs := range syncs {
		if hs.DataDir == "" {
			// Legacy sources use isolated temporary roots and never acquire a
			// mirror lock. Give them a stable ordering without resolving a
			// nonexistent lock path (which would create cwd artifacts).
			ordered = append(ordered, orderedSync{
				sync: hs, sortKey: legacySortKey(hs),
			})
			continue
		}
		lockPath, err := canonicalMirrorLockPath(MirrorDir(hs.DataDir, hs.Host))
		if err != nil {
			hs.recordOutcome(ctx, err)
			return nil, nil, &HostError{
				Host: hs.Host, Operation: "resolve mirror lock", Err: err,
			}
		}
		if previous, exists := seenLocks[lockPath]; exists {
			cause := fmt.Errorf(
				"%w: hosts %q and %q use %q",
				ErrDuplicateMirrorLock, previous.Host, hs.Host, lockPath,
			)
			hs.recordOutcome(ctx, cause)
			return nil, nil, &HostError{
				Host: hs.Host, Operation: "resolve mirror lock", Err: cause,
			}
		}
		seenLocks[lockPath] = hs
		ordered = append(ordered, orderedSync{
			sync: hs, sortKey: "mirror\x00" + lockPath,
		})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].sortKey < ordered[j].sortKey
	})

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var callbacks sync.Mutex
	previous := make(chan struct{})
	close(previous)
	for i := range ordered {
		hs := &ordered[i].sync
		if report := hs.Progress; report != nil {
			hs.Progress = func(progress syncpkg.Progress) {
				callbacks.Lock()
				defer callbacks.Unlock()
				report(progress)
			}
		}
		if hs.DataDir == "" {
			continue
		}
		before, acquired := previous, make(chan struct{})
		previous = acquired
		var once sync.Once
		advance := func() {
			// A host that fails before locking must still wait its turn before
			// admitting the next host, unless the whole group is stopping.
			select {
			case <-before:
			case <-workCtx.Done():
			}
			once.Do(func() { close(acquired) })
		}
		ordered[i].advance = advance
		acquire := hs.acquireMirrorLock
		if acquire == nil {
			acquire = AcquireMirrorLock
		}
		hs.acquireMirrorLock = func(ctx context.Context, root string) (*MirrorLockHandle, error) {
			select {
			case <-before:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			lock, err := acquire(ctx, root)
			if err == nil {
				advance()
			}
			return lock, err
		}
	}

	type preparationResult struct {
		source      *PreparedRemote
		err         *HostError
		unavailable bool
	}
	results := make([]preparationResult, len(ordered))
	var failureMu sync.Mutex
	var primary *HostError
	run := func(i int) {
		input := ordered[i]
		if input.advance != nil {
			defer input.advance()
		}
		if workCtx.Err() != nil {
			return
		}
		hs := input.sync
		if hs.Lifecycle != nil && hs.Lifecycle.PrepareStarted != nil {
			callbacks.Lock()
			hs.Lifecycle.PrepareStarted()
			callbacks.Unlock()
		}
		source, err := prepare(workCtx, hs)
		if source != nil {
			source.recordRebuildOutcome = func(cleanupErr error) {
				if cleanup, ok := errors.AsType[*PreparedCleanupError](cleanupErr); ok {
					cleanup.primary = err
				}
				hs.recordOutcome(ctx, cleanupErr)
			}
		}
		result := preparationResult{source: source}
		if err != nil {
			canceled := errors.Is(workCtx.Err(), context.Canceled)
			result.err = &HostError{Host: hs.Host, Operation: "prepare", Err: err}
			result.unavailable = skipUnavailable && source == nil &&
				workCtx.Err() == nil && IsHostUnavailable(err)
			if !result.unavailable {
				failureMu.Lock()
				if primary == nil {
					primary = result.err
					cancel()
				}
				failureMu.Unlock()
			}
			if !canceled || len(cleanupRetriers(err)) > 0 {
				hs.recordOutcome(ctx, err)
			}
		}
		if hs.Lifecycle != nil && hs.Lifecycle.PrepareFinished != nil {
			callbacks.Lock()
			hs.Lifecycle.PrepareFinished(err)
			callbacks.Unlock()
		}
		results[i] = result
	}
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(4, len(ordered)) {
		workers.Go(func() {
			for i := range jobs {
				run(i)
			}
		})
	}
dispatch:
	for i := range ordered {
		// Dispatch in lock order: later jobs must not occupy every worker
		// while waiting for a predecessor that has not started yet.
		select {
		case jobs <- i:
		case <-workCtx.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()

	prepared := &PreparedRemoteSyncs{
		sources: make([]*PreparedRemote, 0, len(ordered)),
	}
	var unavailable []*HostError
	var failure error
	if primary != nil {
		failure = primary
	}
	for i, result := range results {
		if result.source != nil {
			prepared.sources = append(prepared.sources, result.source)
		}
		if result.unavailable {
			hs := ordered[i].sync
			unavailable = append(unavailable, result.err)
			prepared.unavailableIDPrefixes = append(
				prepared.unavailableIDPrefixes, HostIDPrefix(hs.Host),
			)
			hs.reportProgressDetail("Skipped offline remote host " + hs.Host)
			continue
		}
		if result.err == nil || result.err == primary {
			continue
		}
		if ctx.Err() == nil && errors.Is(result.err, context.Canceled) {
			// Sibling cancellation must not turn the original failure into a
			// user cancellation. Spool cleanup can own resources without a
			// PreparedRemote, so retry and retain those owners independently.
			for _, retrier := range cleanupRetriers(result.err) {
				if cleanupErr := retrier.RetryCleanup(); cleanupErr != nil {
					failure = errors.Join(failure, &retainedCleanupError{
						cause:    &HostError{Host: ordered[i].sync.Host, Operation: "cleanup canceled preparation", Err: cleanupErr},
						retriers: []cleanupRetrier{retrier},
					})
				}
			}
			continue
		}
		failure = errors.Join(failure, result.err)
	}
	if ctx.Err() != nil {
		failure = errors.Join(failure, ctx.Err())
	}
	if failure != nil {
		if cleanupErr := prepared.Close(); cleanupErr != nil {
			return prepared, unavailable, errors.Join(failure, cleanupErr)
		}
		return nil, unavailable, failure
	}
	return prepared, unavailable, nil
}

// BorrowRebuildOptions borrows rebuild descriptions and unavailable host
// namespaces while the prepared set retains cleanup ownership. Callers must
// invoke the idempotent release function after the rebuild stops using the
// options. Close refuses to release any source while a borrow remains active.
func (p *PreparedRemoteSyncs) BorrowRebuildOptions(ctx context.Context) (
	options syncpkg.RebuildOptions,
	release func(),
	err error,
) {
	if p == nil {
		return syncpkg.RebuildOptions{}, nil, ErrPreparedClosed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return syncpkg.RebuildOptions{}, nil, ErrPreparedClosed
	}
	options.Contributors = make(
		[]syncpkg.RebuildContributor, 0, len(p.sources),
	)
	options.UnavailableContributorIDPrefixes = slices.Clone(
		p.unavailableIDPrefixes,
	)
	for _, source := range p.sources {
		if source == nil {
			continue
		}
		contributor, err := source.RebuildContributor(ctx)
		if err != nil {
			source.sync.recordOutcome(ctx, err)
			return syncpkg.RebuildOptions{}, nil, &HostError{
				Host: source.sync.Host, Operation: "build rebuild contributor", Err: err,
			}
		}
		options.Contributors = append(options.Contributors, contributor)
	}
	p.borrows++
	var once sync.Once
	release = func() {
		once.Do(func() {
			p.mu.Lock()
			p.borrows--
			p.mu.Unlock()
		})
	}
	return options, release, nil
}

// Close releases prepared sources in reverse order. Successfully closed
// sources are forgotten; failed sources remain owned so cleanup can be retried.
func (p *PreparedRemoteSyncs) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closing = true
	if p.borrows > 0 {
		return ErrPreparedInUse
	}
	var cleanupErr error
	for i := range slices.Backward(p.sources) {
		source := p.sources[i]
		if source == nil {
			continue
		}
		if err := source.Close(); err != nil {
			if source.recordRebuildOutcome != nil {
				source.recordRebuildOutcome(&PreparedCleanupError{cause: err, prepared: source})
			}
			cleanupErr = errors.Join(cleanupErr, &HostError{
				Host: source.sync.Host, Operation: "cleanup prepared source", Err: err,
			})
			continue
		}
		if source.committed {
			source.recordRebuildOutcome(nil)
		}
		p.sources[i] = nil
	}
	return cleanupErr
}

// Commit finalizes each successfully rebuilt persistent source. It is
// idempotent; a failure leaves every uncommitted source owned for retry.
func (p *PreparedRemoteSyncs) Commit() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, source := range p.sources {
		if source == nil {
			continue
		}
		if err := source.Commit(); err != nil {
			source.recordRebuildOutcome(err)
			return &HostError{Host: source.sync.Host, Operation: "commit rebuild", Err: err}
		}
		source.committed = true
		if source.resolveAfterRebuild != nil {
			source.resolveAfterRebuild()
			source.resolveAfterRebuild = nil
		}
	}
	return nil
}

// PreparedRemote is a downloaded remote source ready for active import. A
// persistent mirror remains locked until Close so another process cannot mutate
// files while the importer reads them. Legacy sources own their temporary root.
type PreparedRemote struct {
	sync                      RemoteSync
	targets                   TargetSet
	root                      string
	lock                      *MirrorLockHandle
	cleanupRoot               bool
	closing                   bool
	closed                    bool
	removeRoot                func(string) error
	releaseLock               func(*MirrorLockHandle) error
	legacy                    bool
	mirrorImport              *preparedMirrorImport
	replaceJournal            func(string, MirrorChangeJournal) error
	retireJournal             func(string) error
	replaceRemoteSkippedFiles func(context.Context, string, map[string]int64) error
	applyRemoteSkippedChanges func(context.Context, string, []string, map[string]int64) error
	commitReady               bool
	committed                 bool
	recordRebuildOutcome      func(error)
	resolveAfterRebuild       func()
	originMetadata            *OriginMetadataResponse
	originMetadataCursor      rebuilddb.RemoteOriginMetadataCursor
	originTargetDirs          string
}

type preparedMirrorImport struct {
	journalPath               string
	journal                   MirrorChangeJournal
	mergeStats                JournalMergeStats
	fullReason                FullImportReason
	outcome                   JournalOutcome
	reported                  bool
	deferredFileScopedRefresh bool
	pending                   *PreparedDeltaImport
	checkpoint                mirrorCheckpoint
}

// Prepare resolves the remote targets and prepares either the persistent
// manifest mirror or an isolated legacy archive without importing sessions.
// When preparation and automatic cleanup both fail, it returns a nonnil source
// with the error; callers must retry Close on every nonnil result. If cleanup
// succeeds, preparation failures retain the ordinary (nil, err) shape.
func (hs RemoteSync) Prepare(ctx context.Context) (*PreparedRemote, error) {
	return hs.prepare(ctx, nil)
}

func (hs RemoteSync) prepare(
	ctx context.Context, configure func(*PreparedRemote),
) (result *PreparedRemote, err error) {
	if hs.Source == nil {
		return nil, errors.New("remote sync source is required")
	}
	if reporter, ok := hs.Source.(ProgressReporter); ok {
		reporter.ReportProgress(hs.report)
	}
	hs.reportProgressResolvingTargets()
	targetsStarted := time.Now()
	targets, err := hs.Source.Targets(ctx)
	logRemotePhase(hs.Host, "targets", targetsStarted)
	if err != nil {
		return nil, err
	}
	if err := validateTargetSetPaths(targets); err != nil {
		return nil, err
	}
	logRemoteTargets(hs.Host, targets)
	if len(targets.UnsupportedAgents) > 0 {
		detail := fmt.Sprintf("Skipped %s on %s: not supported by remote sync", strings.Join(targets.UnsupportedAgents, ", "), hs.Host)
		hs.reportProgressDetail(detail)
		log.Print(detail)
	}
	if err := serialize(ctx, func() error { return hs.DB.RecordRemoteMachineOrigin(ctx, hs.Host, targets.InstallationID) }); err != nil {
		return nil, fmt.Errorf("record origin of %s: %w", hs.Host, err)
	}
	prepared := &PreparedRemote{
		sync:                      hs,
		targets:                   targets,
		removeRoot:                os.RemoveAll,
		releaseLock:               func(lock *MirrorLockHandle) error { return lock.Close() },
		replaceJournal:            replaceMirrorChangeJournal,
		retireJournal:             retireMirrorChangeJournal,
		replaceRemoteSkippedFiles: hs.DB.ReplaceRemoteSkippedFiles,
		applyRemoteSkippedChanges: hs.DB.ApplyRemoteSkippedFileChanges,
	}
	if configure != nil {
		configure(prepared)
	}
	defer func() {
		if err != nil {
			if cleanupErr := prepared.Close(); cleanupErr != nil {
				result = prepared
				err = errors.Join(err, cleanupErr)
			}
		}
	}()
	if hs.DataDir == "" {
		prepared.fetchOriginMetadata(ctx)
		prepared.root, err = hs.downloadAndExtract(ctx, targets)
		if err != nil {
			return nil, err
		}
		prepared.cleanupRoot = true
		prepared.legacy = true
		return prepared, nil
	}

	mirrorRoot, err := filepath.Abs(MirrorDir(hs.DataDir, hs.Host))
	if err != nil {
		return nil, fmt.Errorf("make persistent mirror root absolute: %w", err)
	}
	mirrorRoot = filepath.Clean(mirrorRoot)
	acquire := hs.acquireMirrorLock
	if acquire == nil {
		acquire = AcquireMirrorLock
	}
	prepared.lock, err = acquire(ctx, mirrorRoot)
	if err != nil {
		return nil, err
	}
	// Fetch origin metadata under the mirror lock and before reading the
	// manifest so concurrent syncs serialize cursor reads and every snapshot at
	// or before this revision corresponds to transcripts already on the
	// remote's disk when the transfer starts.
	prepared.fetchOriginMetadata(ctx)
	dirScoped, fileScoped := targets.SplitFileScoped()
	hs.reportProgressDetail("Fetching and comparing session manifest from " + hs.Host)
	// The mirror is compared while the manifest streams in. The diff only
	// reads the mirror, and the lock keeps other syncs from changing it.
	_, mirrorStatErr := os.Stat(mirrorRoot)
	bootstrap := errors.Is(mirrorStatErr, os.ErrNotExist)
	diff := newMirrorDiff(mirrorRoot)
	defer func() { err = errors.Join(err, diff.close()) }()
	snapshotTargets := sqliteSnapshotTargets(dirScoped)
	var sqliteEntries []ManifestEntry
	manifestStarted := time.Now()
	supported, err := hs.Source.Manifest(ctx, dirScoped, func(entry ManifestEntry) error {
		if _, ok := snapshotTargets[filepath.Clean(entry.Path)]; ok {
			sqliteEntries = append(sqliteEntries, entry)
		}
		err := diff.add(entry)
		if _, remote := errors.AsType[*manifestOrderError](err); err == nil || remote {
			return err
		}
		return fmt.Errorf("compare with local mirror: %w", err)
	})
	logRemotePhase(hs.Host, "manifest", manifestStarted)
	if err != nil {
		return nil, err
	}
	if !supported {
		hs.reportLegacyFallback()
		prepared.root, err = hs.downloadAndExtract(ctx, targets)
		if err != nil {
			return nil, err
		}
		prepared.cleanupRoot = true
		prepared.legacy = true
		return prepared, nil
	}

	delta, err := diff.finish()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, delta.Close()) }()
	delta.sqliteEntries = sqliteEntries
	prepared.root = mirrorRoot
	prepared.mirrorImport, err = hs.prepareMirror(ctx, splitTargets{
		dirScoped:  dirScoped,
		fileScoped: fileScoped,
	}, delta, bootstrap, mirrorRoot, prepared)
	if err != nil {
		return nil, err
	}
	return prepared, nil
}

// logRemoteTargets records roots advertised by the remote before transfer.
func logRemoteTargets(host string, targets TargetSet) {
	if len(targets.Dirs) == 0 {
		log.Printf("remote sync: host=%s no agent roots advertised", host)
		return
	}
	for _, agent := range slices.Sorted(maps.Keys(targets.Dirs)) {
		log.Printf("remote sync: host=%s agent=%s advertised roots=%q", host, agent, targets.Dirs[agent])
	}
}

// logRemotePhase records how long one preparation phase took for host.
func logRemotePhase(host, phase string, started time.Time) {
	log.Printf("remote sync: host=%s phase=%s duration=%s",
		host, phase, time.Since(started).Round(time.Millisecond))
}

// Root returns the prepared source root.
func (p *PreparedRemote) Root() string { return p.root }

// Targets returns the target set represented by Root.
func (p *PreparedRemote) Targets() TargetSet { return p.targets }

// ImportActive imports the prepared source into the active database.
func (p *PreparedRemote) ImportActive(ctx context.Context) (SyncStats, error) {
	if p == nil || p.closing || p.closed {
		return SyncStats{}, errors.New("prepared remote source is closed")
	}
	if p.mirrorImport == nil {
		if p.legacy {
			stats, err := p.sync.importRoot(ctx, p.targets, p.root, p.originMetadataProvider())
			if err != nil {
				return stats, err
			}
			p.applyActiveOriginMetadata(ctx, &stats, stats.ProcessingComplete())
			return stats, nil
		}
		var stats SyncStats
		p.applyActiveOriginMetadata(ctx, &stats, true)
		return stats, nil
	}
	defer p.finishCheckpoint(ctx)
	stats, err := p.mirrorImport.pending.Execute(ctx)
	p.mirrorImport.outcome = stats.JournalOutcome
	if err != nil || !stats.ProcessingComplete() {
		if err == nil {
			p.applyActiveOriginMetadata(ctx, &stats, false)
		}
		p.reportDeltaImport(stats)
		return stats, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		stats.JournalOutcome = JournalCancelled
		p.mirrorImport.outcome = stats.JournalOutcome
		p.reportDeltaImport(stats)
		return stats, ctxErr
	}
	p.applyActiveOriginMetadata(ctx, &stats, !p.mirrorImport.deferredFileScopedRefresh)
	retireStart := time.Now()
	if err := p.persistAntigravityTitleStates(); err != nil {
		log.Printf("Antigravity title verification: %v", err)
	}
	if err := p.retireJournal(p.mirrorImport.journalPath); err != nil {
		stats.RetirementDuration = time.Since(retireStart)
		stats.JournalOutcome = JournalRetirementFailed
		p.mirrorImport.outcome = stats.JournalOutcome
		p.reportDeltaImport(stats)
		return stats, fmt.Errorf("retire mirror change journal: %w", err)
	}
	stats.RetirementDuration = time.Since(retireStart)
	stats.JournalOutcome = JournalRetired
	p.mirrorImport.outcome = stats.JournalOutcome
	p.reportDeltaImport(stats)
	return stats, nil
}

func (p *PreparedRemote) reportDeltaImport(stats SyncStats) {
	if p.mirrorImport != nil {
		p.mirrorImport.reported = true
	}
	detail := fmt.Sprintf(
		"Synced %d sessions from %s (%d unchanged, %d error-suppressed",
		stats.SessionsSynced, p.sync.Host, stats.Skipped, stats.ErrorSuppressed,
	)
	if stats.Failed > 0 {
		detail += fmt.Sprintf(", %d files skipped", stats.Failed)
	}
	p.sync.reportProgressDetail(detail + ")")
	if stats.JournalOutcome != JournalRetired {
		detail = fmt.Sprintf(
			"Pending import from %s %s", p.sync.Host, stats.JournalOutcome,
		)
		if stats.Failed > 0 {
			detail += fmt.Sprintf(", %d files skipped", stats.Failed)
		}
		p.sync.reportProgressDetail(detail)
	}
	log.Printf(
		"remote sync delta import: host=%s pending_paths=%d pending_new=%d pending_rearmed=%d pending_replayed=%d armed_paths=%d exact_sources=%d fallback_providers=%d fallback_sources=%d files_discovered=%d files_processed=%d prune_exact_scopes=%d prune_provider_scopes=%d prune_host_wide_scope=%t pruned_exact=%d pruned_provider=%d pruned_host_wide=%d sessions_synced=%d sessions_total=%d skipped=%d error_suppressed=%d failed=%d full_reason=%s journal_outcome=%s planning_duration=%s pruning_duration=%s processing_duration=%s cache_persist_duration=%s retirement_duration=%s",
		p.sync.Host, stats.PendingPaths, stats.PendingNew, stats.PendingRearmed,
		stats.PendingReplayed, stats.ArmedPaths, stats.ExactSources,
		stats.FallbackProviders, stats.FallbackSources, stats.FilesDiscovered,
		stats.FilesProcessed, stats.PruneExactScopes, stats.PruneProviderScopes,
		stats.PruneHostWideScope, stats.PrunedExact, stats.PrunedProvider,
		stats.PrunedHostWide, stats.SessionsSynced, stats.SessionsTotal,
		stats.Skipped, stats.ErrorSuppressed, stats.Failed, stats.FullReason,
		stats.JournalOutcome, stats.PlanningDuration.Round(time.Millisecond),
		stats.PruningDuration.Round(time.Millisecond),
		stats.ProcessingDuration.Round(time.Millisecond),
		stats.CachePersistDuration.Round(time.Millisecond),
		stats.RetirementDuration.Round(time.Millisecond),
	)
}

// RebuildContributor converts this prepared source into an atomic rebuild
// contributor. PreparedRemote retains ownership of its root and mirror lock;
// callers must Close it after the rebuild finishes.
func (p *PreparedRemote) RebuildContributor(
	ctx context.Context,
) (syncpkg.RebuildContributor, error) {
	if p == nil || p.closing || p.closed {
		return syncpkg.RebuildContributor{}, errors.New("prepared remote source is closed")
	}
	layout, config, err := newImportInputs(
		p.sync.Host, p.sync.BlockedResultCategories, p.targets, p.root,
	)
	if err != nil {
		return syncpkg.RebuildContributor{}, err
	}
	config.ArchiveContent = p.sync.DB.ArchiveContent()
	config.CompleteSourceMirror = true
	config.OriginMetadata = p.originMetadataProvider()
	persistSkipCache := func(engine *syncpkg.Engine, database *archivedb.DB) error {
		var err error
		if p.mirrorImport != nil {
			err = p.mirrorImport.pending.persistSkipCache(ctx, database, engine)
		} else {
			err = saveEngineSkipCache(ctx, database, engine, layout.paths)
		}
		if err != nil {
			return &rebuildCachePersistError{err: err}
		}
		return nil
	}
	persistRetrySafeSkipCache := func(
		engine *syncpkg.Engine, database *archivedb.DB,
	) error {
		var err error
		if p.mirrorImport != nil {
			err = p.mirrorImport.pending.persistRetrySafeSkipCache(ctx, database, engine)
		} else {
			remoteCache := remoteRetrySafeEngineSkipCache(engine, layout.paths)
			err = database.ReplaceRemoteSkippedFiles(ctx, layout.paths.host, remoteCache)
		}
		if err != nil {
			return &rebuildCachePersistError{err: err}
		}
		return nil
	}
	persistSuccessfulImport := func(
		engine *syncpkg.Engine, database *archivedb.DB,
	) error {
		if err := persistSkipCache(engine, database); err != nil {
			return err
		}
		// A rebuild never records origin identities as received. Copying
		// historical metadata runs after this and can restore an older
		// unresolved snapshot over an identity applied here, so the next
		// sync asks for every identity again and applies it in place.
		if _, err := p.applyOriginMetadata(ctx, database, false); err != nil {
			log.Printf("remote sync (%s): apply origin metadata during rebuild: %v", p.sync.Host, err)
		}
		if p.mirrorImport == nil {
			return nil
		}
		if err := p.mirrorImport.pending.persistImportDataVersion(
			ctx, database,
		); err != nil {
			return &rebuildCachePersistError{err: err}
		}
		p.mirrorImport.pending.antigravityTitleStates = engine.SnapshotAntigravityTitleStates()
		return nil
	}
	forceParse := p.sync.forceParseRequested()
	forceFullParseAfterCache := p.sync.forceFullParseAfterCacheRequested()
	contributor := syncpkg.RebuildContributor{
		Name:                     p.sync.Host,
		Config:                   config,
		MayBeEmpty:               true, // The host answered. A failed listing never gets here.
		ForceParse:               forceParse,
		ForceFullParseAfterCache: forceFullParseAfterCache,
		Progress: func(progress syncpkg.Progress) syncpkg.Progress {
			return transformHostProgress(p.sync.Host, progress)
		},
		AfterSync:    persistSuccessfulImport,
		AfterFailure: persistRetrySafeSkipCache,
	}
	if p.mirrorImport != nil {
		contributor.ForceParse = p.mirrorImport.pending.forceParse
		contributor.ForceFullParseAfterCache = p.mirrorImport.pending.forceFullParse
		contributor.Config.InitialSkipCache = p.mirrorImport.pending.cache
	}
	if p.sync.Lifecycle != nil {
		contributor.Started = p.sync.Lifecycle.RebuildStarted
	}
	contributor.Finished = func(stats syncpkg.SyncStats, err error) {
		outcome := cmp.Or(err, requireCompleteProcessing(stats))
		p.recordRebuildOutcome = func(err error) {
			if cleanup, ok := errors.AsType[*PreparedCleanupError](err); ok {
				cleanup.primary = outcome
			} else {
				outcome = err
			}
			p.sync.recordOutcome(ctx, err)
		}
		if outcome != nil {
			p.recordRebuildOutcome(outcome)
		}
		p.commitReady = err == nil && stats.ProcessingComplete()
		// Copying historical metadata follows the import, so the lookup waits
		// until the rebuilt archive is active.
		if p.commitReady {
			p.resolveAfterRebuild = func() { p.applyDirectoryIdentities(ctx) }
		}
		if p.mirrorImport != nil {
			pendingStats := &p.mirrorImport.pending.Stats
			pendingStats.SessionsSynced = stats.Synced
			pendingStats.SessionsTotal = stats.TotalSessions
			pendingStats.Skipped = stats.Skipped
			pendingStats.Failed = stats.Failed
			if p.commitReady {
				p.mirrorImport.outcome = JournalPendingSwap
				pendingStats.JournalOutcome = JournalPendingSwap
			} else if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				p.mirrorImport.outcome = JournalCancelled
				pendingStats.JournalOutcome = JournalCancelled
			} else {
				if _, ok := errors.AsType[*rebuildCachePersistError](err); ok {
					p.mirrorImport.outcome = JournalCachePersistFailed
					pendingStats.JournalOutcome = JournalCachePersistFailed
				} else if !stats.ProcessingComplete() || err != nil {
					p.mirrorImport.outcome = JournalProcessingFailures
					pendingStats.JournalOutcome = JournalProcessingFailures
				}
			}
		}
		if p.sync.Lifecycle != nil && p.sync.Lifecycle.RebuildFinished != nil {
			p.sync.Lifecycle.RebuildFinished(stats, err)
		}
	}
	return contributor, nil
}

// Commit retires a processed persistent journal after an atomic rebuild swap.
func (p *PreparedRemote) Commit() error {
	if p == nil || p.mirrorImport == nil || p.committed {
		return nil
	}
	if !p.commitReady {
		return errors.New("prepared remote journal is not ready to commit")
	}
	start := time.Now()
	if err := p.persistAntigravityTitleStates(); err != nil {
		log.Printf("Antigravity title verification: %v", err)
	}
	if err := p.retireJournal(p.mirrorImport.journalPath); err != nil {
		p.mirrorImport.pending.Stats.RetirementDuration = time.Since(start)
		p.mirrorImport.outcome = JournalRetirementFailed
		p.mirrorImport.pending.Stats.JournalOutcome = JournalRetirementFailed
		p.reportDeltaImport(p.mirrorImport.pending.Stats)
		return fmt.Errorf("retire mirror change journal after rebuild: %w", err)
	}
	p.committed = true
	p.mirrorImport.outcome = JournalRetired
	p.mirrorImport.pending.Stats.JournalOutcome = JournalRetired
	p.mirrorImport.pending.Stats.RetirementDuration = time.Since(start)
	p.reportDeltaImport(p.mirrorImport.pending.Stats)
	return nil
}

// Close releases the mirror lock and removes an owned legacy root. It is safe
// to call more than once.
func (p *PreparedRemote) Close() error {
	if p == nil || p.closed {
		return nil
	}
	if p.mirrorImport != nil && !p.mirrorImport.reported &&
		p.mirrorImport.outcome.Valid() && p.mirrorImport.outcome != JournalRetired {
		stats := p.mirrorImport.pending.Stats
		stats.JournalOutcome = p.mirrorImport.outcome
		p.reportDeltaImport(stats)
	}
	p.closing = true
	var cleanupErr, lockErr error
	if p.cleanupRoot && p.root != "" {
		if err := p.removeRoot(p.root); err != nil {
			cleanupErr = fmt.Errorf("remove prepared remote root: %w", err)
		} else {
			p.cleanupRoot = false
		}
	}
	if p.lock != nil {
		if err := p.releaseLock(p.lock); err != nil {
			lockErr = err
		} else {
			p.lock = nil
		}
	}
	p.closed = !p.cleanupRoot && p.lock == nil
	return errors.Join(cleanupErr, lockErr)
}

func (hs RemoteSync) reportProgressResolvingTargets() {
	hs.reportProgressDetail("Resolving agent directories on " + hs.Host)
}

func (hs RemoteSync) reportLegacyFallback() {
	hs.reportProgressDetail(fmt.Sprintf(
		"Remote %s does not support incremental sync; downloading full archive",
		hs.Host,
	))
}

// splitTargets carries a target set alongside its SplitFileScoped partition so
// mirror preparation addresses each half without re-deriving it.
type splitTargets struct {
	dirScoped  TargetSet
	fileScoped TargetSet
}

func mergeAgentPaths(
	base map[parser.AgentType][]string,
	extra map[parser.AgentType][]string,
) map[parser.AgentType][]string {
	merged := make(map[parser.AgentType][]string, len(base)+len(extra))
	for agent, paths := range base {
		merged[agent] = append([]string(nil), paths...)
	}
	for agent, paths := range extra {
		for _, path := range paths {
			if !slices.Contains(merged[agent], path) {
				merged[agent] = append(merged[agent], path)
			}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func addTargetDirs(targets TargetSet, dirs map[parser.AgentType][]string) TargetSet {
	targets.Dirs = mergeAgentPaths(targets.Dirs, dirs)
	return targets
}

func mirrorFileScopedPaths(
	mirrorRoot string, targets TargetSet,
) (map[string]struct{}, error) {
	remotePaths := make([]string, 0)
	for _, paths := range targets.Files {
		remotePaths = append(remotePaths, paths...)
	}
	remotePaths = append(remotePaths, targets.AllExtraFiles()...)
	result := make(map[string]struct{}, len(remotePaths))
	for _, remotePath := range remotePaths {
		path, err := mirrorRelativeRemoteChangePath(mirrorRoot, remotePath)
		if err != nil {
			return nil, err
		}
		result[path] = struct{}{}
	}
	return result, nil
}

func mirrorFileScopedRoots(
	mirrorRoot string, dirs map[parser.AgentType][]string,
) ([]string, error) {
	var roots []string
	for _, remoteDirs := range dirs {
		for _, remoteDir := range remoteDirs {
			root, err := safeRemappedRemotePath(mirrorRoot, remoteDir)
			if err != nil {
				return nil, err
			}
			roots = append(roots, root)
		}
	}
	return roots, nil
}

// prepareMirror applies the manifest delta to the persistent mirror.
// bootstrap reports that the mirror did not exist before the manifest
// fetch. The caller holds the mirror lock from before the manifest fetch
// until the prepared source is closed.
func (hs RemoteSync) prepareMirror(
	ctx context.Context,
	targets splitTargets,
	delta MirrorDelta,
	bootstrap bool,
	mirrorRoot string,
	prepared *PreparedRemote,
) (result *preparedMirrorImport, retErr error) {
	fullReason := hs.FullReason
	if hs.Full && fullReason == "" {
		fullReason = FullImportExplicit
	}
	defer func() {
		if retErr == nil {
			return
		}
		hs.reportProgressDetail(fmt.Sprintf(
			"Pending import from %s %s",
			hs.Host, JournalAbortedBeforeProcessing,
		))
		log.Printf(
			"remote sync delta import: host=%s full_reason=%s journal_outcome=%s",
			hs.Host, fullReason, JournalAbortedBeforeProcessing,
		)
	}()
	journalPath := mirrorJournalPath(mirrorRoot)
	journal, err := loadMirrorChangeJournal(journalPath)
	if err != nil {
		if !errors.Is(err, ErrMalformedMirrorJournal) {
			return nil, err
		}
		journal = MirrorChangeJournal{
			Version: mirrorJournalVersion, FullImport: true,
			FullImportReason: FullImportJournalRecovery, InvalidateAll: true,
			ForceFullParseAll: true,
		}
		if replaceErr := prepared.replaceJournal(journalPath, journal); replaceErr != nil {
			return nil, fmt.Errorf("persist mirror journal recovery marker: %w", replaceErr)
		}
	}
	resumeID := journal.ResumeID
	pendingFileScopedDirs := journal.FileScopedDirs
	fileScopedDirs := targets.fileScoped.Dirs
	if pendingFileScopedDirs != nil {
		fileScopedDirs = pendingFileScopedDirs
		prepared.targets = addTargetDirs(prepared.targets, pendingFileScopedDirs)
	}
	fileScopedPaths, err := mirrorFileScopedPaths(mirrorRoot, targets.fileScoped)
	if err != nil {
		return nil, err
	}
	fileScopedRoots, err := mirrorFileScopedRoots(mirrorRoot, fileScopedDirs)
	if err != nil {
		return nil, err
	}
	fileScopedChange := func(relativePath string) (bool, error) {
		if _, exact := fileScopedPaths[relativePath]; exact {
			return true, nil
		}
		localPath, pathErr := safeLocalArchivePath(mirrorRoot, relativePath)
		if pathErr != nil {
			return false, pathErr
		}
		for _, root := range fileScopedRoots {
			if within(root, localPath) {
				return true, nil
			}
		}
		return false, nil
	}
	// A disarmed journal represents a mirror snapshot that is already ready to
	// process. Full journals cannot retain path entries, so their host-wide flag
	// selects replay while the saved provider roots protect and classify the
	// sanitized snapshot if the current target response changed.
	deferFileScopedRefresh := journal.FullImport && !journal.InvalidateAll
	if !deferFileScopedRefresh {
		for _, entry := range journal.Entries {
			fileScoped, classifyErr := fileScopedChange(entry.Path)
			if classifyErr != nil {
				return nil, classifyErr
			}
			if fileScoped && !entry.InvalidateCache {
				deferFileScopedRefresh = true
				break
			}
		}
	}
	// A deferred file-scoped snapshot is processed as it stands, so its
	// files stay in the mirror.
	keepDeletions := func(localPaths []string) ([]string, error) {
		kept := localPaths[:0]
		for _, localPath := range localPaths {
			path, normalizeErr := mirrorRelativeLocalChangePath(
				mirrorRoot, localPath,
			)
			if normalizeErr != nil {
				return nil, normalizeErr
			}
			fileScoped, classifyErr := fileScopedChange(path)
			if classifyErr != nil {
				return nil, classifyErr
			}
			if !fileScoped {
				kept = append(kept, localPath)
			}
		}
		return kept, nil
	}
	// Protected files are dropped before counting, so a snapshot they fill
	// never looks like a change.
	if deferFileScopedRefresh || pendingFileScopedDirs != nil {
		kept, filterErr := filterMirrorList(
			mirrorRoot, "deletions", delta.Deletions, keepDeletions,
		)
		if filterErr != nil {
			return nil, filterErr
		}
		defer func() { retErr = errors.Join(retErr, kept.Close()) }()
		delta.Deletions = kept
	}
	fetchCount, deletionCount := delta.Fetch.Len(), delta.Deletions.Len()
	hs.reportProgressDetail(fmt.Sprintf(
		"Compared session manifest from %s: %d total, %d changed, %d deleted",
		hs.Host, delta.Total, fetchCount, deletionCount,
	))
	// A change too large for the journal's path entries is journaled as a
	// full import and applied in batches read back from the delta lists, so
	// its paths are never all in memory. A list that moved to disk takes the
	// same path, as reading it back whole would undo the move.
	large := delta.Fetch.Spilled() || delta.Deletions.Spilled() ||
		fetchCount+deletionCount > mirrorJournalMaxEntries
	var fetch, deletions []string
	if !large {
		if fetch, err = collectPaths(delta.Fetch); err != nil {
			return nil, err
		}
		if deletions, err = collectPaths(delta.Deletions); err != nil {
			return nil, err
		}
	}
	refreshFileScoped := !targets.fileScoped.IsEmpty() && !deferFileScopedRefresh
	mutatesMirror := deletionCount > 0 || fetchCount > 0 || refreshFileScoped
	observed := make([]string, 0, len(fetch)+len(deletions))
	forceFullParseObserved := make([]string, 0, len(fetch))
	for _, remotePath := range fetch {
		path, normalizeErr := mirrorRelativeRemoteChangePath(mirrorRoot, remotePath)
		if normalizeErr != nil {
			return nil, normalizeErr
		}
		observed = append(observed, path)
		forceFullParseObserved = append(forceFullParseObserved, path)
	}
	pendingFullParse := make(map[string]bool, len(journal.Entries))
	for _, entry := range journal.Entries {
		pendingFullParse[entry.Path] = entry.ForceFullParse
	}
	for _, localPath := range deletions {
		path, normalizeErr := mirrorRelativeLocalChangePath(mirrorRoot, localPath)
		if normalizeErr != nil {
			return nil, normalizeErr
		}
		observed = append(observed, path)
		// A removed file has nothing left to read.
		delete(pendingFullParse, path)
	}
	if refreshFileScoped {
		for path := range fileScopedPaths {
			observed = append(observed, path)
			forceFullParseObserved = append(forceFullParseObserved, path)
		}
	}
	// Only physical changes invalidate committed reads. The extra paths below
	// are candidates for title checks, even when their titles did not change.
	physicalChanges := observed
	// Capture the old index's sessions before replacement or deletion loses
	// their association. Journal transcript paths so replay uses the current
	// provider metadata, including titles from remaining homes.
	for _, indexPath := range delta.codexIndexes {
		codex.EvictCodexSessionIndex(indexPath)
		for uuid := range codex.CodexSessionIndexTitles(indexPath) {
			threadID := hs.Host + "~codex:" + uuid
			// Revert pages (codex:<thread>_<rollout>) carry the thread's title.
			pageIDs, err := hs.DB.CodexRevertPageSessionIDs(ctx, threadID)
			if err != nil {
				return nil, err
			}
			for _, id := range append([]string{threadID}, pageIDs...) {
				storedPath := hs.DB.GetSessionFilePath(ctx, id)
				remotePath, ok := strings.CutPrefix(storedPath, hs.Host+":")
				if !ok {
					continue
				}
				path, err := mirrorRelativeRemoteChangePath(mirrorRoot, remotePath)
				if err != nil {
					return nil, err
				}
				observed = append(observed, path)
				// An index change doesn't save a pending transcript.
				if pendingFullParse[path] {
					forceFullParseObserved = append(forceFullParseObserved, path)
				}
			}
		}
	}
	var mergeStats JournalMergeStats
	if large {
		mergeStats, err = largeChangeStats(journal, delta, mirrorRoot)
		if err != nil {
			return nil, err
		}
		journal = overflowMirrorChanges(journal, true)
	} else {
		journal, mergeStats, err = mergeMirrorChangesWithForce(
			journal, observed, forceFullParseObserved,
		)
		if err != nil {
			return nil, err
		}
	}
	captureCurrentFileScopedDirs := refreshFileScoped ||
		(deferFileScopedRefresh && pendingFileScopedDirs == nil &&
			len(targets.fileScoped.Dirs) > 0)
	if pendingFileScopedDirs != nil || captureCurrentFileScopedDirs {
		fileScopedSnapshot := mergeAgentPaths(nil, pendingFileScopedDirs)
		if captureCurrentFileScopedDirs {
			fileScopedSnapshot = mergeAgentPaths(
				fileScopedSnapshot, targets.fileScoped.Dirs,
			)
		}
		journal, err = attachFileScopedJournalDirs(journal, fileScopedSnapshot)
		if err != nil {
			return nil, err
		}
	}
	currentDataVersion := db.CurrentDataVersion()
	importedDataVersion, err := hs.DB.RemoteImportDataVersion(ctx, hs.Host)
	if err != nil {
		return nil, err
	}
	dataRebuildRequested := hs.forceFullParseAfterCacheRequested()
	scopedProviders := db.ScopedDataVersionProvidersForArchive(
		importedDataVersion, currentDataVersion, hs.DB.ArchiveContent().UsageOnly(),
	)
	if bootstrap || hs.Full || fullReason != "" || journal.FullImport {
		scopedProviders = nil
	}
	dataRebuildPending := importedDataVersion != currentDataVersion ||
		dataRebuildRequested || journal.RequiredDataVersion != 0
	if dataRebuildPending && journal.RequiredDataVersion != currentDataVersion {
		if scopedProviders != nil ||
			bootstrap && !dataRebuildRequested && !journal.FullImport {
			journal.RequiredDataVersion = currentDataVersion
			journal.DataRebuildCacheVersion = 0
		} else {
			journal = requireMirrorDataVersionImport(journal, currentDataVersion)
		}
	}
	if journal.RequiredDataVersion != 0 && fullReason == "" && scopedProviders == nil {
		fullReason = FullImportDataRebuild
		if bootstrap {
			fullReason = FullImportBootstrap
		}
	}
	if fullReason == FullImportExplicit {
		if !journal.FullImport {
			journal = MirrorChangeJournal{
				Version:                 mirrorJournalVersion,
				FullImport:              true,
				FullImportReason:        FullImportExplicit,
				RequiredDataVersion:     journal.RequiredDataVersion,
				DataRebuildCacheVersion: journal.DataRebuildCacheVersion,
				FileScopedDirs:          journal.FileScopedDirs,
			}
		}
		journal.InvalidateAll = true
		journal.ForceFullParseAll = true
	}
	if journal.FullImportReason != "" {
		fullReason = journal.FullImportReason
	} else if fullReason == "" && bootstrap {
		fullReason = FullImportBootstrap
	}
	hasPending := journal.FullImport || journal.RequiredDataVersion != 0 ||
		len(journal.Entries) > 0 || fullReason != "" || hs.Full
	pendingTitles, err := prepared.antigravityTitlesPending()
	if err != nil {
		return nil, err
	}
	if !mutatesMirror && !hasPending && !pendingTitles {
		return nil, nil
	}
	// Revoke the old checkpoint before touching the mirror. If preparation
	// stops halfway through extraction, the next pass cannot trust it.
	if mutatesMirror || bootstrap || hs.Full {
		journal.ResumeID = ""
	}
	if err := prepared.replaceJournal(journalPath, journal); err != nil {
		return nil, fmt.Errorf("persist pending mirror changes: %w", err)
	}
	// Deletions precede extraction so remote file/directory type changes cannot
	// wedge the mirror. File-scoped content is absent from the manifest and is
	// re-populated by its separate full archive below.
	if large {
		if err := hs.applyLargeMirrorChange(
			ctx, targets.dirScoped, delta, mirrorRoot,
		); err != nil {
			return nil, err
		}
	} else {
		if err := ApplyMirrorDeletions(mirrorRoot, deletions); err != nil {
			return nil, err
		}
		if err := RemoveMirrorTypeConflicts(mirrorRoot, fetch); err != nil {
			return nil, err
		}
		// Changed SQLite databases go over sqlite3_rsync (changed pages only);
		// the rest, and any database it could not refresh, use the archive.
		fetch = hs.rsyncSQLiteSnapshots(ctx, targets.dirScoped, fetch, Manifest{Files: delta.sqliteEntries}, mirrorRoot)
		if len(fetch) > 0 {
			full := len(fetch) == delta.Total
			err := hs.downloadIntoMirror(
				ctx, targets.dirScoped, fetch, full, mirrorRoot,
			)
			if err != nil && !full && isRemoteRefusal(err) {
				err = hs.downloadIntoMirror(
					ctx, targets.dirScoped, fetch, true, mirrorRoot,
				)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if refreshFileScoped {
		if err := hs.downloadIntoMirror(
			ctx, targets.fileScoped, nil, true, mirrorRoot,
		); err != nil {
			return nil, err
		}
	}
	if journal.FullImport {
		hs.reportProgressDetail(fmt.Sprintf(
			"Planning import from %s: every session will be re-read", hs.Host,
		))
	} else {
		hs.reportProgressDetail(fmt.Sprintf(
			"Planning import from %s: %d pending paths", hs.Host, len(journal.Entries),
		))
	}
	dataRebuild := journal.RequiredDataVersion != 0
	attemptCacheDataVersion := 0
	if dataRebuild {
		attemptCacheDataVersion = currentDataVersion
	}
	pending, err := (Importer{
		Host: hs.Host, Full: hs.Full, DB: hs.DB,
		completeSourceMirror:      true,
		BlockedResultCategories:   hs.BlockedResultCategories,
		Progress:                  hs.Progress,
		Targets:                   prepared.targets,
		Root:                      mirrorRoot,
		OriginMetadata:            prepared.originMetadataProvider(),
		replaceRemoteSkippedFiles: prepared.replaceRemoteSkippedFiles,
		applyRemoteSkippedChanges: prepared.applyRemoteSkippedChanges,
	}).PreparePending(ctx, DeltaImportRequest{
		Journal: journal, FullReason: fullReason,
		ScopedProviders:          scopedProviders,
		ForceParse:               hs.forceParseRequested(),
		ForceFullParseAfterCache: dataRebuild,
		ResetAttemptCache: dataRebuild &&
			journal.DataRebuildCacheVersion != currentDataVersion,
		AttemptCacheDataVersion: attemptCacheDataVersion,
	})
	if err != nil {
		return nil, err
	}
	checkpoint := pending.startCheckpoint(ctx, resumeID, journal, physicalChanges,
		large || bootstrap || hs.forceParseRequested())
	pending.Stats.PendingNew = mergeStats.New
	pending.Stats.PendingRearmed = mergeStats.Rearmed
	pending.Stats.PendingReplayed = mergeStats.Replayed
	if pending.Stats.FullReason != "" {
		hs.reportProgressDetail(fmt.Sprintf(
			"Planned full import from %s (%s)", hs.Host, pending.Stats.FullReason,
		))
	} else {
		hs.reportProgressDetail(fmt.Sprintf(
			"Planned import from %s: %d exact sources, %d provider fallback",
			hs.Host, pending.Stats.ExactSources, pending.Stats.FallbackProviders,
		))
	}
	if err := prepared.replaceJournal(journalPath, pending.DisarmedJournal); err != nil {
		return nil, fmt.Errorf("persist disarmed mirror changes: %w", err)
	}
	return &preparedMirrorImport{
		journalPath: journalPath, journal: pending.DisarmedJournal,
		mergeStats: mergeStats, fullReason: fullReason,
		outcome:                   JournalAbortedBeforeProcessing,
		deferredFileScopedRefresh: deferFileScopedRefresh,
		pending:                   pending,
		checkpoint:                checkpoint,
	}, nil
}

func (p *PreparedRemote) fetchOriginMetadata(ctx context.Context) {
	if !p.targets.OriginMetadataSupported || p.sync.DB == nil {
		return
	}
	source, ok := p.sync.Source.(OriginMetadataSource)
	if !ok {
		return
	}
	cursor, err := p.sync.DB.LoadRemoteOriginMetadataCursor(ctx, p.sync.Host)
	if err != nil {
		log.Printf("remote sync (%s): read origin metadata cursor: %v", p.sync.Host, err)
		return
	}
	p.originMetadataCursor = cursor
	p.originTargetDirs = originTargetDirsKey(p.targets)
	req := OriginMetadataRequest{
		DatabaseID:    cursor.DatabaseID,
		AfterRevision: cursor.Revision,
	}
	// A directory the remote starts serving can hold sessions its archive
	// indexed long ago. Their identities are older than the cursor, so ask
	// for every identity again whenever the served directories change.
	if p.sync.Full || cursor.TargetDirs != p.originTargetDirs {
		req = OriginMetadataRequest{}
	}
	started := time.Now()
	resp, err := source.OriginMetadata(ctx, req)
	logRemotePhase(p.sync.Host, "origin-metadata", started)
	if err != nil {
		log.Printf("remote sync (%s): fetch origin metadata: %v", p.sync.Host, err)
		return
	}
	if !resp.Available {
		return
	}
	p.originMetadata = &resp
}

func (p *PreparedRemote) originMetadataProvider() sessionwrite.OriginMetadataProvider {
	if p == nil || p.originMetadata == nil || !p.originMetadata.Available {
		return nil
	}
	return newOriginMetadataLookup(p.originMetadata.Sessions)
}

// applyActiveOriginMetadata applies origin identities to the active archive
// and marks stats changed when a session's project details changed, so an
// otherwise idle pull still queues a replica push. A failure is logged: the
// transcripts it follows are already committed.
func (p *PreparedRemote) applyActiveOriginMetadata(
	ctx context.Context, stats *SyncStats, advanceCursor bool,
) {
	updated, err := p.applyOriginMetadata(ctx, p.sync.DB, advanceCursor)
	if err != nil {
		log.Printf("remote sync (%s): apply origin metadata: %v", p.sync.Host, err)
	}
	if p.applyDirectoryIdentities(ctx) || updated > 0 {
		stats.ArchiveChanged = true
	}
}

// applyOriginMetadata returns how many sessions' project details changed.
func (p *PreparedRemote) applyOriginMetadata(
	ctx context.Context,
	database *archivedb.DB,
	advanceCursor bool,
) (int, error) {
	if p == nil || p.originMetadata == nil || !p.originMetadata.Available || database == nil {
		return 0, nil
	}
	resp := *p.originMetadata
	cursorUnchanged := resp.DatabaseID != "" &&
		resp.DatabaseID == p.originMetadataCursor.DatabaseID &&
		resp.Revision == p.originMetadataCursor.Revision &&
		p.originTargetDirs == p.originMetadataCursor.TargetDirs
	if database == p.sync.DB && len(resp.Sessions) == 0 && (cursorUnchanged || !advanceCursor) {
		return 0, nil
	}
	return database.ApplyRemoteOriginMetadata(ctx, p.sync.Host, rebuilddb.RemoteOriginMetadataSnapshot{
		Available:  resp.Available,
		DatabaseID: resp.DatabaseID,
		Revision:   resp.Revision,
		Full:       resp.Full,
		Sessions:   resp.Sessions,
		TargetDirs: p.originTargetDirs,
	}, advanceCursor)
}

// originTargetDirsKey identifies the set of directories a remote serves.
func originTargetDirsKey(targets TargetSet) string {
	var dirs []string
	for agent, agentDirs := range targets.Dirs {
		for _, dir := range agentDirs {
			dirs = append(dirs, string(agent)+"\x00"+dir)
		}
	}
	slices.Sort(dirs)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(dirs), "\x01")))
	return hex.EncodeToString(sum[:8])
}

// antigravityTitleVerificationVersion 2 added annotations/ state, so a
// version 1 record forces one title read that backfills annotation titles.
const antigravityTitleVerificationVersion = 2

type antigravityTitleVerification struct {
	Version int                                          `json:"version"`
	States  map[string]antigravity.AntigravityTitleState `json:"states"`
}

func loadAntigravityTitleVerification(root string) antigravityTitleVerification {
	data, err := os.ReadFile(mirrorAntigravityTitlesPath(root))
	if err != nil {
		return antigravityTitleVerification{}
	}
	var applied antigravityTitleVerification
	if json.Unmarshal(data, &applied) != nil || applied.Version != antigravityTitleVerificationVersion {
		return antigravityTitleVerification{}
	}
	return applied
}

func (p *PreparedRemote) hasAntigravityTitleTargets() bool {
	return len(p.targets.Dirs[parser.AgentAntigravity]) > 0 ||
		len(p.targets.Dirs[parser.AgentAntigravityCLI]) > 0
}

func (p *PreparedRemote) antigravityTitlesPending() (bool, error) {
	if !p.hasAntigravityTitleTargets() || p.sync.DB.ArchiveContent().UsageOnly() {
		return false, nil
	}
	current := make(map[string]antigravity.AntigravityTitleState)
	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		for _, remoteRoot := range p.targets.Dirs[agent] {
			root, err := safeRemappedRemotePath(p.root, remoteRoot)
			if err != nil {
				return false, err
			}
			expand := antigravity.ExpandAntigravityRoot
			if agent == parser.AgentAntigravityCLI {
				expand = antigravity.ExpandAntigravityCLIRoot
			}
			roots, err := expand(root)
			if err != nil {
				return false, err
			}
			for _, leaf := range roots {
				store := filepath.Join(leaf, parser.AntigravitySummariesDBName)
				var state antigravity.AntigravityTitleState
				if summary, ok := parser.StatSQLiteContainerState(store); ok {
					state.Summary = summary
				}
				state.Annotations = antigravity.StatAntigravityAnnotationsState(leaf)
				if state != (antigravity.AntigravityTitleState{}) {
					current[store] = state
				}
			}
		}
	}
	applied := loadAntigravityTitleVerification(p.root)
	if applied.Version != antigravityTitleVerificationVersion {
		return true, nil
	}
	return !maps.Equal(current, applied.States), nil
}

func (p *PreparedRemote) persistAntigravityTitleStates() error {
	if !p.hasAntigravityTitleTargets() || p.sync.DB.ArchiveContent().UsageOnly() {
		return nil
	}
	if data, err := os.ReadFile(mirrorAntigravityTitlesPath(p.root)); err == nil {
		var applied struct {
			Version int `json:"version"`
		}
		if json.Unmarshal(data, &applied) == nil && applied.Version > antigravityTitleVerificationVersion {
			return nil
		}
	}
	data, err := json.Marshal(antigravityTitleVerification{Version: antigravityTitleVerificationVersion, States: p.mirrorImport.pending.antigravityTitleStates})
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFile(mirrorAntigravityTitlesPath(p.root), data, atomicfile.WithPrivate()); err != nil {
		return fmt.Errorf("persist applied Antigravity title states: %w", err)
	}
	return nil
}

func requireMirrorDataVersionImport(
	journal MirrorChangeJournal, version int,
) MirrorChangeJournal {
	return MirrorChangeJournal{
		Version:             mirrorJournalVersion,
		FullImport:          true,
		FullImportReason:    journal.FullImportReason,
		InvalidateAll:       true,
		ForceFullParseAll:   true,
		RequiredDataVersion: version,
		FileScopedDirs:      journal.FileScopedDirs,
	}
}

func legacySortKey(hs RemoteSync) string {
	key := "legacy\x00" + hs.Host
	if source, ok := hs.Source.(HTTPSource); ok {
		key += "\x00" + source.URL
	}
	return key
}
