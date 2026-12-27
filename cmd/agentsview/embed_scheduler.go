// ABOUTME: after-sync embedding scheduler and the daemon's vector subsystem
// ABOUTME: wiring — index open, encoder/Manager construction, searcher adapter.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	stdsync "sync"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedmodel"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/vector"
)

// vectorsWriteLockRetryInterval and vectorsWriteLockRetryTimeout bound how
// long setupVectorServing waits for vectors.write.lock before giving up and
// disabling vector serving for this daemon run. Package vars so tests can
// shrink them.
var (
	vectorsWriteLockRetryInterval = 200 * time.Millisecond
	vectorsWriteLockRetryTimeout  = 5 * time.Second
)

// acquireVectorsWriteLockWithRetry tries to acquire vectors.write.lock,
// retrying briefly if another process (typically a long-running direct
// `embeddings build`) currently holds it. It returns ok=false, err=nil — not
// an error — once the retry window elapses with the lock still held, so
// setupVectorServing can degrade (disable vector serving for this run)
// rather than fail daemon startup: a long direct build must never block the
// daemon from booting.
func acquireVectorsWriteLockWithRetry(
	ctx context.Context, dataDir string,
) (*writeOwnerLock, bool, error) {
	deadline := time.Now().Add(vectorsWriteLockRetryTimeout)
	lock, err := backoff.Retry(ctx, func() (*writeOwnerLock, error) {
		lock, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
		if err == nil {
			return lock, nil
		}
		if _, ok := errors.AsType[writeOwnerLockHeldError](err); !ok {
			return nil, backoff.Permanent(err)
		}
		if !time.Now().Before(deadline) {
			return nil, backoff.Permanent(err)
		}
		return nil, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(vectorsWriteLockRetryInterval)),
		backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err == nil {
		return lock, true, nil
	}
	retryErr := backoff.AsRetryError(err)
	if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
		if _, ok := errors.AsType[writeOwnerLockHeldError](retryErr.LastErr); !ok {
			return nil, false, retryErr.LastErr
		}
	}
	return nil, false, nil
}

// embedDebounceInterval bounds the wait from the first sync-completion signal.
var embedDebounceInterval = 30 * time.Second

// embedBuildErrorRetryLimit bounds retries for one scheduled work item. A
// fresh notification, backstop tick, or daemon restart gets a fresh attempt;
// repeated errors release the idle lease so a permanent provider or
// configuration failure cannot keep a detached daemon alive indefinitely.
const embedBuildErrorRetryLimit = 1

// embedManager is the subset of *vector.Manager the scheduler needs,
// letting tests substitute a fake that records TryBuild calls instead of
// driving a real build.
type embedManager interface {
	TryBuild(ctx context.Context, req vector.BuildRequest) (bool, error)
	BuildState() (done <-chan struct{}, paused bool)
}

// embedScheduler debounces sync-completion signals into background
// embedding builds: a burst of Notify calls collapses into one TryBuild
// after debounce has elapsed from the first signal, and a backstop ticker
// periodically forces a full mirror reconciliation regardless of sync
// activity.
type embedScheduler struct {
	mgr      embedManager
	debounce time.Duration
	backstop time.Duration
	// idle keeps queued debounce work and active builds alive in detached
	// daemon mode. Nil is a no-op tracker for foreground mode.
	idle *server.IdleTracker
	// includeAutomated is the configured [vector].include_automated scope,
	// carried into every scheduler-driven BuildRequest so scheduled builds
	// stay config-authoritative rather than drifting from a CLI-only
	// override (see EmbeddingsBuildOptions.IncludeAutomatedSet).
	includeAutomated    bool
	onBattery           func() bool
	batteryDeferredPath string

	dirty chan func()
	// dirtyMu keeps a notification's build state and queued lease together.
	dirtyMu     stdsync.Mutex
	duringBuild bool
	stop        chan struct{}
	done        chan struct{}
}

// newEmbedScheduler builds a scheduler over mgr. backstop <= 0 disables the
// periodic backstop ticker entirely, leaving only the after-sync debounce
// path. includeAutomated is the configured [vector].include_automated scope
// applied to every build this scheduler triggers.
func newEmbedScheduler(
	mgr embedManager, debounce, backstop time.Duration, includeAutomated bool,
	idle *server.IdleTracker,
) *embedScheduler {
	return &embedScheduler{
		mgr:              mgr,
		debounce:         debounce,
		backstop:         backstop,
		idle:             idle,
		includeAutomated: includeAutomated,
		dirty:            make(chan func(), 1),
		stop:             make(chan struct{}),
		done:             make(chan struct{}),
	}
}

// Notify signals that new data may need embedding. It never blocks: dirty
// has capacity 1, so a burst of calls while Run is busy (or not yet
// started) coalesces into a single pending signal. The queued signal carries
// an idle work lease so a startup build cannot be reaped during its debounce.
func (s *embedScheduler) Notify() {
	release, ok := s.idle.BeginWork()
	if !ok {
		return
	}
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	done, _ := s.mgr.BuildState()
	s.duringBuild = s.duringBuild || done != nil
	select {
	case s.dirty <- release:
	default:
		release()
	}
}

// Stop signals Run to exit and blocks until it has, so a caller that
// closes the underlying Index right after Stop can never race a build
// still in flight.
func (s *embedScheduler) Stop() {
	close(s.stop)
	<-s.done
}

// Run is the scheduler's goroutine body: it debounces Notify signals into
// TryBuild calls and, independently, fires a Backstop TryBuild on every
// backstop tick. It returns when ctx is done or Stop is called.
func (s *embedScheduler) Run(ctx context.Context) {
	var backstopC <-chan time.Time
	if s.backstop > 0 {
		ticker := time.NewTicker(s.backstop)
		defer ticker.Stop()
		backstopC = ticker.C
	}
	s.run(ctx, backstopC)
}

func (s *embedScheduler) run(
	ctx context.Context, backstopC <-chan time.Time,
) {
	defer close(s.done)

	debounceTimer := time.NewTimer(s.debounce)
	stopTimer(debounceTimer)
	defer debounceTimer.Stop()

	// pendingBackstop remembers a backstop tick that collided with another
	// build or failed transiently. Without it, that reconciliation pass would
	// be silently deferred until the next backstop tick (24h by default)
	// instead of retrying on the debounce interval. It is read and written only
	// from this single goroutine, so it needs no synchronization of its own.
	// A battery marker left by an earlier daemon does not record whether the
	// deferred work was a backstop, so its replay is a full reconciliation.
	_, markerErr := os.Stat(s.batteryDeferredPath)
	pendingBackstop := s.batteryDeferredPath != "" && markerErr == nil
	if pendingBackstop {
		s.Notify()
	}
	var pendingRelease func()
	var buildErrorRetries int
	var armed bool
	var waitC <-chan struct{}
	arm := func(delay time.Duration) {
		armed = true
		resetTimer(debounceTimer, delay)
	}
	retryCollision := func() {
		var paused bool
		waitC, paused = s.mgr.BuildState()
		if waitC == nil {
			if paused {
				arm(s.debounce)
			} else {
				arm(0)
			}
		}
	}
	followUp := func() {
		stopTimer(debounceTimer)
		armed = false
		waitC = nil
		s.dirtyMu.Lock()
		defer s.dirtyMu.Unlock()
		s.duringBuild = false
		select {
		case release := <-s.dirty:
			pendingRelease = release
			arm(0)
		default:
		}
	}
	defer func() {
		if pendingRelease != nil {
			pendingRelease()
		}
		s.dirtyMu.Lock()
		defer s.dirtyMu.Unlock()
		close(s.dirty)
		for release := range s.dirty {
			release()
		}
		s.dirty = nil // Late notifications release their lease in Notify.
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case release := <-s.dirty:
			if pendingRelease == nil {
				pendingRelease = release
			} else {
				// One pending lease already spans the debounce. The new
				// lease closed the handoff gap while Notify queued this
				// signal, but retaining both would over-count the same
				// coalesced work.
				release()
			}
			s.dirtyMu.Lock()
			duringBuild := s.duringBuild
			s.duringBuild = false
			s.dirtyMu.Unlock()
			if duringBuild && waitC == nil {
				retryCollision()
			} else if !armed && waitC == nil {
				arm(s.debounce)
			}
		case <-waitC:
			waitC = nil
			arm(0)
		case <-debounceTimer.C:
			armed = false
			if s.onBattery != nil && s.onBattery() {
				if pendingRelease != nil {
					s.setBatteryDeferred(true)
					pendingRelease()
					pendingRelease = nil
				}
				resetTimer(debounceTimer, batteryRecheckInterval)
				continue
			}
			if pendingRelease == nil {
				var ok bool
				pendingRelease, ok = s.idle.BeginWork()
				if !ok {
					continue
				}
			}
			req := vector.BuildRequest{Backstop: pendingBackstop, IncludeAutomated: s.includeAutomated}
			started, err := s.mgr.TryBuild(ctx, req)
			if err != nil {
				log.Printf("embed scheduler: build failed: %v", err)
				if buildErrorRetries >= embedBuildErrorRetryLimit {
					log.Printf("embed scheduler: retry limit reached; deferring until next backstop or new work")
					if pendingRelease != nil {
						pendingRelease()
						pendingRelease = nil
					}
					// A failed full reconciliation remains owed. End this bounded
					// lifecycle and release its lease; a later periodic tick or
					// fresh notification can begin another lifecycle.
					buildErrorRetries = 0
					continue
				}
				buildErrorRetries++
				arm(s.debounce)
				continue
			}
			if !started {
				// A collision leaves the scheduled work pending. Keep its
				// idle lease and retry without requiring another external
				// notification.
				retryCollision()
				continue
			}
			s.setBatteryDeferred(false)
			if pendingRelease != nil {
				pendingRelease()
				pendingRelease = nil
			}
			pendingBackstop = false
			buildErrorRetries = 0
			followUp()
		case <-backstopC:
			if buildErrorRetries > 0 {
				// A failed work item already owns the retained lease and
				// retry timer. Fold the periodic reconciliation into it
				// without restarting its bounded retry; otherwise a backstop
				// interval shorter than debounce can postpone exhaustion
				// forever. Healthy pending work may still be satisfied by a
				// backstop before its ordinary debounce expires.
				pendingBackstop = true
				continue
			}
			if s.onBattery != nil && s.onBattery() {
				s.setBatteryDeferred(true)
				if pendingRelease != nil {
					pendingRelease()
					pendingRelease = nil
				}
				pendingBackstop = true
				armed = false
				resetTimer(debounceTimer, batteryRecheckInterval)
				continue
			}
			// With no error retry pending, a periodic reconciliation gets a
			// fresh attempt and bounded retry lifecycle.
			buildErrorRetries = 0
			release, ok := s.idle.BeginWork()
			if !ok {
				continue
			}
			started, err := s.mgr.TryBuild(ctx,
				vector.BuildRequest{Backstop: true, IncludeAutomated: s.includeAutomated})
			if err != nil {
				log.Printf("embed scheduler: backstop build failed: %v", err)
				buildErrorRetries++
			}
			if !started || err != nil {
				pendingBackstop = true
				if pendingRelease == nil {
					// Retain the backstop's work lease across the retry
					// interval so a detached daemon cannot idle out.
					pendingRelease = release
				} else {
					release()
				}
				if err != nil {
					arm(s.debounce)
				} else {
					retryCollision()
				}
				continue
			}

			s.setBatteryDeferred(false)
			release()
			pendingBackstop = false
			if pendingRelease != nil {
				// This successful full reconciliation also satisfies work
				// that was already pending before the backstop began. A
				// Notify queued during the build carries its own lease and
				// will re-arm the timer when the loop receives it.
				pendingRelease()
				pendingRelease = nil
			}
			followUp()
		}
	}
}

// setBatteryDeferred carries paused message work across a daemon exit.
func (s *embedScheduler) setBatteryDeferred(deferred bool) {
	if s.batteryDeferredPath == "" {
		return
	}
	var err error
	if deferred {
		err = os.WriteFile(s.batteryDeferredPath, nil, 0o600)
	} else {
		err = os.Remove(s.batteryDeferredPath)
	}
	if err != nil && (deferred || !errors.Is(err, os.ErrNotExist)) {
		log.Printf("embed scheduler: recording battery-deferred work: %v", err)
	}
}

// stopTimer stops t, draining an already-fired-but-unread channel value so
// a following Reset starts from a clean state.
func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

// resetTimer rearms t for d. Go 1.23 and later guarantee that Reset prevents a
// subsequent receive from observing a stale value from the prior settings.
func resetTimer(t *time.Timer, d time.Duration) {
	t.Reset(d)
}

// wrapEmbeddingSyncEmitter connects successful sync and resync events to both
// embedding stores. Recall refreshes cannot depend on extraction being enabled:
// a resync can journal removed Recall entries while copying the durable corpus.
func wrapEmbeddingSyncEmitter(primary sync.Emitter, notify func(bool)) sync.Emitter {
	return sync.NotifyTeeEmitter{Primary: primary, Notify: func() { notify(false); notify(true) }}
}

// searcherAdapter implements db.VectorSearcher over a vector.Index,
// translating its error taxonomy into db.ErrSemanticUnavailable-wrapped
// errors and enforcing the config-drift staleness gate before every query.
type searcherAdapter struct {
	done  <-chan struct{}
	ix    *vector.Index
	enc   kitvec.EncodeFunc
	space embedmodel.Descriptor
}

type recallSearcherAdapter struct {
	done     <-chan struct{}
	ix       *vector.Index
	enc      kitvec.EncodeFunc
	database *db.DB
	cfg      config.Config
}

// A request can retain its searcher across Turn off, including while it
// waits for a query embedding. Report the retired index as unavailable.
func (a searcherAdapter) translateError(err error) error {
	select {
	case <-a.done:
		return db.ErrSemanticUnavailable
	default:
		return translateSearchError(err)
	}
}

func (a recallSearcherAdapter) translateError(err error) error {
	select {
	case <-a.done:
		return db.ErrSemanticUnavailable
	default:
		return translateRecallSearchError(err)
	}
}

// corpusIdentity returns the recall corpus snapshot the configured index must
// serve and the descriptor that recognizes its generation.
func (a recallSearcherAdapter) corpusIdentity(
	ctx context.Context,
) (db.RecallVectorSnapshot, embedmodel.Descriptor, error) {
	extractionFingerprint, err := recallCorpusFingerprint(ctx, a.database)
	if err != nil {
		return db.RecallVectorSnapshot{}, embedmodel.Descriptor{}, err
	}
	revision, err := a.database.RecallCorpusRevision(ctx)
	if err != nil {
		return db.RecallVectorSnapshot{}, embedmodel.Descriptor{}, err
	}
	gen := recallVectorGeneration(a.cfg.Vector.Embeddings, extractionFingerprint)
	return db.RecallVectorSnapshot{
		GenerationFingerprint: gen.Fingerprint(),
		CorpusRevision:        revision,
	}, vectorSpace(a.cfg.Vector.Embeddings, gen), nil
}

func (a recallSearcherAdapter) SearchRecall(
	ctx context.Context, query string, limit int,
) ([]db.RecallVectorHit, bool, db.RecallVectorSnapshot, error) {
	identity, space, err := a.corpusIdentity(ctx)
	if err != nil {
		return nil, false, db.RecallVectorSnapshot{}, fmt.Errorf("%w: %w", db.ErrSemanticUnavailable, err)
	}
	stale, err := a.ix.StaleActiveWithin(ctx, space, identity.CorpusRevision, a.revisionFresh)
	if err != nil {
		return nil, false, db.RecallVectorSnapshot{}, a.translateError(err)
	}
	if stale {
		return nil, false, db.RecallVectorSnapshot{}, staleIndexError(ctx, a.ix, space, a.translateError,
			"recall index is stale: if it isn't rebuilding automatically, run 'agentsview index embeddings build --store recall'")
	}
	hits, exhausted, err := a.ix.SearchPage(ctx, a.enc, query, limit)
	if err != nil {
		return nil, false, db.RecallVectorSnapshot{}, a.translateError(err)
	}
	if err := a.ValidateRecallSnapshot(ctx, identity); err != nil {
		return nil, false, db.RecallVectorSnapshot{}, err
	}
	out := make([]db.RecallVectorHit, len(hits))
	for i, hit := range hits {
		out[i] = db.RecallVectorHit{EntryID: hit.SessionID, Score: hit.Score}
	}
	return out, exhausted, identity, nil
}

func (a recallSearcherAdapter) ValidateRecallSnapshot(
	ctx context.Context, identity db.RecallVectorSnapshot,
) error {
	currentIdentity, space, err := a.corpusIdentity(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", db.ErrSemanticUnavailable, err)
	}
	// The corpus may move during a search; the index only has to be within
	// the lag bound of the corpus as it is now.
	stale, err := a.ix.StaleActiveWithin(ctx, space, currentIdentity.CorpusRevision, a.revisionFresh)
	if err != nil {
		return a.translateError(err)
	}
	if currentIdentity.GenerationFingerprint != identity.GenerationFingerprint ||
		(stale && currentIdentity != identity) {
		return fmt.Errorf(
			"%w: recall corpus changed during search; retry after the recall index refreshes",
			db.ErrSemanticUnavailable,
		)
	}
	if stale {
		return fmt.Errorf(
			"%w: recall index changed during search; retry the query",
			db.ErrSemanticUnavailable,
		)
	}
	return nil
}

// revisionFresh reports whether a Recall index completed at corpus revision
// completed may answer for a corpus at want: always when they match, and,
// with [vector] recall_max_revision_lag above 0, when the index trails by at
// most that many revisions. Revisions that are not counters, such as legacy
// timestamp watermarks, must still match exactly.
func (a recallSearcherAdapter) revisionFresh(completed, want string) bool {
	if completed == want {
		return true
	}
	maxLag := a.cfg.Vector.RecallMaxRevisionLag
	if maxLag <= 0 {
		return false
	}
	lag, ok := db.RecallCorpusRevisionLag(completed, want)
	return ok && lag >= 0 && lag <= int64(maxLag)
}

func (a recallSearcherAdapter) MaxRecallSearchCandidates() int {
	return a.ix.MaxSearchCandidates()
}

// newSearcherAdapter builds a searcherAdapter for the configured embedding
// space.
func newSearcherAdapter(ix *vector.Index, enc kitvec.EncodeFunc, space embedmodel.Descriptor) searcherAdapter {
	return searcherAdapter{ix: ix, enc: enc, space: space}
}

// SemanticReadiness inspects generation metadata without encoding a query.
func (a searcherAdapter) SemanticReadiness(
	ctx context.Context,
) (db.SemanticReadiness, error) {
	generations, err := a.ix.Generations(ctx)
	if err != nil {
		return db.SemanticReadiness{}, a.translateError(err)
	}
	for _, generation := range generations {
		if generation.State != "active" {
			continue
		}
		out := db.SemanticReadiness{
			State:      "ready",
			Generation: generation.Fingerprint,
			Embedded:   generation.Embedded,
			Missing:    generation.Missing,
		}
		matches, err := a.space.Matches(generation.Fingerprint)
		if err != nil {
			return db.SemanticReadiness{}, err
		}
		if !matches {
			out.State = "unavailable"
			out.Reason = "configuration_mismatch"
			return out, nil
		}
		if generation.Missing > 0 {
			out.State = "partial"
			out.Reason = "index_incomplete"
		}
		return out, nil
	}
	return db.SemanticReadiness{
		State: "unavailable", Reason: "no_active_generation",
	}, nil
}

// PrepareSemanticSearch implements db.VectorSearcher and embeds query once
// per request. A stale active generation (the configured model/dimension no
// longer matches what was last built) is a hard error checked before
// querying at all, rather than silently searching the mismatched old
// generation.
func (a searcherAdapter) PrepareSemanticSearch(
	ctx context.Context, query string,
) (db.VectorSearchPage, int, error) {
	return a.prepareSemanticSearch(ctx, query, false)
}

func (a searcherAdapter) PrepareProjectConceptSearch(ctx context.Context, query string) (db.VectorSearchPage, int, error) {
	return a.prepareSemanticSearch(ctx, query, true)
}

func (a searcherAdapter) prepareSemanticSearch(ctx context.Context, query string, keepWindow bool) (db.VectorSearchPage, int, error) {
	stale, err := a.ix.StaleActive(ctx, a.space, "")
	if err != nil {
		// StaleActive shares Search's error taxonomy (notably
		// vector.ErrMirrorVersionMismatch from a version-mismatched
		// read-only vectors.db), so it is translated the same way;
		// errors outside the taxonomy pass through with this context.
		return nil, 0, a.translateError(
			fmt.Errorf("checking embedding index staleness: %w", err))
	}
	if stale {
		return nil, 0, staleIndexError(ctx, a.ix, a.space, a.translateError,
			"index is stale (embedding config changed): if it isn't rebuilding automatically, run 'agentsview index embeddings build'")
	}

	search, err := a.ix.PrepareSearch(ctx, a.enc, query, keepWindow)
	if err != nil {
		return nil, 0, a.translateError(err)
	}
	return func(ctx context.Context, limit int) ([]db.VectorHit, bool, error) {
		hits, exhausted, err := search(ctx, limit)
		if err != nil {
			return nil, false, a.translateError(err)
		}
		out := make([]db.VectorHit, len(hits))
		for i, h := range hits {
			out[i] = db.VectorHit{
				SessionID:    h.SessionID,
				Ordinal:      h.Ordinal,
				OrdinalStart: h.OrdinalStart,
				OrdinalEnd:   h.OrdinalEnd,
				Subordinate:  h.Subordinate,
				Score:        h.Score,
				Snippet:      h.Snippet,
			}
		}
		return out, exhausted, nil
	}, a.ix.MaxSearchCandidates(), nil
}

// ResolveMessageUnits implements db.VectorSearcher by delegating to the
// index's resolver, translating its error taxonomy (notably
// vector.ErrMirrorVersionMismatch from a version-mismatched read-only
// vectors.db) the same way PrepareSemanticSearch does. It needs no staleness
// gate of its own: the hybrid path always calls PrepareSemanticSearch, which
// enforces the gate, before resolving FTS hits.
func (a searcherAdapter) ResolveMessageUnits(
	ctx context.Context, refs []db.MessageRef,
) ([]db.UnitRef, error) {
	units, err := a.ix.ResolveMessageUnits(ctx, refs)
	if err != nil {
		return nil, a.translateError(err)
	}
	return units, nil
}

// translateSearchError maps vector.Index.Search's error taxonomy to
// server-facing sentinels. ErrNoActiveGeneration and BuildingError both
// mean nothing is queryable yet, so they map to db.ErrSemanticUnavailable
// with a reason that distinguishes an unbuilt index from a disabled one.
// ErrMirrorVersionMismatch (a read-only vectors.db written by an
// incompatible mirror schema version) also maps to
// db.ErrSemanticUnavailable, carrying the sentinel's rebuild-required
// message as the cause. Preserve local setup errors wrapped by the encoder.
// Any other QueryEncodeError means the index itself is ready
// but this particular query-time embed call failed (the embeddings endpoint
// is down, slow, or erroring); that maps to the distinct
// db.ErrSemanticTransient so a caller can tell "not configured" apart from
// "configured, but this request failed and can be retried".
func translateSearchError(err error) error {
	buildingErr, hasBuildingErr := errors.AsType[*vector.BuildingError](err)
	unavailable, hasUnavailable := errors.AsType[*db.SemanticUnavailableError](err)
	queryEncErr, hasQueryEncErr := errors.AsType[*vector.QueryEncodeError](err)
	switch {
	case hasBuildingErr:
		return db.NewSemanticUnavailableError(fmt.Sprintf("index is building: %d%% complete", buildingErr.Percent))
	case errors.Is(err, vector.ErrMirrorVersionMismatch):
		return db.NewSemanticUnavailableError(err.Error())
	case errors.Is(err, vector.ErrNoActiveGeneration):
		return db.NewSemanticUnavailableError("the search index has not been built yet; `agentsview index embeddings build` builds it")
	case hasUnavailable:
		return unavailable
	case hasQueryEncErr:
		// Double-wrap so callers can still match the underlying cause —
		// notably context.Canceled/DeadlineExceeded from a dead client —
		// alongside the transient sentinel.
		return fmt.Errorf("%w: %w", db.ErrSemanticTransient, queryEncErr.Err)
	default:
		return err
	}
}

// staleIndexError reports build progress when a replacement index is being
// built, and otherwise returns the rebuild guidance.
func staleIndexError(
	ctx context.Context, ix *vector.Index, space embedmodel.Descriptor,
	translate func(error) error, guidance string,
) error {
	if err := ix.ReplacementProgress(ctx, space); err != nil {
		translated := translate(err)
		if _, building := errors.AsType[*vector.BuildingError](err); building {
			if progress, ok := errors.AsType[*db.SemanticUnavailableError](translated); ok {
				return db.NewSemanticUnavailableError(progress.Reason + "; " + guidance)
			}
		}
		return translated
	}
	return db.NewSemanticUnavailableError(guidance)
}

// translateRecallSearchError preserves the shared semantic error taxonomy but
// replaces message-store build guidance with Recall's explicit store selector.
func translateRecallSearchError(err error) error {
	buildingErr, hasBuildingErr := errors.AsType[*vector.BuildingError](err)
	switch {
	case hasBuildingErr:
		return db.NewSemanticUnavailableError(fmt.Sprintf(
			"recall index is building: %d%% complete", buildingErr.Percent,
		))
	case errors.Is(err, vector.ErrMirrorVersionMismatch):
		return db.NewSemanticUnavailableError(fmt.Sprintf(
			"%v; rebuild the recall index with 'agentsview index embeddings build --store recall'",
			err,
		))
	case errors.Is(err, vector.ErrNoActiveGeneration):
		return db.NewSemanticUnavailableError(
			"recall index has not been built; run 'agentsview index embeddings build --store recall'",
		)
	default:
		return translateSearchError(err)
	}
}

// vectorServing bundles what runServe needs to wire the vector subsystem
// into the daemon. All fields are zero when [vector] is disabled, so
// callers can treat it uniformly without a separate enabled check.
type vectorServing struct {
	manager, recallManager *vector.Manager
	ServerOpts             []server.Option
	Scheduler              *embedScheduler
	RecallScheduler        *embedScheduler
	RecallMutationNotify   func()
	Close                  func() error
}

// installGranite30M downloads and verifies the Granite 30M model under an idle
// lease, so waiting between retries never keeps the daemon awake.
func installGranite30M(ctx context.Context, idle *server.IdleTracker) error {
	release, ok := idle.BeginWork()
	if !ok {
		return errors.New("daemon is draining")
	}
	defer release()
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return err
	}
	_, err = installLocalEmbeddings(ctx, embedlocal.InstallOptions{DataDir: dir, Model: embedlocal.Granite30MModel, Confirm: func(context.Context, int64) (bool, error) { return true, nil }})
	return err
}

func hasLiveNomic(ctx context.Context, ix *vector.Index) (bool, error) {
	return ix.HasLiveModel(ctx, embedlocal.TextModel, "nomic-embed-text:latest", "nomic-embed-text:v1.5")
}

// needsLocalMigration reports whether a Nomic setup still awaits Granite.
// Retained Nomic files count only while no Granite generation is live.
func needsLocalMigration(ctx context.Context, indexes ...*vector.Index) (bool, error) {
	granite := false
	for _, ix := range indexes {
		nomic, err := hasLiveNomic(ctx, ix)
		if err != nil || nomic {
			return nomic, err
		}
		found, err := ix.HasLiveModel(ctx, embedlocal.Granite30MModel)
		if err != nil {
			return false, err
		}
		granite = granite || found
	}
	return !granite && localModelUsable(ctx, embedlocal.TextModel), nil
}

func migrateLocalModel(ctx context.Context, idle *server.IdleTracker, notify func(), retryInterval time.Duration, indexes ...*vector.Index) {
	need, err := needsLocalMigration(ctx, indexes...)
	if err != nil {
		log.Printf("search by meaning: check existing index: %v", err)
		return
	}
	if need && downloadGranite(ctx, idle, retryInterval) {
		notify()
	}
}

func downloadGranite(ctx context.Context, idle *server.IdleTracker, retryInterval time.Duration) bool {
	for err := installGranite30M(ctx, idle); err != nil; err = installGranite30M(ctx, idle) {
		if ctx.Err() != nil {
			return false
		}
		log.Printf("search by meaning: migrate local model: %v", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(retryInterval):
		}
	}
	return true
}

// setupVectorServing acquires vectors.write.lock, opens vectors.db
// read-write, builds the embeddings encoder and Manager, wires database's
// semantic searcher, and constructs the after-sync scheduler. database is
// passed directly as the Manager's UnitSource since *db.DB already
// implements vector.UnitSource.
//
// The write lock is held for the daemon's lifetime (released by the
// returned Close) so a concurrent direct `embeddings build` cannot race the
// daemon's own builds over vectors.db — both writers park evicted rows at
// sentinel ordinals, and a race between them can trip unique-index
// conflicts or silently discard embeddings. If the lock is already held
// (typically by a long-running direct build), setupVectorServing retries
// briefly and, failing that, disables vector serving for this run — logging
// a warning — rather than blocking or failing daemon startup.
func setupVectorServing(
	ctx context.Context, cfg config.Config, database *db.DB,
	idle *server.IdleTracker,
) (vectorServing, error) {
	if cfg.HostedRawMode() {
		return vectorServing{}, nil
	}
	if cfg.ArchiveContent.UsageOnly() || database.ArchiveContent().UsageOnly() || !cfg.Vector.Enabled {
		return vectorServing{}, nil
	}

	lock, ok, err := acquireVectorsWriteLockWithRetry(ctx, cfg.DataDir)
	if err != nil {
		return vectorServing{}, fmt.Errorf("acquiring vectors write lock: %w", err)
	}
	if !ok {
		log.Printf(
			"serve: vectors.write.lock held by another process after %s; "+
				"disabling vector serving for this run",
			vectorsWriteLockRetryTimeout,
		)
		// The 501s this leaves behind must say why and how to recover: the
		// generic "embeddings manager not available" reads like a missing
		// feature, when the actual fix is restarting the daemon once the
		// lock-holding process (typically a direct build) exits.
		return vectorServing{ServerOpts: []server.Option{
			server.WithEmbeddingsUnavailableReason(
				"vector serving is disabled for this daemon run: another " +
					"process (typically a direct 'agentsview index embeddings build') " +
					"held vectors.write.lock at startup; wait for it to finish, " +
					"then restart the daemon"),
		}}, nil
	}

	path := cfg.Vector.ResolvedDBPath(cfg.DataDir)
	ix, err := vector.OpenSpec(
		ctx, path, vector.MessageIndexSpec(), false,
		cfg.Vector.Embeddings.MaxInputChars,
	)
	if err != nil {
		_ = lock.Close()
		return vectorServing{}, fmt.Errorf("opening vectors.db: %w", err)
	}
	recallIX, err := vector.OpenSpec(
		ctx, path, vector.RecallIndexSpec(), false,
		cfg.Vector.Embeddings.MaxInputChars,
	)
	if err != nil {
		ix.Close()
		_ = lock.Close()
		return vectorServing{}, fmt.Errorf("opening recall vectors: %w", err)
	}

	encoders, err := vectorDocumentEncoderSet(cfg.Vector.Embeddings)
	if err != nil {
		recallIX.Close()
		ix.Close()
		_ = lock.Close()
		return vectorServing{}, err
	}
	// Search-time query encoding always uses the default server; builds may
	// pick any named entry via BuildRequest.Using.
	queryEnc, err := newVectorQueryEncoder(cfg.Vector.Embeddings, "")
	if err != nil {
		recallIX.Close()
		ix.Close()
		_ = lock.Close()
		return vectorServing{}, err
	}

	backstop, err := config.ParseBackstopInterval(cfg.Vector.Embed.BackstopInterval)
	if err != nil {
		recallIX.Close()
		ix.Close()
		_ = lock.Close()
		return vectorServing{}, fmt.Errorf(
			"parsing [vector.embed] backstop_interval %q: %w",
			cfg.Vector.Embed.BackstopInterval, err)
	}

	gen := vectorGeneration(cfg.Vector.Embeddings)
	warmCtx, stopWarm := context.WithCancel(ctx)
	warmer := newQueryWarmer(warmCtx)
	queryEncode := warmer.wrap(queryEnc, cfg.Vector.Embeddings)
	mgr := embeddingManager(ix, database, encoders, cfg, vector.MessageIndexSpec().Name, queryEnc.Endpoint)
	recallMgr := embeddingManager(
		recallIX, database, encoders, cfg, vector.RecallIndexSpec().Name, queryEnc.Endpoint,
	)
	searcher := newSearcherAdapter(ix, queryEncode, vectorSpace(cfg.Vector.Embeddings, gen))
	searcher.done = warmCtx.Done()
	database.SetVectorSearcher(searcher)
	database.SetRecallVectorSearcher(recallSearcherAdapter{
		done: warmCtx.Done(),
		ix:   recallIX, enc: queryEncode, database: database, cfg: cfg,
	})
	scheduler := newEmbedScheduler(
		mgr, embedDebounceInterval, backstop, cfg.Vector.IncludeAutomated, idle,
	)
	recallScheduler := newEmbedScheduler(
		recallMgr, embedDebounceInterval, recallBackstop(cfg, backstop), false, idle,
	)
	var migrationDone chan struct{}
	messageAuto := cfg.Vector.Embed.RunAfterSyncEnabled() || backstop > 0
	if messageAuto {
		// Only automatic builds replay a battery marker; manual builds leave it on disk.
		scheduler.batteryDeferredPath = path + ".battery-deferred"
	}
	if messageAuto || cfg.Vector.Embed.Recall {
		_, selectedServer, serverErr := cfg.Vector.Embeddings.Server("")
		localGranite := serverErr == nil && selectedServer.Endpoint == "" && cfg.Vector.Embeddings.BuiltinModel() == embedlocal.Granite30MModel
		if localGranite || cfg.CanMigrateStockOllama() {
			var automatic []*vector.Index
			if messageAuto {
				automatic = append(automatic, ix)
			}
			if cfg.Vector.Embed.Recall {
				automatic = append(automatic, recallIX)
			}
			migrationDone = make(chan struct{})
			go func() {
				defer close(migrationDone)
				if !localGranite {
					// Keep serving Ollama until the next startup opens the saved recipe.
					if downloadGranite(warmCtx, idle, time.Minute) {
						next := cfg
						if err := next.SaveInstalledGranite(); err != nil {
							log.Printf("search by meaning: save Granite setup: %v", err)
						}
					}
					return
				}
				if !cfg.Vector.Embed.Recall {
					// A manually built Recall index still needs to follow the model change.
					if nomic, err := hasLiveNomic(warmCtx, recallIX); err != nil {
						log.Printf("search by meaning: check Recall index: %v", err)
					} else if nomic {
						recallScheduler.Notify()
					}
				}
				migrateLocalModel(warmCtx, idle, func() {
					if messageAuto {
						scheduler.Notify()
					}
					if cfg.Vector.Embed.Recall {
						recallScheduler.Notify()
					}
				}, time.Minute, automatic...)
			}()
		}
	}
	var recallMutationNotify func()
	if cfg.Vector.Embed.Recall {
		// An import or extraction mutation can happen while the daemon is down,
		// after its last notification was consumed, or before vectors.db exists.
		// Queue one ordinary incremental build before Run starts; the buffered
		// signal stays bounded and coalesces with any startup mutation burst.
		recallScheduler.Notify()
		recallMutationNotify = recallScheduler.Notify
	}

	return vectorServing{
		manager: mgr, recallManager: recallMgr,
		Scheduler:            scheduler,
		RecallScheduler:      recallScheduler,
		RecallMutationNotify: recallMutationNotify,
		Close: func() error {
			stopWarm()
			if migrationDone != nil {
				<-migrationDone
			}
			warmer.wait()
			// Shutdown, not Wait: a detached API build may be waiting out
			// provider rate limits indefinitely and must be canceled for
			// daemon shutdown to complete.
			mgr.Shutdown()
			recallMgr.Shutdown()
			ixErr := ix.Close()
			recallErr := recallIX.Close()
			lockErr := lock.Close()
			if ixErr != nil {
				return ixErr
			}
			if recallErr != nil {
				return recallErr
			}
			return lockErr
		},
	}, nil
}

func recallBackstop(cfg config.Config, configured time.Duration) time.Duration {
	if !cfg.Vector.Embed.Recall {
		return -1
	}
	return configured
}

// installDirectVectorSearcher wires a read-only vectors.db into d's
// semantic searcher for direct (non-daemon) CLI reads, e.g. `session
// search --semantic` with no daemon running. It is a no-op — leaving d
// without a VectorSearcher, so callers see db.ErrSemanticUnavailable
// naturally — when [vector] is disabled, vectors.db does not exist yet, or
// vectors.db cannot be opened at all (e.g. corrupt or truncated).
//
// A vectors.db written by an incompatible mirror schema version is NOT one
// of those no-op cases: the read-only open succeeds with the mismatch
// recorded on the Index, so the searcher is wired and every semantic query
// surfaces the rebuild-required error (vector.ErrMirrorVersionMismatch,
// mapped by translateSearchError onto db.ErrSemanticUnavailable with the
// remediation attached) instead of semantic search silently reading as
// "not enabled".
//
// Vector wiring failures never fail direct service construction: every
// direct read command (e.g. `session list`) opens vectors.db eagerly
// through this path, so a bad vectors.db must not break unrelated reads
// against an otherwise-healthy sessions.db archive. Failures are logged as
// a warning and degrade to semantic search returning
// db.ErrSemanticUnavailable, matching the disabled/missing-file cases.
//
// The returned close func is nil whenever no searcher was wired (the
// no-op cases above, and the degraded-on-error case); otherwise the
// caller must call it when done with d to release the read-only index
// handle.
func installDirectVectorSearcher(ctx context.Context, cfg config.Config, d *db.DB) func() error {
	if cfg.HostedRawMode() || cfg.ArchiveContent.UsageOnly() || d.ArchiveContent().UsageOnly() || !cfg.Vector.Enabled {
		return nil
	}
	path := cfg.Vector.ResolvedDBPath(cfg.DataDir)
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	cfg, shared := sharedVectorConfig(ctx, cfg, d)
	ix, messageErr := vector.OpenSpec(ctx, path, vector.MessageIndexSpec(), true, cfg.Vector.Embeddings.MaxInputChars)
	recallIX, recallErr := vector.OpenSpec(ctx, path, vector.RecallIndexSpec(), true, cfg.Vector.Embeddings.MaxInputChars)
	if messageErr != nil && recallErr != nil {
		log.Printf("warning: opening vectors.db for semantic search: messages: %v; recall: %v; continuing without semantic search", messageErr, recallErr)
		return nil
	}
	// Reads never probe the shared server: the index records whether it takes the dimensions field.
	if shared.server && ix != nil {
		plain := cfg.Vector.Embeddings
		plain.RequestDimensions = false
		if built, ok, err := ix.ActiveFingerprint(ctx); err == nil && ok && built == vectorGeneration(plain).Fingerprint() {
			cfg.Vector.Embeddings.RequestDimensions = false
		}
	}
	enc, err := newVectorQueryEncoder(cfg.Vector.Embeddings, "")
	if err != nil {
		if ix != nil {
			ix.Close()
		}
		if recallIX != nil {
			recallIX.Close()
		}
		log.Printf(
			"warning: building embeddings encoder for semantic search: %v; "+
				"continuing without semantic search", err,
		)
		return nil
	}
	if ix != nil {
		gen := vectorGeneration(cfg.Vector.Embeddings)
		d.SetVectorSearcher(newSearcherAdapter(ix, enc.Encode, vectorSpace(cfg.Vector.Embeddings, gen)))
	}
	if recallIX != nil {
		d.SetRecallVectorSearcher(recallSearcherAdapter{
			ix: recallIX, enc: enc.Encode, database: d, cfg: cfg,
		})
	}
	return func() error {
		var closeErr error
		if ix != nil {
			closeErr = ix.Close()
		}
		if recallIX != nil {
			if err := recallIX.Close(); closeErr == nil {
				closeErr = err
			}
		}
		return closeErr
	}
}
