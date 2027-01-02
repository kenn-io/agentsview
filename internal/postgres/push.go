package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"log"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/storage"
)

const (
	lastPushBoundaryStateKey               = "last_push_boundary_state"
	lastPushSourceArchiveIDKey             = "pg_source_archive_id_v1"
	lastPushTargetFingerprintKey           = "pg_target_fingerprint_v1"
	externalParentBackfillStateKey         = "pg_external_parent_backfill_v1"
	relationshipProvenanceBackfillStateKey = "pg_relationship_provenance_backfill_v1"
	sessionAliasBackfillStateKey           = "pg_session_alias_backfill_v1"
	legacyProjectIdentityStateKey          = "project_identity_publication_revision_v2"
	projectIdentityPublicationStateKey     = "project_identity_publication_revision_v3"
	commitLinksBackfillStateKey            = "pg_commit_links_backfill_v3"
	messageDialogueBackfillStateKey        = "pg_message_dialogue_backfill_v1"
	dialogueCopyBackfillStateKey           = "pg_dialogue_copy_backfill_v1"
	transcriptRevisionBackfillStateKey     = "pg_transcript_revision_backfill_v1"
	sessionProvenanceBackfillStateKey      = "pg_session_provenance_backfill_v2"
	timestampNormalizationBackfillStateKey = "pg_timestamp_normalization_backfill_v1"
	unfilteredPublicationScope             = "all-projects"
	// pushStateSavedKey marks a sync-state scope that has saved its push
	// watermark. Archive rebuilds keep it and drop the watermark, so a scope
	// with this key and no watermark has lost its push state. A scope that
	// never saved one, like a new project filter, lacks the key.
	pushStateSavedKey = "pg_push_state_saved_v1"
	// removalsPrefix keys a count in PostgreSQL of how often a push deleted
	// sessions of this archive because of its project filter. Pushes with other
	// filters still have those sessions on record as sent. Each filter keeps the
	// count it saw last under removalsSeenKey, and starts over when it differs.
	removalsPrefix  = "push_filter_removals:"
	removalsSeenKey = "pg_push_filter_removals_seen_v1"
)

// pushMarkerIDStateKey names the local sync-state entry holding this DB's
// stable push-marker identifier. The push-marker prefixes form PG
// sync_metadata keys for reset-detection marker rows.
const (
	pushMarkerIDStateKey              = "pg_push_marker_id"
	pushMarkerKeyPrefix               = "push_marker:"
	pushMarkerMachineAliasesKeyPrefix = "push_marker_machine_aliases:"
)

var (
	errSessionOwnershipConflict = errors.New("session ownership conflict")
	errSessionExcluded          = errors.New("session excluded")
)

type pushBoundaryState struct {
	Cutoff       string            `json:"cutoff"`
	Fingerprints map[string]string `json:"fingerprints"`
}

// pushPrepareProgressStride bounds how many sessions the fingerprint loop
// processes between "preparing" progress reports.
const pushPrepareProgressStride = 500

// timedPushSetupStep runs one pre-batch setup step and logs its duration when
// it exceeds a second, so a slow silent stretch of a push (per-row metadata
// upserts against a remote target, for example) is attributable in the log.
func timedPushSetupStep(name string, fn func() error) error {
	start := time.Now()
	if err := fn(); err != nil {
		return err
	}
	if d := time.Since(start); d > time.Second {
		log.Printf("pgsync: %s took %s", name, d.Round(time.Millisecond))
	}
	return nil
}

// restoreContentSearchIndexes repairs indexes deferred by an empty first push.
func (s *Sync) restoreContentSearchIndexes(ctx context.Context) error {
	version, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return err
	}
	if version == "crdb_internal_mvcc_timestamp" {
		return nil
	}
	missing := false
	for _, index := range contentSearchIndexesPG {
		exists, valid, err := pgServeIndexState(ctx, s.pg, s.schema, index.name)
		if err != nil {
			return err
		}
		missing = missing || !exists || !valid
	}
	if !missing {
		ensureKeywordIndexes(ctx, s.pg, s.schema)
		return nil
	}
	log.Printf("pg push: building content search indexes")
	for {
		err = withServeIndexAdvisoryLockPG(ctx, s.pg, s.schema, func(conn *sql.Conn, quotedSchema string) error {
			return createContentSearchIndexesConcurrentPG(ctx, conn, s.schema, quotedSchema)
		})
		if !errors.Is(err, errServeIndexLockBusy) {
			break
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if errors.Is(err, errPGTrgmUnavailable) {
		log.Printf("pg push: content search will scan; restart pg serve to build indexes: %v", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("building content search indexes (run pg serve as the schema owner): %w", err)
	}
	return nil
}

func (s *Sync) restoreDeferredContentIndexes(ctx context.Context) error {
	if !s.deferredContentIndexes {
		return nil
	}
	err := s.restoreContentSearchIndexes(ctx)
	if err == nil {
		s.deferredContentIndexes = false
	}
	return err
}

// Push syncs local sessions and messages to PostgreSQL.
// The onProgress callback, if non-nil, is called after each
// batch with current totals.
func (s *Sync) Push(
	ctx context.Context, full bool,
	onProgress func(storage.PushProgress),
) (storage.PushResult, error) {
	return s.PushWithOptions(ctx, storage.PushOptions{Full: full}, onProgress)
}

// defaultFullRunSaveTimeout bounds the progress save after a failed full push.
const defaultFullRunSaveTimeout = 30 * time.Second

// completedDiagnosticPushError marks an error returned after all push phases
// finished, so PushWithOptions can run finalizers without restoring the run.
type completedDiagnosticPushError struct{ err error }

func (e *completedDiagnosticPushError) Error() string { return e.err.Error() }
func (e *completedDiagnosticPushError) Unwrap() error { return e.err }

func markCompletedDiagnosticPush(err error) error {
	if err == nil {
		return nil
	}
	return &completedDiagnosticPushError{err: err}
}

// PushWithOptions is Push with per-push options; see storage.PushOptions.
func (s *Sync) PushWithOptions(
	ctx context.Context, opts storage.PushOptions,
	onProgress func(storage.PushProgress),
) (storage.PushResult, error) {
	result, err := s.pushWithOptions(ctx, opts, onProgress)
	run := s.fullRun
	s.fullRun = nil
	incRun := s.incRun
	s.incRun = nil
	completedErr, completed := errors.AsType[*completedDiagnosticPushError](err)
	if completed {
		err = completedErr.err
	}
	if err != nil && !completed && !errors.Is(err, frictiondb.ErrDiagnosticConflict) {
		// The failure may come from a schema changed under this process,
		// so the next push runs the schema step again.
		s.schemaMu.Lock()
		s.forgetEnsuredSchemaLocked()
		s.schemaMu.Unlock()
	}
	switch {
	case err == nil || errors.Is(err, frictiondb.ErrDiagnosticConflict) || completed:
		err = errors.Join(err, s.replaceRetainedCommitLinks(ctx))
	case run != nil:
		// Keep what the run committed since its last checkpoint. The push
		// may have failed because ctx ended, so save without it, but within
		// a limit: the save waits for the archive writer, which a stopping
		// daemon may never reopen.
		timeout := defaultFullRunSaveTimeout
		if s.fullRunSaveTimeout > 0 {
			timeout = s.fullRunSaveTimeout
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		err = errors.Join(err, run.save(saveCtx))
		cancel()
	case incRun != nil && incRun.dirty:
		timeout := defaultFullRunSaveTimeout
		if s.fullRunSaveTimeout > 0 {
			timeout = s.fullRunSaveTimeout
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		err = errors.Join(err, incRun.save(saveCtx))
		cancel()
	case opts.Full:
		// The push failed before it recorded the requested full push, so
		// nothing can resume it.
		err = storage.PushNotStartedError{Err: err}
	}
	return result, err
}

func (s *Sync) pushWithOptions(
	ctx context.Context, opts storage.PushOptions,
	onProgress func(storage.PushProgress),
) (storage.PushResult, error) {
	full := opts.Full
	fullReason := ""
	if full {
		fullReason = "requested"
	}
	// noteFull records why the push became full; the first reason wins.
	noteFull := func(reason string) {
		if fullReason == "" {
			fullReason = reason
		}
	}
	start := time.Now()
	var result storage.PushResult
	s.fullVectorSessions = make(map[string]struct{}, len(opts.FullVectorSessions))
	for _, id := range opts.FullVectorSessions {
		s.fullVectorSessions[id] = struct{}{}
	}
	defer func() { s.fullVectorSessions = nil }()
	state := s.effectiveSyncState()
	aliasBackfillState := s.aliasBackfillSyncStateOrDefault()

	// Announce the preparation phase immediately: everything between here
	// and the first batch (marker checks, metadata syncs, fingerprints)
	// produces no per-batch reports, and some of it runs for minutes on a
	// full push against a remote target.
	if onProgress != nil {
		onProgress(storage.PushProgress{Phase: "preparing"})
	}

	if err := CheckDataVersionCompat(ctx, s.pg); err != nil {
		return result, err
	}

	if err := s.normalizeSyncTimestamps(ctx); err != nil {
		return result, err
	}

	lastPush, err := state.GetSyncState(ctx, "last_push_at")
	if err != nil {
		return result, fmt.Errorf(
			"reading last_push_at: %w", err,
		)
	}
	storedTargetFingerprint, err := state.GetSyncState(ctx,
		lastPushTargetFingerprintKey,
	)
	if err != nil {
		return result, fmt.Errorf(
			"reading %s: %w",
			lastPushTargetFingerprintKey, err,
		)
	}
	boundaryState, err := state.GetSyncState(ctx,
		lastPushBoundaryStateKey,
	)
	if err != nil {
		return result, fmt.Errorf(
			"reading %s: %w",
			lastPushBoundaryStateKey, err,
		)
	}
	pushStateCleared := false
	if reset, reason := pushTargetState(
		lastPush,
		boundaryState,
		storedTargetFingerprint,
		s.targetFingerprint,
	); reset {
		log.Printf(
			"pgsync: %s; clearing local push watermark state",
			reason,
		)
		if err := clearPushState(ctx, state); err != nil {
			return result, err
		}
		lastPush = ""
		full = true
		noteFull(reason)
		pushStateCleared = true
	}
	archiveID, err := s.local.GetArchiveID(ctx)
	if err != nil {
		return result, fmt.Errorf("reading archive id: %w", err)
	}
	s.archiveID = archiveID
	repairedPreviousArchiveID := ""
	storedArchiveID, err := state.GetSyncState(ctx, lastPushSourceArchiveIDKey)
	if err != nil {
		return result, fmt.Errorf(
			"reading %s: %w", lastPushSourceArchiveIDKey, err,
		)
	}
	if storedArchiveID != "" && storedArchiveID != archiveID {
		log.Printf(
			"pgsync: source archive identity changed; retiring old archive metadata and clearing local push watermark state",
		)
		if err := s.retireSourceArchiveMetadata(ctx, storedArchiveID); err != nil {
			return result, err
		}
		repairedPreviousArchiveID = storedArchiveID
		if err := clearPushState(ctx, state); err != nil {
			return result, err
		}
		lastPush = ""
		boundaryState = ""
		full = true
		noteFull("source archive identity changed")
		pushStateCleared = true
	}
	databaseGeneration, err := s.local.GetDatabaseID(ctx)
	if err != nil {
		return result, fmt.Errorf("reading database generation: %w", err)
	}
	s.databaseGeneration = databaseGeneration
	markerID, err := s.pushMarkerID(ctx)
	if err != nil {
		return result, err
	}
	markerMachine, markerMachineAliases, markerExists, err := s.pgPushMarkerMachineState(ctx, markerID)
	if err != nil {
		return result, err
	}
	legacyMarkerMachines := pushMarkerLegacyMachines(
		markerMachine, markerMachineAliases,
	)
	s.removals, _, err = s.pgPushMarkerMetadataValue(ctx, removalsPrefix+markerID)
	if err != nil {
		return result, fmt.Errorf("reading removals by project filters: %w", err)
	}
	seenRemovals, err := state.GetSyncState(ctx, removalsSeenKey)
	if err != nil {
		return result, fmt.Errorf("reading %s: %w", removalsSeenKey, err)
	}
	if seenRemovals != s.removals {
		if lastPush != "" || boundaryState != "" {
			noteFull("a push with other project filters removed sessions")
			full = true
		}
		if err := clearPushState(ctx, state); err != nil {
			return result, err
		}
		// An invalid cursor makes the next publication complete, also when this
		// push ends with session errors and publishes nothing.
		for _, key := range []string{projectIdentityPublicationStateKey, worktreeMappingPublicationStateKey} {
			key += ":" + databaseGeneration
			if cursor, err := state.GetSyncState(ctx, key); err != nil {
				return result, fmt.Errorf("reading %s: %w", key, err)
			} else if cursor == "" {
				continue
			}
			if err := state.SetSyncState(ctx, key, "-1"); err != nil {
				return result, fmt.Errorf("resetting %s: %w", key, err)
			}
		}
		lastPush = ""
		boundaryState = ""
		pushStateCleared = true
	}
	pushStateSaved, err := state.GetSyncState(ctx, pushStateSavedKey)
	if err != nil {
		return result, fmt.Errorf("reading %s: %w", pushStateSavedKey, err)
	}
	// A rebuilt archive keeps this scope's saved-state mark and the archive's
	// push marker, but not the push watermark, so PostgreSQL can hold rows
	// the rebuild dropped. Only a full push removes them.
	if lastPush == "" && boundaryState == "" && pushStateSaved != "" && markerExists {
		full = true
		noteFull("the local archive lost its record of earlier pushes, as happens after a rebuild")
	}
	var reconciledScopeMoveIDs []string
	var identityRefreshSessionIDs []string
	// Keep the backfill marker scoped to target only; all other push
	// state remains scoped by full effective sync state (including filter
	// fingerprint when present).
	var aliasBackfillNeeded bool
	full, aliasBackfillNeeded, err = applySessionAliasBackfillRequirement(ctx,
		aliasBackfillState, full,
	)
	if err != nil {
		return result, err
	}
	if aliasBackfillNeeded {
		log.Printf(
			"pgsync: session alias backfill marker missing; forcing full push",
		)
		noteFull("backfilling session aliases")
	}
	provenanceBackfillState := aliasBackfillState
	if s.isFiltered() {
		// The target-wide marker cannot describe a partial project scope.
		// Keep filtered completion in the same effective-scope namespace as
		// its watermark and boundary fingerprints.
		provenanceBackfillState = state
	}
	var provenanceBackfillNeeded bool
	full, provenanceBackfillNeeded, err = applySessionProvenanceBackfillRequirement(ctx,
		provenanceBackfillState, full,
	)
	if err != nil {
		return result, err
	}
	if provenanceBackfillNeeded {
		log.Printf(
			"pgsync: session provenance backfill marker missing; forcing full push",
		)
		noteFull("backfilling session provenance")
	}
	externalParentBackfillNeeded, err := backfillNeeded(ctx, state, externalParentBackfillStateKey)
	if err != nil {
		return result, err
	}
	relationshipProvenanceBackfillNeeded, err := backfillNeeded(ctx, state, relationshipProvenanceBackfillStateKey)
	if err != nil {
		return result, err
	}
	var transcriptRevisionBackfillNeeded bool
	full, transcriptRevisionBackfillNeeded, err = applyBackfillRequirement(ctx, state, transcriptRevisionBackfillStateKey, full)
	if err != nil {
		return result, err
	}
	if transcriptRevisionBackfillNeeded {
		log.Printf(
			"pgsync: transcript revision backfill marker missing; forcing full push",
		)
		noteFull("backfilling transcript revisions")
	}
	commitLinksBackfillNeeded, err := backfillNeeded(ctx, state, commitLinksBackfillStateKey)
	if err != nil {
		return result, err
	}
	dialogueCopyBackfillNeeded, err := backfillNeeded(ctx, state, dialogueCopyBackfillStateKey)
	if err != nil {
		return result, err
	}
	var messageDialogueBackfillNeeded bool
	full, messageDialogueBackfillNeeded, err = applyBackfillRequirement(ctx, state, messageDialogueBackfillStateKey, full)
	if err != nil {
		return result, err
	}
	if messageDialogueBackfillNeeded {
		noteFull("backfilling message dialogue")
	}
	var timestampNormalizationBackfillNeeded bool
	full, timestampNormalizationBackfillNeeded, err = applyTimestampNormalizationBackfillRequirement(ctx, state, full)
	if err != nil {
		return result, err
	}
	if timestampNormalizationBackfillNeeded {
		log.Printf(
			"pgsync: timestamp normalization backfill marker missing; forcing full push",
		)
		noteFull("normalizing timestamps")
	}
	legacyNeeded := map[string]bool{
		sessionAliasBackfillStateKey:           aliasBackfillNeeded,
		sessionProvenanceBackfillStateKey:      provenanceBackfillNeeded,
		transcriptRevisionBackfillStateKey:     transcriptRevisionBackfillNeeded,
		timestampNormalizationBackfillStateKey: timestampNormalizationBackfillNeeded,
		messageDialogueBackfillStateKey:        messageDialogueBackfillNeeded,
	}
	var backfills []string
	for _, key := range fullPushBackfillKeys {
		if legacyNeeded[key] {
			backfills = append(backfills, key)
		}
	}
	slices.Sort(backfills)
	currentRun := s.newFullPushRun("", markerID, backfills)
	pendingRun, runPending, resumed, err := s.pendingFullPushRun(
		ctx, state, currentRun,
	)
	if err != nil {
		return result, err
	}
	var retirePendingRun bool
	if runPending && canRetireTargetedBackfillRun(pendingRun, currentRun, full, opts.Full, s.isFiltered(), lastPush, boundaryState) {
		log.Printf(
			"pgsync: retiring interrupted full push (%s); running incremental push and targeted backfills instead",
			pendingRun.Reason,
		)
		retirePendingRun = true
		runPending, resumed = false, false
	}
	if runPending && pendingRun.Errored && !full {
		// Before runs were recorded, the push after one that ended with
		// session errors was incremental unless a trigger above persisted.
		log.Printf("pgsync: dropping the unfinished full push (%s); it ended with session errors and nothing else requires a full push",
			pendingRun.Reason)
		if err := state.SetSyncState(ctx, fullPushRunStateKey, ""); err != nil {
			return result, fmt.Errorf("clearing %s: %w", fullPushRunStateKey, err)
		}
		runPending, resumed = false, false
	}
	// The resync before a CLI --full push leaves a run that cannot resume,
	// but --full discards it either way, so report the discard for both.
	discardedRun := runPending && opts.Full
	if resumed && opts.Full {
		// --full asks for every session to be rewritten, including ones the
		// unfinished run wrote; its fingerprints cannot see in-place edits.
		log.Printf("pgsync: full push requested; starting over instead of resuming the unfinished full push (%s)", pendingRun.Reason)
		resumed = false
	}
	switch {
	case resumed:
		full = true
		fullReason = "resuming an unfinished full push, started because: " + pendingRun.Reason
	case runPending:
		full = true
		noteFull(pendingRun.Reason)
	}
	// A full push reconciles every session, but only a requested one, or
	// the resumption of one, rewrites every transcript. Other full pushes
	// keep the messages PostgreSQL already holds unchanged, because the
	// suffix comparison covers every published message field.
	rewriteTranscripts := opts.Full || (runPending && pendingRun.Reason == "requested")
	if full {
		lastPush = ""
		// Caller requested a full push — the PG schema
		// may have been dropped since schemaDone was set.
		// Clear the memo so EnsureSchema re-runs.
		s.schemaMu.Lock()
		s.forgetEnsuredSchemaLocked()
		s.schemaMu.Unlock()
		if err := s.normalizeSyncTimestamps(
			ctx,
		); err != nil {
			return result, err
		}
		// When a filtered full push runs, clear persisted
		// watermark and boundary state so the next
		// unfiltered push also starts from scratch.
		if s.isFiltered() && !pushStateCleared {
			if err := clearPushState(ctx, state); err != nil {
				return result, err
			}
		}
	}

	// Coherence check: if local push state says we've pushed before
	// but this host's push marker is gone from PG, the PG side was
	// reset (schema dropped, DB recreated, etc.). Force a full push
	// so fingerprint-matched sessions are not skipped while missing
	// from PG. Boundary state counts here too: a partial first push
	// can leave last_push_at empty while still caching fingerprints
	// for successfully pushed sessions.
	if lastPush != "" || boundaryState != "" {
		if !markerExists {
			log.Printf(
				"pgsync: local push state set but PG push marker " +
					"missing; PG was reset, forcing full push",
			)
			lastPush = ""
			full = true
			noteFull("PG push marker missing")
			if len(legacyMarkerMachines) == 0 {
				legacyMarkerMachines = nil
			}
			s.schemaMu.Lock()
			s.forgetEnsuredSchemaLocked()
			s.schemaMu.Unlock()
			if err := s.normalizeSyncTimestamps(
				ctx,
			); err != nil {
				return result, err
			}
			// Filtered push against a reset PG: clear
			// watermark and boundary state so the next
			// unfiltered push also starts from scratch.
			if s.isFiltered() && !pushStateCleared {
				if err := clearPushState(ctx, state); err != nil {
					return result, err
				}
			}
		}
	}
	result.Full = full
	switch {
	case discardedRun:
		result.FullReason = "requested; discarded an unfinished full push"
	case full && fullReason != "requested":
		result.FullReason = fullReason
	}
	var run *fullPushRunTracker
	var incRun *incrementalPushTracker
	if full {
		log.Printf("pgsync: full push (%s)", fullReason)
		current := s.newFullPushRun(fullReason, markerID, backfills)
		if resumed {
			current = pendingRun
			current.Errored = false
			if err := s.dropMissingRunSessions(ctx, &current); err != nil {
				return result, err
			}
		}
		if run, err = s.startFullPushRun(ctx, state, current); err != nil {
			return result, err
		}
	} else {
		incState, _, err := s.loadIncrementalPushRun(ctx, state, s.newIncrementalPushRun(markerID, lastPush))
		if err != nil {
			return result, err
		}
		incRun = s.startIncrementalPushTracker(state, incState)
	}
	s.fullRun = run
	s.incRun = incRun
	// Take the cutoff before any listing. A sync that commits after an
	// earlier listing but stamps before the cutoff would otherwise be missed
	// by this push and skipped by every later one.
	cutoff, err := s.local.MirrorPushCutoff(ctx)
	if err != nil {
		return result, err
	}
	if s.isFiltered() {
		scopeMoveCandidates, scopeErr := listPGProjectScopeMoveCandidates(
			ctx, s.local, lastPush,
		)
		if scopeErr != nil {
			return result, fmt.Errorf(
				"listing filtered project-scope move candidates: %w", scopeErr,
			)
		}
		identityRefreshSessionIDs = make(
			[]string, 0, len(scopeMoveCandidates),
		)
		for _, candidate := range scopeMoveCandidates {
			identityRefreshSessionIDs = append(
				identityRefreshSessionIDs, candidate.ID,
			)
		}
		reconciledScopeMoveIDs, scopeErr = s.reconcilePGProjectScopeMoves(
			ctx, markerID, legacyMarkerMachines, scopeMoveCandidates, &result,
		)
		if scopeErr != nil {
			return result, scopeErr
		}
	}
	if err := s.deletePGPermanentlyDeletedSessions(ctx, markerID, legacyMarkerMachines, &result); err != nil {
		return result, fmt.Errorf("deleting permanently deleted pg sessions: %w", err)
	}
	if err := s.syncMachineMetadata(ctx); err != nil {
		return result, err
	}
	if err := timedPushSetupStep("model pricing sync",
		func() error { return s.syncModelPricing(ctx) }); err != nil {
		return result, err
	}
	if err := timedPushSetupStep("cursor usage event sync",
		func() error { return s.syncCursorUsageEvents(ctx, full) }); err != nil {
		return result, err
	}
	diagnosticErr := s.syncDiagnosticEvents(ctx, full, markerID)
	if diagnosticErr != nil {
		log.Printf("pgsync: diagnostic events: %v", diagnosticErr)
	}
	// Candidate selection shares ListSessionsForMirrorWindow with the
	// ClickHouse push: sync_marker >= lastPush, inclusive below and
	// deliberately unbounded above. An upper bound at cutoff would let a
	// clock-skewed future file_mtime push a session's marker past now and
	// mask its later real changes until wall time caught up. The inclusive
	// lower bound also covers boundary-equal sessions (marker == lastPush),
	// which the prior-fingerprint comparison below skips cheaply when
	// unchanged, so no separate boundary re-query is needed.
	allSessions, err := s.local.ListSessionsForMirrorWindow(
		ctx, lastPush, s.projects, s.excludeProjects,
	)
	if err != nil {
		return result, fmt.Errorf(
			"listing sessions for push window: %w", err,
		)
	}

	sessionByID := make(
		map[string]db.Session, len(allSessions),
	)
	for _, sess := range allSessions {
		sessionByID[sess.ID] = sess
	}

	var priorFingerprints map[string]string
	sessionFingerprints := make(map[string]string, len(sessionByID))
	externalParents := make(map[string]string)
	if !full {
		var bErr error
		priorFingerprints, _, _, bErr = readBoundaryAndFingerprints(ctx,
			state, lastPush,
		)
		if bErr != nil {
			return result, bErr
		}
	}
	for _, id := range reconciledScopeMoveIDs {
		delete(priorFingerprints, id)
	}
	// Another push can have stored a session under a project that this push
	// excludes and that the session has left since. This filter's fingerprints,
	// including those of an interrupted push, do not show that, so compare such
	// a session with PostgreSQL again.
	_, leftExcluded, err := s.pgSessionsInExcludedProjects(ctx, markerID, legacyMarkerMachines)
	if err != nil {
		return result, err
	}
	for _, id := range leftExcluded {
		delete(priorFingerprints, id)
	}
	// Carry forward only the fingerprints of sessions in this push's
	// window. The next window starts at this push's cutoff, which is never
	// before lastPush, so a fingerprint for a session outside this window
	// is never compared again. Without this, every push rewrote one
	// fingerprint per session in the archive. Dropping a fingerprint can
	// only cost a redundant push, never a skipped one.
	maps.DeleteFunc(priorFingerprints, func(id, _ string) bool {
		_, inWindow := sessionByID[id]
		return !inWindow
	})

	if err := purgePGExcludedPushSessions(
		ctx, s.pg, sessionByID, markerID, s.machine, legacyMarkerMachines,
	); err != nil {
		return result, err
	}

	usageFingerprints, err := s.local.SortedUsageEventFingerprints(
		ctx, mapKeys(sessionByID), pgUsageEventTimestampFingerprintText,
	)
	if err != nil {
		return result, fmt.Errorf(
			"computing local usage event fingerprints: %w", err,
		)
	}
	// The fingerprint loop issues several local queries per candidate
	// session; on a full push that covers every session and runs for
	// minutes, so it reports its own progress phase rather than sitting
	// silent until the first batch lands.
	log.Printf("pgsync: computing push fingerprints for %d candidate session(s)",
		len(sessionByID))
	reportPrepare := func(done int) {
		if onProgress == nil {
			return
		}
		onProgress(storage.PushProgress{
			Phase:         "preparing",
			SessionsDone:  done,
			SessionsTotal: len(sessionByID),
		})
	}
	reportPrepare(0)
	prepared := 0
	candidateIDs := mapKeys(sessionByID)
	for start := 0; start < len(candidateIDs); start += pushComparisonBatchSize {
		end := min(start+pushComparisonBatchSize, len(candidateIDs))
		chunk := candidateIDs[start:end]
		depState, err := readLocalPushDependencyState(ctx, s.local, chunk)
		if err != nil {
			return result, err
		}
		maps.Copy(externalParents, depState.externalParents)
		for _, id := range chunk {
			usageFP, usageKnown := usageFingerprints[id]
			dependencyFP, err := depState.dependencyFingerprint(
				ctx, s.local, id, usageFP, usageKnown,
			)
			if err != nil {
				return result, fmt.Errorf(
					"computing local dependency fingerprint %s: %w",
					id, err,
				)
			}
			sess := sessionByID[id]
			sessionFingerprints[id] = sessionPushFingerprint(
				sess, db.MirroredSessionMachine(sess, s.machine),
				s.archiveID, usageFP, markerID,
				dependencyFP+"\x00external-parent:"+externalParents[id]+"\x00source-database-generation:"+
					s.databaseGeneration+"\x00archive-content:"+string(s.local.ArchiveContent()),
			)
			prepared++
			if prepared%pushPrepareProgressStride == 0 {
				reportPrepare(prepared)
			}
		}
	}
	reportPrepare(prepared)

	if len(priorFingerprints) > 0 {
		for id := range sessionByID {
			if priorFingerprints[id] == sessionFingerprints[id] {
				delete(sessionByID, id)
			}
		}
	}
	// Sessions the interrupted run committed still belong in the boundary
	// state this push records, since PG holds them at these fingerprints.
	var runCommitted []db.Session
	for id, sess := range sessionByID {
		if slices.Contains(leftExcluded, id) {
			continue
		}
		if run.sessionDone(id, sessionFingerprints[id]) || incRun.sessionDone(id, sessionFingerprints[id]) {
			delete(sessionByID, id)
			runCommitted = append(runCommitted, sess)
		}
	}
	result.SkippedResumed = len(runCommitted)

	sessions := slices.Collect(maps.Values(sessionByID))
	db.SortSessionsNewestFirst(sessions)

	// Non-nil only for change-scoped pushes: include both remaining
	// relational sessions and sessions already committed by an
	// interrupted run (runCommitted), whose vector phase did not run
	// before the interruption. full is the effective value — a promoted
	// full push keeps generation-wide reconciliation.
	var vectorScope []string
	if opts.ScopeVectorsToChangedSessions && !full && !opts.FullVectors {
		vectorScope = make([]string, 0, len(sessionByID)+len(runCommitted))
		for id := range sessionByID {
			vectorScope = append(vectorScope, id)
		}
		for _, sess := range runCommitted {
			vectorScope = append(vectorScope, sess.ID)
		}
	}

	pushed := make([]db.Session, 0, len(sessions))
	// Sessions whose individual retry also failed: their PG sessions/messages
	// rows are stale or absent, so the vector phase must not push their newer
	// local vectors ahead of them.
	var failedSessions map[string]struct{}
	batchSize := 50
	if s.pushBatchSize > 0 {
		batchSize = s.pushBatchSize
	}
	for i := 0; i < len(sessions); i += batchSize {
		end := min(i+batchSize, len(sessions))
		batch := sessions[i:end]
		committedBefore := len(pushed)

		batchResult, err := s.pushBatch(
			ctx, batch, rewriteTranscripts, markerID, legacyMarkerMachines,
			usageFingerprints, externalParents, &pushed,
		)
		if err != nil {
			return result, err
		}
		if batchResult.ok {
			result.SessionsPushed += batchResult.sessions
			result.MessagesPushed += batchResult.messages
			result.SkippedConflicts += batchResult.skippedConflicts
		} else {
			// Batch failed — retry each session individually
			// so one bad session doesn't block the rest.
			for _, sess := range batch {
				sr, retryErr := s.pushBatch(
					ctx, []db.Session{sess},
					rewriteTranscripts, markerID, legacyMarkerMachines,
					usageFingerprints, externalParents, &pushed,
				)
				if retryErr != nil {
					if err := run.recordSessions(
						ctx, pushed[committedBefore:], sessionFingerprints,
					); err != nil {
						log.Printf("pgsync: recording committed sessions before error: %v", err)
					}
					incRun.recordSessions(
						ctx, pushed[committedBefore:], sessionFingerprints, false,
					)
					return result, retryErr
				}
				if sr.ok {
					result.SessionsPushed += sr.sessions
					result.MessagesPushed += sr.messages
					result.SkippedConflicts += sr.skippedConflicts
				} else {
					result.Errors++
					if failedSessions == nil {
						failedSessions = make(map[string]struct{})
					}
					failedSessions[sess.ID] = struct{}{}
				}
			}
		}
		if err := run.recordSessions(
			ctx, pushed[committedBefore:], sessionFingerprints,
		); err != nil {
			return result, err
		}
		incRun.recordSessions(
			ctx, pushed[committedBefore:], sessionFingerprints, end < len(sessions),
		)
		if onProgress != nil {
			onProgress(storage.PushProgress{
				SessionsDone:     end,
				SessionsTotal:    len(sessions),
				MessagesDone:     result.MessagesPushed,
				SkippedConflicts: result.SkippedConflicts,
				Errors:           result.Errors,
			})
		}
		if s.afterPushBatch != nil {
			s.afterPushBatch()
		}
	}

	if err := s.savePushState(ctx, state, lastPush, cutoff,
		append(pushed, runCommitted...), priorFingerprints, sessionFingerprints,
		result.Errors,
	); err != nil {
		return result, err
	}
	s.incRun = nil
	if full && result.Errors == 0 {
		if err := s.reconcilePGMissingSessions(ctx, markerID, legacyMarkerMachines, &result); err != nil {
			return result, err
		}
	}
	excludedIDs, err := s.deletePGExcludedProjects(ctx, markerID, legacyMarkerMachines, &result)
	if err != nil {
		return result, err
	}
	identityRefreshSessionIDs = append(identityRefreshSessionIDs, excludedIDs...)
	if err := s.reconcilePGFrictionOnPush(ctx); err != nil {
		return result, err
	}
	// Write the push marker only after the push and local finalization
	// succeed. A reset-recovery push that fails before this point leaves
	// the marker absent, so the next push re-detects the reset and retries
	// rather than skipping the still-missing sessions.
	if err := s.writePushMarker(
		ctx, markerID, markerMachine, markerMachineAliases,
	); err != nil {
		return result, err
	}
	if err := completeSessionAliasBackfill(ctx,
		aliasBackfillState, aliasBackfillNeeded, result,
	); err != nil {
		return result, err
	}
	if err := completeSessionProvenanceBackfill(ctx,
		provenanceBackfillState, provenanceBackfillNeeded, result,
	); err != nil {
		return result, err
	}
	if err := completeBackfill(ctx,
		state, transcriptRevisionBackfillStateKey, transcriptRevisionBackfillNeeded, result,
	); err != nil {
		return result, err
	}
	if full {
		if err := completeBackfill(ctx, state, externalParentBackfillStateKey, externalParentBackfillNeeded, result); err != nil {
			return result, err
		}
		if err := completeBackfill(ctx, state, relationshipProvenanceBackfillStateKey, relationshipProvenanceBackfillNeeded, result); err != nil {
			return result, err
		}
		if err := completeBackfill(ctx, state, commitLinksBackfillStateKey, commitLinksBackfillNeeded, result); err != nil {
			return result, err
		}
		if err := completeBackfill(ctx, state, dialogueCopyBackfillStateKey, dialogueCopyBackfillNeeded, result); err != nil {
			return result, err
		}
	}
	if err := completeBackfill(ctx, state, messageDialogueBackfillStateKey, messageDialogueBackfillNeeded, result); err != nil {
		return result, err
	}
	if err := completeTimestampNormalizationBackfill(ctx,
		state, timestampNormalizationBackfillNeeded, result,
	); err != nil {
		return result, err
	}
	if result.Errors == 0 {
		if err := s.syncProjectIdentityObservations(
			ctx, full, identityRefreshSessionIDs,
		); err != nil {
			return result, err
		}
		if err := s.syncWorktreeMappings(ctx, full); err != nil {
			return result, err
		}
		if err := s.finalizeSourceArchiveRepair(
			ctx, state, repairedPreviousArchiveID,
		); err != nil {
			return result, err
		}
		if !full {
			if err := s.runTargetedBackfills(
				ctx, state, markerID, legacyMarkerMachines,
				externalParentBackfillNeeded, relationshipProvenanceBackfillNeeded, commitLinksBackfillNeeded, dialogueCopyBackfillNeeded,
				onProgress,
			); err != nil {
				return result, err
			}
			if retirePendingRun {
				if err := state.SetSyncState(ctx, fullPushRunStateKey, ""); err != nil {
					return result, fmt.Errorf("clearing %s: %w", fullPushRunStateKey, err)
				}
			}
		}
	} else {
		log.Printf(
			"pgsync: skipping project identity and mapping publication after %d session push errors",
			result.Errors,
		)
	}
	if err := s.pushCuration(ctx, markerID, legacyMarkerMachines); err != nil {
		return result, fmt.Errorf("pushing stars and pins: %w", err)
	}
	vectors, err := s.runVectorPushPhase(
		ctx, full || opts.FullVectors, vectorScope,
		opts.LastReconciledVectorGeneration, failedSessions, onProgress,
	)
	vectors.SessionsUncleared = result.Vectors.SessionsUncleared
	result.Vectors = vectors
	if err != nil {
		return result, err
	}
	indexErr := s.restoreDeferredContentIndexes(ctx)
	if err := run.complete(ctx, result.Errors); err != nil {
		return result, errors.Join(indexErr, err)
	}
	result.Duration = time.Since(start)
	return result, markCompletedDiagnosticPush(errors.Join(diagnosticErr, indexErr))
}

// runVectorPushPhase runs the vector push phase and wraps its error. With no
// source attached no export runs; usage-only pushes still evict owned vectors.
// A Skipped result with an empty reason renders as nothing (an unconfigured
// phase is not a diagnosable skip like an unavailable extension). Without this
// the zero-valued storage.VectorPushResult would print "Vectors: 0 session(s) pushed".
// failedSessions names sessions whose session-phase push failed; their vectors
// are deferred so pgvector data never runs ahead of the sessions/messages rows.
// full bypasses the unchanged-hash skip so a --full push also repairs vector
// rows whose push state wrongly reports them current. scope, when non-nil,
// limits reconciliation to those session IDs (empty means no vector work);
// nil keeps the generation-wide read. onProgress, when non-nil, receives
// Phase "vectors" reports as the delta scan advances.
func (s *Sync) runVectorPushPhase(
	ctx context.Context, full bool, scope []string,
	lastReconciledGeneration int64,
	failedSessions map[string]struct{},
	onProgress func(storage.PushProgress),
) (storage.VectorPushResult, error) {
	if s.local.ArchiveContent().UsageOnly() {
		return storage.VectorPushResult{Skipped: true}, s.clearUsageOnlyVectorSessions(ctx)
	}
	if s.vectorSource == nil {
		return storage.VectorPushResult{Skipped: true}, nil
	}
	res, err := s.pushVectors(
		ctx, full, scope, lastReconciledGeneration,
		failedSessions, onProgress,
	)
	if err != nil {
		return res, fmt.Errorf("vector push: %w", err)
	}
	return res, nil
}

func (s *Sync) syncProjectIdentityObservations(
	ctx context.Context, force bool, refreshSessionIDs []string,
) error {
	revision, err := s.local.ProjectIdentityPublicationRevision(ctx)
	if err != nil {
		return err
	}
	databaseGeneration, err := s.local.GetDatabaseID(ctx)
	if err != nil {
		return fmt.Errorf("loading source database generation: %w", err)
	}
	revisionValue := strconv.FormatInt(revision, 10)
	state := s.effectiveSyncState()
	stateKey := projectIdentityPublicationStateKey + ":" + databaseGeneration
	publishedRevisionValue, err := state.GetSyncState(ctx, stateKey)
	if err != nil {
		return fmt.Errorf("reading project identity publication revision: %w", err)
	}
	adoptLegacyFilteredScope := false
	if s.isFiltered() && publishedRevisionValue == "" {
		legacyValue, loadErr := state.GetSyncState(ctx,
			legacyProjectIdentityStateKey+":"+databaseGeneration,
		)
		if loadErr != nil {
			return fmt.Errorf(
				"reading legacy project identity publication revision: %w",
				loadErr,
			)
		}
		adoptLegacyFilteredScope = legacyValue != ""
	}
	fullPublication := force || publishedRevisionValue == ""
	var publishedRevision int64
	if !fullPublication {
		publishedRevision, err = strconv.ParseInt(publishedRevisionValue, 10, 64)
		if err != nil || publishedRevision < 0 || publishedRevision > revision {
			fullPublication = true
		} else if publishedRevision == revision &&
			len(refreshSessionIDs) == 0 {
			return nil
		}
	}

	var observations []export.ProjectIdentityObservation
	var snapshots []export.ProjectIdentityObservation
	var delta projectdb.ProjectIdentityPublicationDelta
	if fullPublication {
		observations, err = s.local.ListProjectIdentityObservations(ctx, nil)
		if err != nil {
			return fmt.Errorf("loading project identity observations: %w", err)
		}
		observations = projectdb.FilterIdentityScope(
			observations, s.projects, s.excludeProjects,
		)
		snapshots, err = s.local.ListPublishableSessionProjectIdentitySnapshots(
			ctx, nil, s.projects, s.excludeProjects,
		)
		if err != nil {
			return fmt.Errorf("loading session project identity snapshots: %w", err)
		}
	} else {
		delta, err = s.local.LoadProjectIdentityPublicationDelta(
			ctx, publishedRevision, revision, s.projects, s.excludeProjects,
		)
		if err != nil {
			return err
		}
		preparePGIdentityDeletes(&delta)
		observations = delta.Observations
		snapshots = delta.Snapshots
	}
	if len(refreshSessionIDs) > 0 {
		refreshSnapshots, loadErr := s.local.ListPublishableSessionProjectIdentitySnapshots(
			ctx, refreshSessionIDs, s.projects, s.excludeProjects,
		)
		if loadErr != nil {
			return fmt.Errorf(
				"loading refreshed session project identity snapshots: %w",
				loadErr,
			)
		}
		snapshots = projectdb.MergeProjectIdentitySnapshots(snapshots, refreshSnapshots)
	}

	archiveID, err := s.local.GetArchiveID(ctx)
	if err != nil {
		return fmt.Errorf("loading source archive id: %w", err)
	}
	archiveSalt, err := s.local.GetArchiveSalt(ctx)
	if err != nil {
		return fmt.Errorf("loading source archive salt: %w", err)
	}
	log.Printf(
		"pgsync: syncing %d project identity observation(s), %d snapshot(s), "+
			"and %d tombstone(s)",
		len(observations), len(snapshots),
		len(delta.ObservationDeletes)+len(delta.SnapshotDeletes),
	)
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning project identity observation sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertSourceArchiveScope(ctx, tx, archiveID, archiveSalt); err != nil {
		return err
	}
	publicationScope := unfilteredPublicationScope
	if s.isFiltered() {
		publicationScope = pushSyncStateScope(
			"", s.projects, s.excludeProjects,
		)
		if err := prepareFilteredProjectIdentityPublication(
			ctx, tx, archiveID, databaseGeneration, publicationScope,
			fullPublication, adoptLegacyFilteredScope,
			s.projects, s.excludeProjects,
			delta.ObservationDeletes, delta.SnapshotDeletes, refreshSessionIDs,
		); err != nil {
			return err
		}
	} else if fullPublication {
		// Rebuild the archive from the destination's own rows. This removes
		// stale out-of-scope identity without loading or transmitting
		// excluded-project tombstone metadata.
		if err := deleteProjectIdentityArchive(
			ctx, tx, archiveID,
		); err != nil {
			return err
		}
	} else if err := deleteProjectIdentityDelta(
		ctx, tx, archiveID, databaseGeneration,
		delta.ObservationDeletes, delta.SnapshotDeletes,
	); err != nil {
		return err
	}
	if !s.isFiltered() {
		if err := deleteSessionProjectIdentitySnapshotsBySessionID(
			ctx, tx, archiveID, refreshSessionIDs,
		); err != nil {
			return err
		}
	}
	for i, obs := range observations {
		obs.SourceArchiveID = archiveID
		obs.SourceArchiveSalt = archiveSalt
		observations[i] = export.SanitizeStoredProjectIdentityObservation(obs)
	}
	observations = storablePGIdentities(observations)
	if err := syncProjectIdentityObservationsBatch(
		ctx, tx, observations,
	); err != nil {
		return fmt.Errorf("syncing project identity observations: %w", err)
	}
	if err := ownProjectIdentityObservations(
		ctx, tx, archiveID, publicationScope, observations,
	); err != nil {
		return err
	}
	for i := range snapshots {
		snapshots[i] = export.SanitizeStoredProjectIdentityObservation(snapshots[i])
	}
	snapshots = storablePGIdentities(snapshots)
	if err := insertSessionProjectIdentitySnapshots(
		ctx, tx, archiveID, databaseGeneration, snapshots,
	); err != nil {
		return fmt.Errorf("syncing session project identity snapshots: %w", err)
	}
	if err := ownSessionProjectIdentitySnapshots(
		ctx, tx, archiveID, databaseGeneration, publicationScope, snapshots,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value) VALUES ($1, '1')
		ON CONFLICT (key) DO UPDATE SET
			value = (sync_metadata.value::bigint + 1)::text`,
		activityReportProjectIdentityGenerationKey,
	); err != nil {
		return fmt.Errorf("advancing activity report identity generation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing project identity observation sync: %w", err)
	}
	if err := state.SetSyncState(ctx, stateKey, revisionValue); err != nil {
		return fmt.Errorf("recording project identity publication revision: %w", err)
	}
	return nil
}

// pgPushMarkerMachineState reports whether this host's push marker is present
// in PG and returns the current machine plus legacy machine aliases stored with
// the marker.
//
// Scoped marker keys are authoritative for reset detection. If a scoped marker
// is missing, legacy unscoped marker metadata is still returned as alias
// history so ownerless rows from older agentsview versions can be adopted after
// a machine rename.
// A missing marker while the local watermark is set means PG was reset (schema
// dropped or recreated) since this host last pushed, so a full re-push is
// needed. Counting rows by machine cannot detect this reliably: another host
// pushing to the same PG can repopulate rows under a machine value this host
// also writes -- a remote host's sessions synced from a remote, or this host's
// own renamed identity -- masking the loss of this host's own rows. The marker
// is per-local-DB, so no other pusher can satisfy this check.
func (s *Sync) pgPushMarkerMachineState(
	ctx context.Context, markerID string,
) (string, []string, bool, error) {
	markerKey := s.pushMarkerMetadataKey(pushMarkerKeyPrefix, markerID)
	machine, markerExists, err := s.pgPushMarkerMetadataValue(
		ctx, markerKey,
	)
	if err != nil {
		return "", nil, false, fmt.Errorf(
			"checking pg push marker: %w", err,
		)
	}
	if markerExists {
		aliases, err := s.pgPushMarkerMachineAliases(
			ctx,
			s.pushMarkerMetadataKey(
				pushMarkerMachineAliasesKeyPrefix, markerID,
			),
		)
		if err != nil {
			return "", nil, false, err
		}
		return machine, aliases, true, nil
	}
	if s.syncStateTarget == "" {
		return "", nil, false, nil
	}

	legacyMachine, legacyMarkerExists, err := s.pgPushMarkerMetadataValue(
		ctx, pushMarkerKeyPrefix+markerID,
	)
	if err != nil {
		return "", nil, false, fmt.Errorf(
			"checking legacy pg push marker: %w", err,
		)
	}
	aliases, err := s.pgPushMarkerMachineAliases(
		ctx, pushMarkerMachineAliasesKeyPrefix+markerID,
	)
	if err != nil {
		return "", nil, false, err
	}
	if !legacyMarkerExists && len(aliases) == 0 {
		return "", nil, false, nil
	}
	return legacyMachine, aliases, false, nil
}

func (s *Sync) pgPushMarkerMetadataValue(
	ctx context.Context, key string,
) (string, bool, error) {
	var value string
	err := s.pg.QueryRowContext(ctx,
		`SELECT value FROM sync_metadata WHERE key = $1`,
		key,
	).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if isUndefinedTable(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return value, true, nil
}

func (s *Sync) pgPushMarkerMachineAliases(
	ctx context.Context, key string,
) ([]string, error) {
	var raw string
	err := s.pg.QueryRowContext(ctx,
		`SELECT value FROM sync_metadata WHERE key = $1`,
		key,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if isUndefinedTable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf(
			"reading pg push marker machine aliases: %w", err,
		)
	}
	var aliases []string
	if err := json.Unmarshal([]byte(raw), &aliases); err != nil {
		return nil, fmt.Errorf(
			"decoding pg push marker machine aliases: %w", err,
		)
	}
	return normalizePushMarkerMachineAliases("", aliases), nil
}

// writePushMarker records this host's push marker in PG so a later push can
// tell whether PG still holds the rows this host pushed. The primary marker
// value carries the current machine name for debugging and reset detection;
// the alias key preserves previous marker machines so ownerless legacy rows can
// be adopted after renames across multiple incremental pushes.
func (s *Sync) writePushMarker(
	ctx context.Context,
	markerID, previousMarkerMachine string,
	previousAliases []string,
) error {
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin push marker tx: %w", err)
	}
	aliases := pushMarkerMachineAliases(
		s.machine, previousMarkerMachine, previousAliases,
	)
	aliasesJSON, err := json.Marshal(aliases)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("encoding pg push marker machine aliases: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sync_metadata (key, value)
		 VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		s.pushMarkerMetadataKey(pushMarkerKeyPrefix, markerID), s.machine,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("writing pg push marker: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sync_metadata (key, value)
		 VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		s.pushMarkerMetadataKey(pushMarkerMachineAliasesKeyPrefix, markerID),
		string(aliasesJSON),
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("writing pg push marker machine aliases: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing pg push marker: %w", err)
	}
	return nil
}

func (s *Sync) pushMarkerMetadataKey(prefix, markerID string) string {
	if s.syncStateTarget == "" {
		return prefix + markerID
	}
	sum := sha256.Sum256([]byte(s.syncStateTarget))
	return prefix + markerID + ":scope:" + hex.EncodeToString(sum[:8])
}

func pushMarkerLegacyMachines(machine string, aliases []string) []string {
	machines := append([]string{}, aliases...)
	if machine != "" {
		machines = append(machines, machine)
	}
	return normalizePushMarkerMachineAliases("", machines)
}

func pushMarkerMachineAliases(
	currentMachine, previousMachine string,
	previousAliases []string,
) []string {
	aliases := append([]string{}, previousAliases...)
	if previousMachine != "" && previousMachine != currentMachine {
		aliases = append(aliases, previousMachine)
	}
	return normalizePushMarkerMachineAliases(currentMachine, aliases)
}

func normalizePushMarkerMachineAliases(
	currentMachine string, aliases []string,
) []string {
	seen := make(map[string]struct{}, len(aliases))
	out := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if alias == "" || alias == currentMachine {
			continue
		}
		if _, ok := seen[alias]; ok {
			continue
		}
		seen[alias] = struct{}{}
		out = append(out, alias)
	}
	return out
}

// pushMarkerID returns this local DB's stable push-marker identifier, creating
// and persisting a random one on first use. It is independent of the machine
// name, so a machine rename keeps the same marker, and unique per local DB, so
// a different host pushing to the same PG cannot mask this host's reset.
func (s *Sync) pushMarkerID(ctx context.Context) (string, error) {
	if s.local == nil {
		return "", errors.New("local db is required")
	}
	state := handoffSyncState{s.local}
	id, err := state.GetSyncState(ctx, pushMarkerIDStateKey)
	if err != nil {
		return "", fmt.Errorf("reading push marker id: %w", err)
	}
	if id != "" {
		return id, nil
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generating push marker id: %w", err)
	}
	id = hex.EncodeToString(buf)
	storedID, err := state.GetOrCreateSyncState(ctx,
		pushMarkerIDStateKey, id,
	)
	if err != nil {
		return "", fmt.Errorf("persisting push marker id: %w", err)
	}
	return storedID, nil
}

type batchResult struct {
	ok               bool
	sessions         int
	messages         int
	skippedConflicts int
}

var errPushComparisonPreload = errors.New(
	"push comparison preload failed",
)

// pushBatch pushes a slice of sessions within a single
// transaction. On success it appends to pushed and returns
// ok=true with session/message counts. On a session-level
// error it rolls back and returns ok=false so the caller
// can retry individually. Fatal errors (BeginTx failure)
// return a non-nil error.
func (s *Sync) pushBatch(
	ctx context.Context,
	batch []db.Session,
	rewriteTranscripts bool,
	markerID string,
	legacyMarkerMachines []string,
	sessionUsageFingerprints, externalParents map[string]string,
	pushed *[]db.Session,
) (batchResult, error) {
	preloadComparisons := len(batch) > 0 && !rewriteTranscripts
	batchNewSessions := !s.sequentialNewSessions
	batchExistingSessions := !s.sequentialExistingSessions && !rewriteTranscripts
	return s.retryPushBatch(ctx, func() (batchResult, error) {
		for {
			result, err := s.pushBatchAttempt(
				ctx, batch, rewriteTranscripts, markerID, legacyMarkerMachines,
				sessionUsageFingerprints, externalParents, pushed, preloadComparisons,
				batchNewSessions, batchExistingSessions,
			)
			if err != nil && errors.Is(err, errPushTransientPGConn) {
				return result, err
			}
			switch {
			case preloadComparisons && errors.Is(err, errPushComparisonPreload):
				log.Printf(
					"pgsync: preloading pg comparison fingerprints failed, "+
						"retrying batch without preload: %v",
					err,
				)
				preloadComparisons = false
				batchExistingSessions = false
			case batchNewSessions && errors.Is(err, errPushNewSessionBatch):
				log.Printf(
					"pgsync: %v; retrying batch one statement at a time", err,
				)
				batchNewSessions = false
			case batchExistingSessions && errors.Is(err, errPushExistingSessionBatch):
				log.Printf(
					"pgsync: %v; retrying batch one statement at a time", err,
				)
				batchExistingSessions = false
			default:
				return result, err
			}
		}
	})
}

func (s *Sync) pushBatchAttempt(
	ctx context.Context,
	batch []db.Session,
	rewriteTranscripts bool,
	markerID string,
	legacyMarkerMachines []string,
	sessionUsageFingerprints, externalParents map[string]string,
	pushed *[]db.Session,
	preloadComparisons, batchNewSessions, batchExistingSessions bool,
) (batchResult, error) {
	pushedStart := len(*pushed)
	// A dedicated connection lets batched preloads and writes reach the pgx
	// connection that holds this transaction.
	conn, err := s.pg.Conn(ctx)
	if err != nil {
		return batchResult{}, wrapTransientPGConn(ctx, fmt.Errorf(
			"begin pg tx: %w", err,
		))
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return batchResult{}, wrapTransientPGConn(ctx, fmt.Errorf(
			"begin pg tx: %w", err,
		))
	}
	// End the transaction before conn.Close, which waits for it, even if
	// the attempt panics. After a commit this is a no-op.
	defer func() { _ = tx.Rollback() }()
	if err := s.migrateCodexPages(ctx, tx, batch, markerID, legacyMarkerMachines); err != nil {
		_ = tx.Rollback()
		return batchResult{}, wrapTransientPGConn(ctx, err)
	}

	failSession := func(label, id string, err error) (batchResult, error) {
		_ = tx.Rollback()
		*pushed = (*pushed)[:pushedStart]
		if isTransientPGConnectionError(ctx, err) {
			return batchResult{}, wrapTransientPGConn(ctx, fmt.Errorf("%s %s: %w", label, id, err))
		}
		log.Printf("pgsync: %s %s: %v", label, id, err)
		return batchResult{}, nil
	}

	n := 0
	msgs := 0
	skippedConflicts := 0
	sessionIDs := make([]string, 0, len(batch))
	for _, sess := range batch {
		sessionIDs = append(sessionIDs, sess.ID)
	}
	receivedByPush, err := s.local.SessionPushReservations(ctx, sessionIDs)
	if err != nil {
		return batchResult{}, fmt.Errorf("reading session push receipts: %w", err)
	}
	comparisons := (*pushMessageComparison)(nil)
	if preloadComparisons && len(sessionIDs) > 0 {
		comparisonsBatch, err := readPushSessionMessageComparisonsWithConn(
			ctx, conn, tx, sessionIDs, true,
		)
		if err != nil {
			_ = tx.Rollback()
			if isTransientPGConnectionError(ctx, err) {
				return batchResult{}, wrapTransientPGConn(ctx, err)
			}
			return batchResult{}, fmt.Errorf(
				"%w: %w", errPushComparisonPreload, err,
			)
		}
		comparisons = comparisonsBatch
	}

	var newSessions *newSessionBatch
	if batchNewSessions {
		newSessions, err = s.prepareNewSessionBatch(ctx, conn, tx, batch, comparisons, markerID, legacyMarkerMachines, externalParents, receivedByPush)
		if err != nil {
			_ = tx.Rollback()
			return batchResult{}, err
		}
	}

	var existingSessions *existingSessionBatch
	if batchExistingSessions && comparisons != nil {
		existingSessions, err = s.prepareExistingSessionBatch(
			ctx, conn, tx, batch, comparisons, markerID, legacyMarkerMachines,
			externalParents, receivedByPush, sessionUsageFingerprints,
		)
		if err != nil {
			_ = tx.Rollback()
			return batchResult{}, err
		}
	}

	batchIDs := make([]string, 0, len(batch))
	batchByID := make(map[string]db.Session, len(batch))
	for _, sess := range batch {
		batchIDs = append(batchIDs, sess.ID)
		batchByID[sess.ID] = sess
	}
	priorTrashed, priorFindings, err := loadPriorPushedSessionFrictionTx(ctx, tx, batchIDs, batchByID, comparisons, rewriteTranscripts)
	if err != nil {
		_ = tx.Rollback()
		return batchResult{}, err
	}

	for _, sess := range batch {
		if newSessions != nil && newSessions.has(sess) {
			if err := existingSessions.send(ctx); err != nil {
				_ = tx.Rollback()
				*pushed = (*pushed)[:pushedStart]
				return batchResult{}, err
			}
			if err := newSessions.queue(ctx, sess); err != nil {
				_ = tx.Rollback()
				*pushed = (*pushed)[:pushedStart]
				return batchResult{}, err
			}
			continue
		}
		if existingSessions != nil {
			canBatch, err := existingSessions.canQueue(ctx, sess)
			if err != nil {
				_ = tx.Rollback()
				*pushed = (*pushed)[:pushedStart]
				return batchResult{}, err
			}
			if canBatch {
				if err := newSessions.send(ctx); err != nil {
					_ = tx.Rollback()
					*pushed = (*pushed)[:pushedStart]
					return batchResult{}, err
				}
				if err := existingSessions.queue(ctx, sess); err != nil {
					_ = tx.Rollback()
					*pushed = (*pushed)[:pushedStart]
					return batchResult{}, err
				}
				continue
			}
		}
		// Keep chunk order: this session's writes may read rows the queued
		// sessions write.
		if err := newSessions.send(ctx); err != nil {
			_ = tx.Rollback()
			*pushed = (*pushed)[:pushedStart]
			return batchResult{}, err
		}
		if err := existingSessions.send(ctx); err != nil {
			_ = tx.Rollback()
			*pushed = (*pushed)[:pushedStart]
			return batchResult{}, err
		}
		frictionUnchanged := false
		if !rewriteTranscripts {
			frictionUnchanged, err = sessionFrictionUnchanged(ctx, tx, sess, comparisons)
			if err != nil {
				return failSession("friction metadata", sess.ID, err)
			}
		}
		imageRows, err := s.local.SessionImageTextRows(ctx, sess.ID)
		if err != nil {
			return failSession("reading local image text", sess.ID, fmt.Errorf("%w: %w", errLocalPushRead, err))
		}
		mirrored := sess
		mirrored.DataVersion = db.MirrorDataVersion(sess.DataVersion, len(imageRows) > 0)
		if err := writePGSession(ctx, tx, mirrored, markerID, legacyMarkerMachines, pgSessionWriteOptions{
			ExternalParent: externalParents[sess.ID], ReceivedByPush: receivedByPush[sess.ID],
			Machine: s.machine, ArchiveID: s.archiveID, DatabaseGeneration: s.databaseGeneration, UsageOnly: s.local.ArchiveContent().UsageOnly(),
		}); err != nil {
			if errors.Is(err, errSessionOwnershipConflict) {
				skippedConflicts++
				continue
			}
			if errors.Is(err, errSessionExcluded) {
				continue
			}
			return failSession("session", sess.ID, err)
		}

		msgCount, messagesChanged, err := s.pushMessages(
			ctx, tx, sess.ID, rewriteTranscripts,
			sessionUsageFingerprints, comparisons,
		)
		if err != nil {
			return failSession("session", sess.ID, err)
		}

		findingsChanged, err := s.pushSecretFindings(ctx, tx, sess.ID)
		if err != nil {
			return failSession("secret findings", sess.ID, err)
		}
		commitLinksChanged, err := s.pushCommitLinks(ctx, tx, sess.ID)
		if err != nil {
			return failSession("commit links", sess.ID, err)
		}
		imageTextChanged, err := s.pushImageText(ctx, tx, sess.ID, imageRows)
		if err != nil {
			return failSession("image text", sess.ID, err)
		}
		frictionChanged := false
		if !frictionUnchanged {
			frictionChanged, err = s.pushFrictionFindings(ctx, tx, sess.ID)
			if err != nil {
				return failSession("friction findings", sess.ID, err)
			}
		}

		planUsageChanged, err := s.replacePlanUsage(ctx, tx, sess.ID)
		if err != nil {
			return failSession("plan usage", sess.ID, err)
		}

		sessionTotalChanged, err := s.replaceSessionUsageTotal(ctx, tx, sess.ID)
		if err != nil {
			return failSession("session total", sess.ID, err)
		}

		// Publish findings, commit links, image text, friction, plan usage,
		// or session total changes to read-mode watchers unless pushMessages
		// already advanced updated_at.
		if !messagesChanged && (findingsChanged || commitLinksChanged || imageTextChanged ||
			frictionChanged || planUsageChanged || sessionTotalChanged) {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET updated_at = NOW()
				WHERE id = $1`,
				sess.ID,
			); err != nil {
				return failSession("bumping updated_at", sess.ID, err)
			}
		}

		*pushed = append(*pushed, sess)
		n++
		msgs += msgCount
	}
	// Batched sessions are recorded after the sequential ones; consumers of
	// pushed do not depend on its order.
	written, err := newSessions.finish(ctx)
	if err != nil {
		_ = tx.Rollback()
		*pushed = (*pushed)[:pushedStart]
		return batchResult{}, err
	}
	for _, write := range written {
		*pushed = append(*pushed, write.session)
		n++
		msgs += write.messages
	}
	existingWritten, err := existingSessions.finish(ctx)
	if err != nil {
		_ = tx.Rollback()
		*pushed = (*pushed)[:pushedStart]
		return batchResult{}, err
	}
	for _, write := range existingWritten {
		*pushed = append(*pushed, write.session)
		n++
	}

	// Reconcile friction digests if any pre-existing pushed session
	// transitioned between live and trashed in PG (including locally live
	// sessions that inherited a parent's remote trash scope during write) or
	// removed previously stored findings. Brand-new sessions that did not
	// exist in PG before this batch cannot belong to existing digests or hold
	// prior findings, so skip the per-batch reconciliation queries for them.
	existingPushed := (*pushed)[pushedStart:]
	if comparisons != nil {
		filtered := make([]db.Session, 0, len(existingPushed))
		for _, sess := range existingPushed {
			if _, existed := comparisons.Friction[sess.ID]; existed {
				filtered = append(filtered, sess)
			}
		}
		existingPushed = filtered
	}
	if len(existingPushed) > 0 {
		var seatPatterns []friction.SeatPattern
		if s.local != nil {
			seatPatterns = s.local.FrictionSeatPatterns()
		}
		if err := reconcilePushedSessionTrashTogglesTx(ctx, tx, priorTrashed, existingPushed, seatPatterns); err != nil {
			_ = tx.Rollback()
			*pushed = (*pushed)[:pushedStart]
			return batchResult{}, err
		}
		if err := reconcilePushedSessionReplacedFrictionTx(ctx, tx, priorFindings, existingPushed, seatPatterns); err != nil {
			_ = tx.Rollback()
			*pushed = (*pushed)[:pushedStart]
			return batchResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		*pushed = (*pushed)[:pushedStart]
		if isTransientPGConnectionError(ctx, err) {
			return batchResult{}, wrapTransientPGConn(ctx, fmt.Errorf("commit pg batch: %w", err))
		}
		log.Printf(
			"pgsync: batch commit failed: %v", err,
		)
		return batchResult{}, nil
	}
	return batchResult{ok: true, sessions: n, messages: msgs, skippedConflicts: skippedConflicts}, nil
}

func finalizePushState(ctx context.Context,
	local syncStateStore,
	cutoff string,
	sessions []db.Session,
	priorFingerprints map[string]string,
	sessionFingerprints map[string]string,
) error {
	if err := local.SetSyncState(ctx,
		"last_push_at", cutoff,
	); err != nil {
		return fmt.Errorf("updating last_push_at: %w", err)
	}
	return writePushBoundaryState(ctx,
		local, cutoff, sessions, priorFingerprints,
		sessionFingerprints,
	)
}

func finalizeUnfilteredPushState(ctx context.Context,
	local syncStateStore,
	lastPush, cutoff string,
	sessions []db.Session,
	priorFingerprints map[string]string,
	sessionFingerprints map[string]string,
	errors int,
) error {
	// When all sessions succeeded, advance the watermark to cutoff.
	// When some failed, keep the watermark at lastPush so the failed
	// sessions (plus any already-pushed ones) are re-evaluated next
	// time. Already-pushed sessions are fingerprint-matched and skipped
	// cheaply.
	finalizeCutoff := cutoff
	if errors > 0 {
		finalizeCutoff = lastPush
	}
	return finalizePushState(ctx,
		local, finalizeCutoff, sessions,
		priorFingerprints, sessionFingerprints,
	)
}

func finalizeFilteredPushState(ctx context.Context,
	local syncStateStore,
	lastPush, cutoff string,
	sessions []db.Session,
	priorFingerprints map[string]string,
	sessionFingerprints map[string]string,
	errors int,
) error {
	finalizeCutoff := cutoff
	if errors > 0 {
		finalizeCutoff = lastPush
	}
	return finalizePushState(ctx,
		local, finalizeCutoff, sessions,
		priorFingerprints, sessionFingerprints,
	)
}

// clearPushState resets the active watermark and boundary state so
// that the next push for this sync-state scope starts from scratch.
func clearPushState(ctx context.Context, local syncStateStore) error {
	if err := local.SetSyncState(ctx,
		lastPushBoundaryStateKey, "",
	); err != nil {
		return fmt.Errorf(
			"clearing boundary state: %w", err,
		)
	}
	if err := local.SetSyncState(ctx,
		"last_push_at", "",
	); err != nil {
		return fmt.Errorf(
			"clearing last_push_at: %w", err,
		)
	}
	if err := local.SetSyncState(ctx,
		incrementalPushRunStateKey, "",
	); err != nil {
		return fmt.Errorf(
			"clearing %s: %w", incrementalPushRunStateKey, err,
		)
	}
	return nil
}

// retireSourceArchiveMetadata removes governance metadata that belongs to an
// archive identity superseded by a local repair. Filtered pushes release only
// their own publication scope, leaving other scopes intact until they repair.
func (s *Sync) retireSourceArchiveMetadata(
	ctx context.Context, archiveID string,
) error {
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning old archive metadata retirement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if s.isFiltered() {
		publicationScope := pushSyncStateScope(
			"", s.projects, s.excludeProjects,
		)
		if err := releaseFilteredProjectIdentityFullOwnership(
			ctx, tx, archiveID, publicationScope,
		); err != nil {
			return err
		}
		if err := releaseFilteredWorktreeMappingFullOwnership(
			ctx, tx, archiveID, publicationScope,
		); err != nil {
			return err
		}
	} else {
		for _, table := range []string{
			"source_project_identity_observation_scopes",
			"source_session_project_identity_snapshot_scopes",
			"source_worktree_project_mapping_scopes",
			"source_project_identity_observations",
			"source_session_project_identity_snapshots",
			"source_worktree_project_mappings",
		} {
			if _, err := tx.ExecContext(ctx,
				"DELETE FROM "+table+" WHERE source_archive_id = $1",
				archiveID,
			); err != nil {
				return fmt.Errorf(
					"retiring old archive metadata from %s: %w", table, err,
				)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM retained_commit_links WHERE source_archive_id=$1`, archiveID); err != nil {
		return fmt.Errorf("retiring old archive retained links: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing old archive metadata retirement: %w", err)
	}
	return nil
}

func (s *Sync) finalizeSourceArchiveRepair(
	ctx context.Context,
	state syncStateStore,
	previousArchiveID string,
) error {
	if previousArchiveID != "" {
		if _, err := s.pg.ExecContext(ctx, `
			DELETE FROM source_archives archive
			WHERE archive.source_archive_id = $1
			  AND NOT EXISTS (
				SELECT 1 FROM sessions
				WHERE source_archive_id = archive.source_archive_id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM source_project_identity_observations
				WHERE source_archive_id = archive.source_archive_id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM source_session_project_identity_snapshots
				WHERE source_archive_id = archive.source_archive_id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM source_worktree_project_mappings
				WHERE source_archive_id = archive.source_archive_id
			  )`, previousArchiveID); err != nil {
			return fmt.Errorf("cleaning up repaired source archive: %w", err)
		}
	}
	if err := persistPushSourceArchiveID(ctx, state, s.archiveID); err != nil {
		return err
	}
	return nil
}

func applySessionAliasBackfillRequirement(ctx context.Context,
	local syncStateStore, full bool,
) (bool, bool, error) {
	needed, err := sessionAliasBackfillNeeded(ctx, local)
	if err != nil {
		return full, false, err
	}
	if !needed {
		return full, false, nil
	}
	return true, true, nil
}

func sessionAliasBackfillNeeded(ctx context.Context, local syncStateStore) (bool, error) {
	done, err := local.GetSyncState(ctx, sessionAliasBackfillStateKey)
	if err != nil {
		return false, fmt.Errorf(
			"reading %s: %w", sessionAliasBackfillStateKey, err,
		)
	}
	return done != "1", nil
}

func markSessionAliasBackfillDone(ctx context.Context, local syncStateStore) error {
	if err := local.SetSyncState(ctx,
		sessionAliasBackfillStateKey, "1",
	); err != nil {
		return fmt.Errorf(
			"updating %s: %w", sessionAliasBackfillStateKey, err,
		)
	}
	return nil
}

func completeSessionAliasBackfill(ctx context.Context,
	local syncStateStore, needed bool, result storage.PushResult,
) error {
	// Skipped ownership conflicts are sessions owned by another machine on
	// the hub; this host neither can nor should re-push them, so they do not
	// indicate an incomplete backfill of this host's own sessions. Only real
	// push errors (this host's own sessions that failed to push) should defer
	// the marker and re-force a full push. Gating on skipped conflicts made
	// the one-time alias backfill impossible to complete on any shared hub —
	// every push saw the marker missing and fell back to a full sweep.
	if !needed || result.Errors > 0 {
		return nil
	}
	return markSessionAliasBackfillDone(ctx, local)
}

func sessionProvenanceBackfillNeeded(ctx context.Context, local syncStateStore) (bool, error) {
	done, err := local.GetSyncState(ctx, sessionProvenanceBackfillStateKey)
	if err != nil {
		return false, fmt.Errorf(
			"reading session provenance backfill state: %w", err)
	}
	return done == "", nil
}

// applySessionProvenanceBackfillRequirement forces one full push while the
// provenance backfill marker is missing. Callers select the marker namespace:
// target-wide for unfiltered pushes, or effective-filter-scoped for filtered
// pushes, so each scope repairs its own fingerprint-matched rows exactly once.
func applySessionProvenanceBackfillRequirement(ctx context.Context,
	local syncStateStore, full bool,
) (bool, bool, error) {
	needed, err := sessionProvenanceBackfillNeeded(ctx, local)
	if err != nil {
		return full, false, err
	}
	if !needed {
		return full, false, nil
	}
	return true, true, nil
}

func markSessionProvenanceBackfillDone(ctx context.Context, local syncStateStore) error {
	if err := local.SetSyncState(ctx,
		sessionProvenanceBackfillStateKey, "1",
	); err != nil {
		return fmt.Errorf(
			"marking session provenance backfill done: %w", err)
	}
	return nil
}

// completeSessionProvenanceBackfill marks the caller-selected target or filter
// scope complete only after every session in that scope was pushed without an
// error.
func completeSessionProvenanceBackfill(ctx context.Context,
	local syncStateStore, needed bool, result storage.PushResult,
) error {
	if !needed || result.Errors > 0 {
		return nil
	}
	return markSessionProvenanceBackfillDone(ctx, local)
}

func applyBackfillRequirement(ctx context.Context,
	local syncStateStore, key string, full bool,
) (bool, bool, error) {
	done, err := local.GetSyncState(ctx, key)
	if err != nil {
		return full, false, fmt.Errorf(
			"reading %s: %w", key, err,
		)
	}
	if done == "1" {
		return full, false, nil
	}
	return true, true, nil
}

func markBackfillDone(ctx context.Context, local syncStateStore, key string) error {
	if err := local.SetSyncState(ctx,
		key, "1",
	); err != nil {
		return fmt.Errorf(
			"updating %s: %w", key, err,
		)
	}
	return nil
}

func completeBackfill(ctx context.Context,
	local syncStateStore, key string, needed bool, result storage.PushResult,
) error {
	if !needed || result.Errors > 0 {
		return nil
	}
	return markBackfillDone(ctx, local, key)
}

func applyTimestampNormalizationBackfillRequirement(ctx context.Context,
	local syncStateStore, full bool,
) (bool, bool, error) {
	done, err := local.GetSyncState(ctx, timestampNormalizationBackfillStateKey)
	if err != nil {
		return full, false, fmt.Errorf(
			"reading %s: %w", timestampNormalizationBackfillStateKey, err,
		)
	}
	if done == "1" {
		return full, false, nil
	}
	return true, true, nil
}

func completeTimestampNormalizationBackfill(ctx context.Context,
	local syncStateStore, needed bool, result storage.PushResult,
) error {
	if !needed || result.Errors > 0 {
		return nil
	}
	if err := local.SetSyncState(ctx, timestampNormalizationBackfillStateKey, "1"); err != nil {
		return fmt.Errorf(
			"updating %s: %w", timestampNormalizationBackfillStateKey, err,
		)
	}
	return nil
}

func persistPushTargetFingerprint(ctx context.Context,
	local syncStateStore,
	fingerprint string,
) error {
	if err := local.SetSyncState(ctx,
		lastPushTargetFingerprintKey,
		fingerprint,
	); err != nil {
		return fmt.Errorf(
			"updating %s: %w",
			lastPushTargetFingerprintKey, err,
		)
	}
	return nil
}

func persistPushSourceArchiveID(ctx context.Context, local syncStateStore, archiveID string) error {
	if err := local.SetSyncState(ctx, lastPushSourceArchiveIDKey, archiveID); err != nil {
		return fmt.Errorf("updating %s: %w", lastPushSourceArchiveIDKey, err)
	}
	return nil
}

// savePushState saves the push watermark, boundary state, and target
// fingerprint in one archive transaction, and only while the archive is the
// one the push read. A /resync or compaction can replace the archive during
// a push; the push then mixed rows from two archives, and its cutoff would
// hide rows the rebuild wrote. The replacement starts without push state, so
// the next push runs full.
func (s *Sync) savePushState(ctx context.Context,
	state syncStateStore,
	lastPush, cutoff string,
	sessions []db.Session,
	priorFingerprints map[string]string,
	sessionFingerprints map[string]string,
	sessionErrors int,
) error {
	batch := newSyncStateBatch()
	// Filtered pushes use filter-scoped sync state, so they can advance
	// their own watermark without moving the unfiltered/global cursor.
	finalize := finalizeUnfilteredPushState
	if s.isFiltered() {
		finalize = finalizeFilteredPushState
	}
	if err := finalize(ctx, batch, lastPush, cutoff, sessions,
		priorFingerprints, sessionFingerprints, sessionErrors,
	); err != nil {
		return err
	}
	if err := persistPushTargetFingerprint(ctx, batch, s.targetFingerprint); err != nil {
		return err
	}
	if err := batch.SetSyncState(ctx, pushStateSavedKey, "1"); err != nil {
		return err
	}
	if err := batch.SetSyncState(ctx, removalsSeenKey, s.removals); err != nil {
		return err
	}
	if err := batch.SetSyncState(ctx, incrementalPushRunStateKey, ""); err != nil {
		return err
	}
	writer, ok := state.(databaseSyncStateWriter)
	if !ok {
		return fmt.Errorf("sync state store %T cannot save push state in one transaction", state)
	}
	err := writer.SetSyncStatesForDatabase(ctx, s.databaseGeneration, batch.values)
	if errors.Is(err, db.ErrDatabaseReplaced) {
		return errors.New("the local archive was rebuilt while this push ran. " +
			"The next push will resend every session")
	}
	return err
}

func pushTargetState(
	lastPush, boundaryState,
	storedTargetFingerprint, currentTargetFingerprint string,
) (bool, string) {
	if currentTargetFingerprint == "" {
		return false, ""
	}
	if lastPush == "" && boundaryState == "" {
		return false, ""
	}
	if storedTargetFingerprint == "" {
		return true,
			"local push state exists without a stored PG target fingerprint"
	}
	if storedTargetFingerprint != currentTargetFingerprint {
		return true, "PG target fingerprint changed"
	}
	return false, ""
}

func readBoundaryAndFingerprints(ctx context.Context,
	local syncStateStore,
	cutoff string,
) (
	fingerprints map[string]string,
	boundary map[string]string,
	boundaryOK bool,
	err error,
) {
	raw, err := local.GetSyncState(ctx,
		lastPushBoundaryStateKey,
	)
	if err != nil {
		return nil, nil, false, fmt.Errorf(
			"reading %s: %w",
			lastPushBoundaryStateKey, err,
		)
	}
	if raw == "" {
		return nil, nil, false, nil
	}
	var state pushBoundaryState
	if err := json.Unmarshal(
		[]byte(raw), &state,
	); err != nil {
		return nil, nil, false, nil //nolint:nilerr // Malformed cached boundary metadata forces a fresh full boundary scan.
	}
	fingerprints = state.Fingerprints
	if cutoff != "" &&
		state.Cutoff == cutoff &&
		state.Fingerprints != nil {
		boundary = state.Fingerprints
		boundaryOK = true
	}
	return fingerprints, boundary, boundaryOK, nil
}

func writePushBoundaryState(ctx context.Context,
	local syncStateStore,
	cutoff string,
	sessions []db.Session,
	priorFingerprints map[string]string,
	sessionFingerprints map[string]string,
) error {
	state := pushBoundaryState{
		Cutoff: cutoff,
		Fingerprints: make(
			map[string]string,
			len(priorFingerprints)+len(sessions),
		),
	}
	maps.Copy(state.Fingerprints, priorFingerprints)
	for _, sess := range sessions {
		fp, ok := sessionFingerprints[sess.ID]
		if !ok {
			return fmt.Errorf(
				"missing session fingerprint for %s",
				sess.ID,
			)
		}
		state.Fingerprints[sess.ID] = fp
	}
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf(
			"encoding %s: %w",
			lastPushBoundaryStateKey, err,
		)
	}
	if err := local.SetSyncState(ctx,
		lastPushBoundaryStateKey, string(data),
	); err != nil {
		return fmt.Errorf(
			"writing %s: %w",
			lastPushBoundaryStateKey, err,
		)
	}
	return nil
}

func mapKeys(m map[string]db.Session) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func readPGExcludedSessionIDs(
	ctx context.Context, pg pgSessionQueryer, sessions iter.Seq[db.Session],
	markerID, machine string, legacyMarkerMachines []string,
) (map[string]bool, error) {
	query, args := pgExcludedSessionIDsQuery(sessions, markerID, machine, legacyMarkerMachines)
	if query == "" {
		return nil, nil
	}
	rows, err := pg.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf(
			"reading pg excluded sessions: %w", err,
		)
	}
	defer rows.Close()

	excluded := make(map[string]bool)
	for rows.Next() {
		var id string
		var scoped bool
		if err := rows.Scan(&id, &scoped); err != nil {
			return nil, fmt.Errorf(
				"scanning pg excluded session id: %w", err,
			)
		}
		if previous, exists := excluded[id]; !exists || previous {
			excluded[id] = scoped
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating pg excluded sessions: %w", err,
		)
	}
	return excluded, nil
}

func pgExcludedSessionIDsQuery(sessions iter.Seq[db.Session], markerID, machine string, legacyMarkerMachines []string) (string, []any) {
	var ids, agents, machines []string
	for sess := range sessions {
		for _, id := range pgSessionTombstoneIDs(sess) {
			ids = append(ids, id)
			agents = append(agents, sess.Agent)
			machines = append(machines, db.MirroredSessionMachine(sess, machine))
		}
	}
	if len(ids) == 0 {
		return "", nil
	}
	return `SELECT id, FALSE AS scoped FROM excluded_sessions
			 WHERE id = ANY($1)
			 UNION ALL
			 SELECT candidate.id, TRUE FROM (SELECT input.*, $4::text AS owner_marker
			   FROM unnest($1::text[], $2::text[], $3::text[]) AS input(id, agent, machine)) candidate
			 JOIN excluded_sessions scope ON scope.id = left(candidate.id, -37)
			 WHERE scope.include_codex_pages AND left(right(candidate.id, 37), 1) = '_'
			   AND (scope.agent IS NULL OR scope.agent = candidate.agent)
			   AND (` + pgCodexScopeOwnerMatchSQL + `
			     OR (scope.owner_marker = '' AND scope.machine = ANY($5)))`, []any{ids, agents, machines, markerID, legacyMarkerMachines}
}

func purgePGExcludedPushSessions(
	ctx context.Context, pg *sql.DB, sessionByID map[string]db.Session,
	markerID, machine string, legacyMarkerMachines []string,
) error {
	tombstoneIDsBySession := make(map[string][]string, len(sessionByID))
	for id, sess := range sessionByID {
		tombstoneIDs := pgSessionTombstoneIDs(sess)
		tombstoneIDsBySession[id] = tombstoneIDs
	}
	excludedIDs, err := readPGExcludedSessionIDs(ctx, pg, maps.Values(sessionByID), markerID, machine, legacyMarkerMachines)
	if err != nil {
		return err
	}
	if len(excludedIDs) == 0 {
		return nil
	}

	purgeIDs := []string{}
	var scopedIDs []string
	for id, tombstoneIDs := range tombstoneIDsBySession {
		if !hasPGExcludedSessionID(tombstoneIDs, excludedIDs) {
			continue
		}
		scoped := true
		for _, tombstoneID := range tombstoneIDs {
			if isScoped, exists := excludedIDs[tombstoneID]; exists && !isScoped {
				scoped = false
				break
			}
		}
		if scoped {
			scopedIDs = append(scopedIDs, tombstoneIDs...)
		} else {
			purgeIDs = append(purgeIDs, tombstoneIDs...)
		}
		delete(sessionByID, id)
	}
	purgeIDs = uniqueNonEmptyStrings(purgeIDs)
	if len(scopedIDs) == 0 && len(purgeIDs) == 0 {
		return nil
	}
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning excluded session purge tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var deleted []string
	if len(scopedIDs) > 0 {
		scopedDeleted, err := deletePGScopedExcludedSessionRows(ctx, tx, scopedIDs)
		if err != nil {
			return err
		}
		deleted = append(deleted, scopedDeleted...)
	}
	if len(purgeIDs) > 0 {
		if err := insertPGExcludedSessionIDs(ctx, tx, purgeIDs); err != nil {
			return err
		}
		purged, err := deletePGExcludedSessionRows(ctx, tx, purgeIDs)
		if err != nil {
			return err
		}
		deleted = append(deleted, purged...)
	}
	if err := reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true); err != nil {
		return err
	}
	return tx.Commit()
}

// Reconcile after publishing sessions so Codex page curation transfers finish
// before deletion cascades. The unfinished full run keeps failed cleanup retryable.
func (s *Sync) reconcilePGMissingSessions(
	ctx context.Context, ownerMarker string, legacyMarkerMachines []string, result *storage.PushResult,
) error {
	where, args := s.ownedPGSessionsWhere(ownerMarker)
	// Empty Codex thread anchors still own remote restore/purge scope.
	where += " AND NOT (trash_includes_codex_pages AND deleted_at IS NOT NULL)"
	rows, err := s.pg.QueryContext(ctx,
		"SELECT id, agent, COALESCE(file_path, '') FROM sessions WHERE "+where, args...)
	if err != nil {
		return fmt.Errorf("listing owned pg sessions for full push reconciliation: %w", err)
	}
	defer rows.Close()
	var ids []string
	// A legacy Codex thread row names the file of the page that replaced it.
	codexPaths := make(map[string]string)
	for rows.Next() {
		var id, agent, path string
		if err := rows.Scan(&id, &agent, &path); err != nil {
			return fmt.Errorf("scanning owned pg session for full push reconciliation: %w", err)
		}
		ids = append(ids, id)
		if parser.IsCodexFormatAgent(parser.AgentType(agent)) {
			codexPaths[id] = path
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	err = db.QueryChunkedSize(ids, pushComparisonBatchSize, func(chunk []string) error {
		// Read live presence, including trashed and out-of-scope local rows.
		// A sync may have added a session since the push listed its candidates.
		present, err := s.local.SessionProjectsByIDs(ctx, chunk)
		if err != nil {
			return err
		}
		var missing []string
		var pages []db.Session
		// Threads whose page this push excludes, checked for curation under
		// a row lock in the delete transaction below.
		excluded := make(map[string]db.Session)
		// Threads with a retained page, whose curation migration should move.
		var paged []string
		for _, id := range chunk {
			if _, exists := present[id]; exists {
				continue
			}
			missing = append(missing, id)
			path, ok := codexPaths[id]
			key := parser.CodexSessionUUIDFromPath(path)
			if !ok || key == "" {
				continue
			}
			page, err := s.local.GetArtifactExportSession(ctx, id[:strings.LastIndex(id, ":")+1]+key)
			if err != nil {
				return fmt.Errorf("reading retained Codex page: %w", err)
			}
			if page == nil {
				continue
			}
			paged = append(paged, id)
			if projectFailsFilter(page.Project, s.projects, s.excludeProjects) {
				excluded[id] = *page
				continue
			}
			pages = append(pages, *page)
		}
		if len(missing) == 0 {
			return nil
		}
		tx, err := s.pg.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		// An excluded page fails the push only when the thread has curation
		// to move. Otherwise the thread row goes. The row lock makes a pin,
		// star, or rename that commits during the push wait for this check.
		curated, err := lockCuratedCodexThreads(ctx, tx, mapKeys(excluded))
		if err != nil {
			return err
		}
		for _, id := range curated {
			pages = append(pages, excluded[id])
		}
		// A filtered push skips a page outside its projects, so the batch push
		// never moved the old thread's pins, stars, and title onto it. Move
		// them now, or fail when the page is excluded, before the delete
		// cascades to that curation.
		if err := s.migrateCodexPages(ctx, tx, pages, ownerMarker, legacyMarkerMachines); err != nil {
			return err
		}
		// Migration retires a thread once its curation is on the page. A
		// thread it skipped, such as a legacy thread restored remotely, still
		// holds that curation, so keep the thread rather than delete it.
		missing, err = keepCuratedCodexThreads(ctx, tx, missing, paged)
		if err != nil {
			return err
		}
		_, uncleared, err := deletePGSessionsWhere(ctx, tx, where, args, missing)
		if err != nil {
			return fmt.Errorf("deleting pg sessions absent from the archive: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		result.Vectors.SessionsUncleared += uncleared
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// ownedPGSessionsWhere selects the rows this archive owns, within the project
// filter.
func (s *Sync) ownedPGSessionsWhere(ownerMarker string) (string, []any) {
	where := "owner_marker = $1"
	args := []any{ownerMarker}
	if len(s.projects) > 0 {
		args = append(args, s.projects)
		where += fmt.Sprintf(" AND project = ANY($%d)", len(args))
	}
	if len(s.excludeProjects) > 0 {
		args = append(args, s.excludeProjects)
		where += fmt.Sprintf(" AND project <> ALL($%d)", len(args))
	}
	return where, args
}

// claimablePGSessionsWhere is ownedPGSessionsWhere plus the unmarked rows,
// published before ownership tracking, that a push from here would claim.
func (s *Sync) claimablePGSessionsWhere(ownerMarker string, legacyMarkerMachines []string) (string, []any) {
	where, args := s.appendPGProjectScope("sessions", []string{pgOwnerMatchSQL("sessions", "$1", "$2", "$3")},
		[]any{ownerMarker, s.machine, normalizeLegacyMachinesArg(legacyMarkerMachines)})
	return strings.Join(where, " AND "), args
}

// deletePGSessionsWhere deletes the given sessions that match where, along
// with their commit links and vectors, and returns the IDs it deleted.
// uncleared counts deleted sessions whose vectors this role may not remove.
func deletePGSessionsWhere(
	ctx context.Context, tx *sql.Tx, where string, args []any, ids []string,
) (deleted []string, uncleared int, err error) {
	rows, err := tx.QueryContext(ctx,
		"DELETE FROM sessions WHERE "+where+fmt.Sprintf(" AND id = ANY($%d) RETURNING id", len(args)+1),
		append(slices.Clone(args), ids)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		deleted = append(deleted, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links WHERE NOT retained AND session_id = ANY($1)`, deleted); err != nil {
		return nil, 0, err
	}
	cleared, err := clearDeletedSessionVectors(ctx, tx, deleted)
	if err != nil {
		return nil, 0, err
	}
	if !cleared {
		uncleared = len(deleted)
	}
	if err := reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true); err != nil {
		return nil, 0, err
	}
	return deleted, uncleared, nil
}

// clearDeletedSessionVectors removes the vectors of sessions that tx just
// deleted. It reports false when the role has no rights on the vector tables:
// such a role can still push sessions, so the deletes in tx must survive.
func clearDeletedSessionVectors(ctx context.Context, tx *sql.Tx, ids []string) (bool, error) {
	if len(ids) == 0 {
		return true, nil
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT deleted_session_vectors`); err != nil {
		return false, fmt.Errorf("saving session deletes: %w", err)
	}
	err := clearSessionVectorsTx(ctx, tx, ids...)
	if isInsufficientPrivilege(err) {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT deleted_session_vectors`); rollbackErr != nil {
			return false, errors.Join(err, rollbackErr)
		}
		log.Printf("pgsync: cannot clear vectors of %d deleted session(s): %v", len(ids), err)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// deletePGPermanentlyDeletedSessions removes this archive's PostgreSQL copies
// of sessions the user deleted forever. Such a session has no local row for a
// push to list, so every push reads the local exclusions, which survive an
// archive rebuild. It records no PostgreSQL exclusion: another archive may
// still publish its own copy.
func (s *Sync) deletePGPermanentlyDeletedSessions(
	ctx context.Context, ownerMarker string, legacyMarkerMachines []string, result *storage.PushResult,
) error {
	ids, err := s.local.ExcludedSessionIDs(ctx)
	if err != nil {
		return err
	}
	// A deleted thread anchor goes too, even one holding legacy trash scope.
	where, args := s.claimablePGSessionsWhere(ownerMarker, legacyMarkerMachines)
	return db.QueryChunkedSize(ids, pushComparisonBatchSize, func(chunk []string) error {
		tx, err := s.pg.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		aliased, err := queryStrings(ctx, tx, `SELECT session_id FROM session_aliases WHERE alias_id = ANY($1)`, chunk)
		if err != nil {
			return err
		}
		deleted, uncleared, err := deletePGSessionsWhere(ctx, tx, where, args, append(aliased, chunk...))
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		result.DeletedStale += len(deleted)
		result.Vectors.SessionsUncleared += uncleared
		return nil
	})
}

// excludedPGSessionsWhere selects the rows of the excluded projects that a push
// from here would claim. An empty trashed Codex thread stays, because it holds
// the trash state of its pages, which can be in other projects.
func (s *Sync) excludedPGSessionsWhere(ownerMarker string, legacyMarkerMachines []string) (string, []any) {
	return pgOwnerMatchSQL("sessions", "$1", "$2", "$3") + ` AND project = ANY($4) AND NOT (
			deleted_at IS NOT NULL AND id ~ $5
			AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = sessions.id))`,
		[]any{ownerMarker, s.machine, normalizeLegacyMachinesArg(legacyMarkerMachines), s.excludeProjects, codexThreadIDPattern}
}

// pgSessionsInExcludedProjects lists this archive's PostgreSQL sessions in the
// excluded projects. left holds those that are in another project here by now.
func (s *Sync) pgSessionsInExcludedProjects(
	ctx context.Context, ownerMarker string, legacyMarkerMachines []string,
) (excluded, left []string, err error) {
	if len(s.excludeProjects) == 0 {
		return nil, nil, nil
	}
	where, args := s.excludedPGSessionsWhere(ownerMarker, legacyMarkerMachines)
	rows, err := s.pg.QueryContext(ctx, `SELECT id, owner_marker = '' FROM sessions WHERE `+where, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("listing pg sessions of excluded projects: %w", err)
	}
	defer rows.Close()
	var ids []string
	unowned := make(map[string]bool)
	for rows.Next() {
		var id string
		var noOwner bool
		if err := rows.Scan(&id, &noOwner); err != nil {
			return nil, nil, fmt.Errorf("scanning pg session of an excluded project: %w", err)
		}
		ids = append(ids, id)
		if noOwner {
			unowned[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("listing pg sessions of excluded projects: %w", err)
	}
	projects, err := s.local.SessionProjectsByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		project, exists := projects[id]
		switch {
		case exists && !projectFailsFilter(project, s.projects, s.excludeProjects):
			left = append(left, id)
		case !exists && unowned[id]:
			// Another archive can have written this row.
		default:
			excluded = append(excluded, id)
		}
	}
	return excluded, left, nil
}

// deletePGExcludedProjects removes what this archive published about the
// projects that the filter excludes, such as sessions pushed before the project
// was excluded, and returns the IDs of the sessions. An allow list does not
// remove other projects: another push may send them. It runs after publication,
// so that pins of an old Codex thread have moved to its page.
func (s *Sync) deletePGExcludedProjects(
	ctx context.Context, ownerMarker string, legacyMarkerMachines []string, result *storage.PushResult,
) ([]string, error) {
	if len(s.excludeProjects) == 0 {
		return nil, nil
	}
	ids, _, err := s.pgSessionsInExcludedProjects(ctx, ownerMarker, legacyMarkerMachines)
	if err != nil {
		return nil, err
	}
	where, args := s.excludedPGSessionsWhere(ownerMarker, legacyMarkerMachines)
	var removed []string
	err = db.QueryChunkedSize(ids, pushComparisonBatchSize, func(chunk []string) error {
		return s.withRemovalCount(ctx, ownerMarker, func(tx *sql.Tx) (bool, error) {
			// The page still shares the conversation of these threads.
			paged, err := s.codexThreadsWithSharedPage(ctx, tx, chunk)
			if err != nil {
				return false, err
			}
			chunk, err = keepCuratedCodexThreads(ctx, tx, chunk, paged)
			if err != nil {
				return false, err
			}
			deleted, uncleared, err := deletePGSessionsWhere(ctx, tx, where, args, chunk)
			if err != nil {
				return false, err
			}
			// A snapshot can name the project that the session was in before.
			if err := deleteSessionProjectIdentitySnapshotsBySessionID(ctx, tx, s.archiveID, deleted); err != nil {
				return false, err
			}
			removed = append(removed, deleted...)
			result.DeletedStale += len(deleted)
			result.Vectors.SessionsUncleared += uncleared
			return len(deleted) > 0, nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("deleting pg sessions of excluded projects: %w", err)
	}
	// These rows name a project and its folders, and exist without a session too.
	err = s.withRemovalCount(ctx, ownerMarker, func(tx *sql.Tx) (bool, error) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM source_session_project_identity_snapshots snap
			WHERE source_archive_id = $1 AND project = ANY($2)
			AND NOT EXISTS (SELECT 1 FROM sessions WHERE id = snap.source_session_id)`,
			s.archiveID, s.excludeProjects); err != nil {
			return false, err
		}
		var changed bool
		for _, table := range []string{"source_project_identity_observations", "source_worktree_project_mappings"} {
			deleted, err := tx.ExecContext(ctx,
				`DELETE FROM `+table+` WHERE source_archive_id = $1 AND project = ANY($2)`,
				s.archiveID, s.excludeProjects)
			if err != nil {
				return false, err
			}
			n, err := deleted.RowsAffected()
			if err != nil {
				return false, err
			}
			changed = changed || n > 0
		}
		return changed, nil
	})
	if err != nil {
		return nil, fmt.Errorf("deleting pg metadata of excluded projects: %w", err)
	}
	if err := s.effectiveSyncState().SetSyncState(ctx, removalsSeenKey, s.removals); err != nil {
		return nil, fmt.Errorf("recording %s: %w", removalsSeenKey, err)
	}
	return removed, nil
}

// codexThreadsWithSharedPage returns the older Codex threads among ids whose
// content came from the file of a page that this push shares. A thread can still
// have a local row, such as the empty one that keeps its trash state.
func (s *Sync) codexThreadsWithSharedPage(ctx context.Context, tx *sql.Tx, ids []string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, agent, file_path FROM sessions WHERE id = ANY($1) AND file_path IS NOT NULL`, ids)
	if err != nil {
		return nil, fmt.Errorf("listing older Codex threads: %w", err)
	}
	defer rows.Close()
	pages := make(map[string]string)
	for rows.Next() {
		var id, agent, path string
		if err := rows.Scan(&id, &agent, &path); err != nil {
			return nil, fmt.Errorf("scanning older Codex thread: %w", err)
		}
		key := parser.CodexSessionUUIDFromPath(path)
		if key != "" && parser.IsCodexFormatAgent(parser.AgentType(agent)) {
			pages[id] = id[:strings.LastIndex(id, ":")+1] + key
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing older Codex threads: %w", err)
	}
	projects, err := s.local.SessionProjectsByIDs(ctx, slices.Collect(maps.Values(pages)))
	if err != nil {
		return nil, err
	}
	var threads []string
	for id, page := range pages {
		if project, ok := projects[page]; ok && !projectFailsFilter(project, s.projects, s.excludeProjects) {
			threads = append(threads, id)
		}
	}
	return threads, nil
}

// keepCuratedCodexThreads returns ids without the threads that still hold pins,
// stars, or titles, and locks those rows until the transaction ends.
func keepCuratedCodexThreads(ctx context.Context, tx *sql.Tx, ids, threads []string) ([]string, error) {
	kept, err := lockCuratedCodexThreads(ctx, tx, threads)
	if err != nil || len(kept) == 0 {
		return ids, err
	}
	log.Printf("postgres push: kept %d older Codex thread(s) that still hold pins, stars, or titles", len(kept))
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(kept, id) }), nil
}

// withRemovalCount runs remove in a transaction and raises the count under
// removalsPrefix with it when remove reports a deletion.
func (s *Sync) withRemovalCount(
	ctx context.Context, ownerMarker string, remove func(*sql.Tx) (bool, error),
) error {
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	changed, err := remove(tx)
	if err != nil {
		return err
	}
	if !changed {
		return tx.Commit()
	}
	var count int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO sync_metadata (key, value) VALUES ($1, '1')
		ON CONFLICT (key) DO UPDATE SET value = (sync_metadata.value::bigint + 1)::text
		RETURNING value::bigint`, removalsPrefix+ownerMarker).Scan(&count); err != nil {
		return fmt.Errorf("counting removals by project filters: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// A push that ran at the same time can have raised the count too. Then keep
	// the old count, so that the next push starts over.
	if before, _ := strconv.ParseInt(s.removals, 10, 64); count == before+1 {
		s.removals = strconv.FormatInt(count, 10)
	}
	return nil
}

// reconcilePGProjectScopeMoves deletes this archive's PostgreSQL sessions that
// moved to a project outside the filter, and returns their IDs.
func (s *Sync) reconcilePGProjectScopeMoves(
	ctx context.Context,
	ownerMarker string,
	legacyMarkerMachines []string,
	changedSessions []db.Session,
	result *storage.PushResult,
) ([]string, error) {
	if len(changedSessions) == 0 {
		return nil, nil
	}
	localSessions := make(map[string]db.Session, len(changedSessions))
	changedIDs := make([]string, 0, len(changedSessions))
	for _, session := range changedSessions {
		localSessions[session.ID] = session
		changedIDs = append(changedIDs, session.ID)
	}
	rows, err := s.pg.QueryContext(ctx, `
		SELECT id, project
		FROM sessions
		WHERE owner_marker = $1 AND id = ANY($2)`,
		ownerMarker, changedIDs)
	if err != nil {
		return nil, fmt.Errorf(
			"listing changed pg sessions for scope reconciliation: %w", err,
		)
	}
	defer rows.Close()

	staleIDs := []string{}
	var staleSessions []db.Session
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return nil, fmt.Errorf("scanning owned pg session for scope reconciliation: %w", err)
		}
		if !db.ProjectMatchesPushScope(project, s.projects, s.excludeProjects) {
			continue
		}
		if !db.ProjectMatchesPushScope(
			localSessions[id].Project, s.projects, s.excludeProjects,
		) {
			staleIDs = append(staleIDs, id)
			staleSessions = append(staleSessions, localSessions[id])
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating owned pg sessions for scope reconciliation: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(staleIDs) == 0 {
		return nil, nil
	}
	sort.Strings(staleIDs)
	var deleted []string
	err = s.withRemovalCount(ctx, ownerMarker, func(tx *sql.Tx) (bool, error) {
		// A legacy thread can still hold pins for an included page. Transfer
		// them before the out-of-scope thread's deletion cascades to its curation.
		if err := s.migrateCodexPages(ctx, tx, staleSessions, ownerMarker, legacyMarkerMachines); err != nil {
			return false, err
		}
		// Another machine can take over a session after the listing above, so only
		// the rows that this delete removed lose their links and vectors.
		var uncleared int
		var err error
		deleted, uncleared, err = deletePGSessionsWhere(ctx, tx, "owner_marker = $1", []any{ownerMarker}, staleIDs)
		if err != nil {
			return false, fmt.Errorf("deleting pg sessions that moved out of scope: %w", err)
		}
		if err := deleteSessionProjectIdentitySnapshotsBySessionID(ctx, tx, s.archiveID, deleted); err != nil {
			return false, err
		}
		result.Vectors.SessionsUncleared += uncleared
		return len(deleted) > 0, nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconciling project scope: %w", err)
	}
	return deleted, nil
}

// listPGProjectScopeMoveCandidates returns the same incremental sync-marker
// window as the normal push, but without the project filter. A session that
// moves out of scope is absent from the filtered push window, so this bounded
// companion read is what lets reconciliation delete its formerly in-scope PG
// row. An empty watermark is the intentional one-time full-scan path.
func listPGProjectScopeMoveCandidates(
	ctx context.Context,
	local *archivedb.DB,
	lastPush string,
) ([]db.Session, error) {
	return local.ListSessionsForMirrorWindow(ctx, lastPush, nil, nil)
}

func hasPGExcludedSessionID(
	ids []string, excluded map[string]bool,
) bool {
	for _, id := range ids {
		if _, ok := excluded[id]; ok {
			return true
		}
	}
	return false
}

type pgSessionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type pgSessionExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type pgSessionQueryExecer interface {
	pgSessionQueryer
	pgSessionExecer
}

func loadPriorPushedSessionFrictionTx(
	ctx context.Context, tx *sql.Tx, batchIDs []string, batchByID map[string]db.Session,
	comparisons *pushMessageComparison, rewriteTranscripts bool,
) (map[string]bool, map[string]map[friction.FindingSignature]int, error) {
	priorTrashed := map[string]bool{}
	var changedFrictionIDs []string
	if comparisons != nil {
		for _, id := range batchIDs {
			prior, existed := comparisons.Friction[id]
			if !existed {
				continue
			}
			if prior.Trashed {
				priorTrashed[id] = true
				continue
			}
			incoming, ok := batchByID[id]
			if !ok || prior.Count <= 0 {
				continue
			}
			if rewriteTranscripts || incoming.FrictionHash != prior.Hash || incoming.FrictionCount != prior.Count ||
				incoming.FrictionRulesVersion != prior.RulesVersion {
				changedFrictionIDs = append(changedFrictionIDs, id)
			}
		}
	} else {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, deleted_at IS NOT NULL, friction_count, friction_rules_version, friction_hash
			FROM sessions WHERE id = ANY($1)`, batchIDs)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				id           string
				trashed      bool
				count        int
				rulesVersion string
				hash         string
			)
			if err := rows.Scan(&id, &trashed, &count, &rulesVersion, &hash); err != nil {
				return nil, nil, err
			}
			if trashed {
				priorTrashed[id] = true
				continue
			}
			incoming, ok := batchByID[id]
			if !ok || count <= 0 {
				continue
			}
			if rewriteTranscripts || incoming.FrictionHash != hash || incoming.FrictionCount != count ||
				incoming.FrictionRulesVersion != rulesVersion {
				changedFrictionIDs = append(changedFrictionIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	if len(changedFrictionIDs) == 0 {
		return priorTrashed, nil, nil
	}
	priorFindings, err := loadPGFindingSignaturesTx(ctx, tx, changedFrictionIDs)
	if err != nil {
		return nil, nil, err
	}
	return priorTrashed, priorFindings, nil
}

func loadPGFindingSignaturesTx(
	ctx context.Context, tx *sql.Tx, sessionIDs []string,
) (map[string]map[friction.FindingSignature]int, error) {
	var hasTable bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('friction_findings') IS NOT NULL`).Scan(&hasTable); err != nil {
		return nil, err
	}
	if !hasTable {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT session_id, kind, detector, COALESCE(message_ordinal, -1), COALESCE(call_index, -1), tool_name, label, text, evidence
		FROM friction_findings
		WHERE session_id = ANY($1)`, sessionIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[friction.FindingSignature]int, len(sessionIDs))
	for rows.Next() {
		var (
			sid string
			sig friction.FindingSignature
		)
		if err := rows.Scan(&sid, &sig.Kind, &sig.Detector, &sig.MessageOrdinal, &sig.CallIndex,
			&sig.ToolName, &sig.Label, &sig.Text, &sig.Evidence); err != nil {
			return nil, err
		}
		sig = friction.NormalizeFindingSignature(sig)
		if out[sid] == nil {
			out[sid] = map[friction.FindingSignature]int{}
		}
		out[sid][sig]++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// reconcilePGFrictionOnPush scrubs pre-upgrade orphan, trashed, or replaced
// sessions still lingering in PostgreSQL friction digests even when an
// incremental push only touched unrelated sessions. Push roles that lack
// review-table privileges skip cleanly so ingest-only pushes keep working.
func (s *Sync) reconcilePGFrictionOnPush(ctx context.Context) error {
	var hasAnyFrictionState bool
	err := s.pg.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM friction_digests)
		    OR EXISTS (SELECT 1 FROM friction_digest_sessions)
		    OR EXISTS (SELECT 1 FROM friction_digest_skipped_sessions)
		    OR EXISTS (SELECT 1 FROM friction_patterns)
		    OR EXISTS (SELECT 1 FROM friction_findings)
		    OR EXISTS (SELECT 1 FROM insights WHERE type = 'llm_canned' AND kind = 'friction_review')
	`).Scan(&hasAnyFrictionState)
	if err != nil {
		if isUndefinedTable(err) || IsReadOnlyError(err) || isInsufficientPrivilege(err) {
			return nil
		}
		return err
	}
	if !hasAnyFrictionState {
		return nil
	}
	var seatPatterns []friction.SeatPattern
	if s.local != nil {
		seatPatterns = s.local.FrictionSeatPatterns()
	}
	err = reconcilePGFrictionOnDB(ctx, s.pg, s.pg.BeginTx, seatPatterns, false)
	if err != nil && (IsReadOnlyError(err) || isInsufficientPrivilege(err)) {
		return nil
	}
	return err
}

// reconcilePushedSessionReplacedFrictionTx scrubs saved Friction Log digests
// and patterns for any live pushed session whose transcript replacement or
// finding refresh removed or altered a previously stored finding, so deleted
// text cannot remain in PostgreSQL digests or reach Kata.
func reconcilePushedSessionReplacedFrictionTx(
	ctx context.Context, tx *sql.Tx,
	priorFindings map[string]map[friction.FindingSignature]int,
	pushed []db.Session,
	seatPatterns []friction.SeatPattern,
) error {
	if len(pushed) == 0 {
		return nil
	}
	candidateIDs := make([]string, 0, len(pushed))
	for _, sess := range pushed {
		candidateIDs = append(candidateIDs, sess.ID)
	}
	// Sessions that are now trashed were already reconciled by
	// reconcilePushedSessionTrashTogglesTx; only inspect still-live sessions.
	liveIDs, err := queryStrings(ctx, tx,
		`SELECT id FROM sessions WHERE id = ANY($1) AND deleted_at IS NULL`, candidateIDs)
	if err != nil {
		return err
	}
	if len(liveIDs) == 0 {
		return nil
	}
	digestSigs, err := loadPGDigestSignalSignaturesForSessionsTx(ctx, tx, liveIDs)
	if err != nil {
		return err
	}
	checkSet := make(map[string]bool, len(liveIDs))
	for _, id := range liveIDs {
		if len(priorFindings[id]) > 0 || len(digestSigs[id]) > 0 {
			checkSet[id] = true
		}
	}
	if len(checkSet) == 0 {
		return nil
	}
	checkIDs := slices.Sorted(maps.Keys(checkSet))
	currentFindings, err := loadPGCurrentFindingSignaturesTx(ctx, tx, checkIDs)
	if err != nil {
		return err
	}
	replacedSet := map[string]bool{}
	for _, id := range checkIDs {
		if len(priorFindings[id]) == 0 {
			continue
		}
		cur := currentFindings[id]
		for sig, priorCount := range priorFindings[id] {
			if cur[sig] < priorCount {
				replacedSet[id] = true
				break
			}
		}
	}
	for _, id := range friction.StaleSignalSessionIDs(digestSigs, currentFindings) {
		replacedSet[id] = true
	}
	if len(replacedSet) == 0 {
		return nil
	}
	allowed := make(map[string]map[friction.FindingSignature]int, len(replacedSet))
	for id := range replacedSet {
		allowed[id] = currentFindings[id]
	}
	return reconcilePGStaleDigestSignalsTx(ctx, tx, allowed, seatPatterns)
}

func loadPGCurrentFindingSignaturesTx(
	ctx context.Context, tx *sql.Tx, sessionIDs []string,
) (map[string]map[friction.FindingSignature]int, error) {
	var hasTable bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('friction_findings') IS NOT NULL`).Scan(&hasTable); err != nil {
		return nil, err
	}
	if !hasTable {
		return nil, nil
	}
	return loadPGFindingSignatures(ctx, tx, sessionIDs)
}

func loadPGDigestSignalSignaturesForSessionsTx(
	ctx context.Context, tx *sql.Tx, sessionIDs []string,
) (map[string]map[friction.FindingSignature]int, error) {
	var canRead bool
	if err := tx.QueryRowContext(ctx, `
		SELECT to_regclass('friction_digests') IS NOT NULL
		   AND to_regclass('friction_digest_sessions') IS NOT NULL
		   AND COALESCE(
			has_table_privilege(to_regclass('friction_digests'), 'SELECT')
			AND has_table_privilege(to_regclass('friction_digest_sessions'), 'SELECT'),
			false)`).Scan(&canRead); err != nil {
		return nil, err
	}
	if !canRead {
		return nil, nil
	}
	want := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		want[id] = true
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT d.date, d.snapshot_json
		FROM friction_digest_sessions ds
		JOIN friction_digests d ON d.date = ds.date
		WHERE ds.subject_kind = 'session' AND ds.subject_id = ANY($1)`, sessionIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[friction.FindingSignature]int{}
	for rows.Next() {
		var date, raw string
		if err := rows.Scan(&date, &raw); err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "{}" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot([]byte(raw))
		if err != nil {
			return nil, fmt.Errorf("decoding friction digest %s during full push: %w", date, err)
		}
		friction.AccumulateDigestSignalSignatures(out, snap, func(sid string) bool {
			return want[sid]
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// reconcilePushedSessionTrashTogglesTx reconciles Friction Log state for every
// pushed session whose live/trashed state in PostgreSQL changed during the
// batch write, including locally live Codex pages that inherited their parent's
// remote trash scope.
func reconcilePushedSessionTrashTogglesTx(
	ctx context.Context, tx *sql.Tx, priorTrashed map[string]bool, pushed []db.Session,
	seatPatterns []friction.SeatPattern,
) error {
	if len(pushed) == 0 {
		return nil
	}
	checkToggleIDs := make([]string, 0, len(pushed))
	for _, sess := range pushed {
		checkToggleIDs = append(checkToggleIDs, sess.ID)
	}
	nowTrashedList, err := queryStrings(ctx, tx,
		`SELECT id FROM sessions WHERE id = ANY($1) AND deleted_at IS NOT NULL`, checkToggleIDs)
	if err != nil {
		return err
	}
	nowTrashed := make(map[string]bool, len(nowTrashedList))
	for _, id := range nowTrashedList {
		nowTrashed[id] = true
	}
	var toggledIDs []string
	for _, id := range checkToggleIDs {
		if priorTrashed[id] != nowTrashed[id] {
			toggledIDs = append(toggledIDs, id)
		}
	}
	if len(toggledIDs) == 0 {
		return nil
	}
	return reconcilePGFrictionForSessionsWithSeatsTx(ctx, tx, toggledIDs, false, seatPatterns)
}

func deletePGExcludedSessionRows(
	ctx context.Context, pg pgSessionQueryExecer, ids []string,
) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := pg.QueryContext(ctx,
		`DELETE FROM sessions WHERE id = ANY($1) RETURNING id`,
		ids,
	)
	if err != nil {
		return nil, fmt.Errorf("deleting pg excluded session rows: %w", err)
	}
	defer rows.Close()
	var deleted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning pg excluded session row: %w", err)
		}
		deleted = append(deleted, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading pg excluded session rows: %w", err)
	}
	if len(deleted) > 0 {
		if _, err := pg.ExecContext(ctx,
			`DELETE FROM commit_links WHERE NOT retained AND session_id = ANY($1)`,
			deleted,
		); err != nil {
			return nil, fmt.Errorf("clearing commit links for deleted sessions: %w", err)
		}
	}
	return deleted, nil
}

func deletePGSessionIfExcluded(
	ctx context.Context, tx *sql.Tx, sess db.Session,
	markerID, machine string, legacyMarkerMachines []string,
) (bool, error) {
	ids := pgSessionTombstoneIDs(sess)
	excluded, err := readPGExcludedSessionIDs(ctx, tx, slices.Values([]db.Session{sess}), markerID, machine, legacyMarkerMachines)
	if err != nil {
		return false, err
	}
	if len(excluded) == 0 {
		return false, nil
	}
	scoped := true
	for _, isScoped := range excluded {
		if !isScoped {
			scoped = false
			break
		}
	}
	if scoped {
		deleted, err := deletePGScopedExcludedSessionRows(ctx, tx, ids)
		if err != nil {
			return false, err
		}
		return true, reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true)
	}
	if err := insertPGExcludedSessionIDs(ctx, tx, ids); err != nil {
		return false, err
	}
	deleted, err := deletePGExcludedSessionRows(ctx, tx, ids)
	if err != nil {
		return false, err
	}
	if err := reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true); err != nil {
		return false, err
	}
	return true, nil
}

// sessionPushFingerprint builds the change-detection fingerprint for a
// session. pushedMachine is the value pushSession actually writes to PG
// (db.MirroredSessionMachine), not the raw sess.Machine: a "local"/empty sentinel
// row is written under the fallback machine, so the fingerprint must track the
// fallback to force a re-push when s.machine changes.
func sessionPushFingerprint(
	sess db.Session, pushedMachine,
	sourceArchiveID, usageEventFingerprint, ownerMarker,
	dependencyFingerprint string,
) string {
	fields := []string{
		sess.ID,
		sess.Project,
		strconv.FormatBool(sess.ProjectAssigned),
		pushedMachine,
		sourceArchiveID,
		ownerMarker,
		dependencyFingerprint,
		sess.Agent,
		sess.AgentLabel,
		sess.Entrypoint,
		sess.SessionKind,
		db.EncodePRLinks(sess.PRLinks),
		strconv.Itoa(len(sess.Labels)),
		stringValue(sess.FirstMessage),
		stringValue(sess.DisplayName),
		stringValue(sess.SessionName),
		stringValue(sess.StartedAt),
		stringValue(sess.EndedAt),
		stringValue(sess.DeletedAt),
		stringValue(sess.DeletionCause),
		strconv.FormatBool(sess.TrashIncludesCodexPages),
		strconv.Itoa(sess.MessageCount),
		strconv.Itoa(sess.UserMessageCount),
		strconv.FormatBool(sess.IsAutomated),
		strconv.Itoa(sess.TotalOutputTokens),
		strconv.Itoa(sess.PeakContextTokens),
		strconv.FormatBool(sess.HasTotalOutputTokens),
		strconv.FormatBool(sess.HasPeakContextTokens),
		stringValue(sess.ParentSessionID),
		stringValue(sess.ParserParentSessionID),
		sess.RelationshipType,
		db.PersistedParserRelationship(sess),
		strconv.FormatBool(db.SessionRelationshipInferred(sess)),
		strconv.FormatBool(sess.SpawnLinked()),
		stringValue(sess.FilePath),
		stringValue(sess.FileHash),
		sess.CreatedAt,
		strconv.Itoa(sess.ToolFailureSignalCount),
		strconv.Itoa(sess.ToolRetryCount),
		strconv.Itoa(sess.EditChurnCount),
		strconv.Itoa(sess.ConsecutiveFailureMax),
		sess.Outcome,
		sess.OutcomeConfidence,
		sess.EndedWithRole,
		strconv.Itoa(sess.FinalFailureStreak),
		stringValue(sess.SignalsPendingSince),
		strconv.Itoa(sess.CompactionCount),
		strconv.Itoa(sess.MidTaskCompactionCount),
		float64Value(sess.ContextPressureMax),
		intPtrValue(sess.HealthScore),
		stringValue(sess.HealthGrade),
		strconv.FormatBool(sess.HasToolCalls),
		strconv.FormatBool(sess.HasContextData),
		strconv.Itoa(sess.QualitySignalVersion),
		strconv.Itoa(sess.ShortPromptCount),
		strconv.FormatBool(sess.UnstructuredStart),
		strconv.Itoa(sess.MissingSuccessCriteriaCount),
		strconv.Itoa(sess.MissingVerificationCount),
		strconv.Itoa(sess.DuplicatePromptCount),
		strconv.Itoa(sess.NoCodeContextCount),
		strconv.Itoa(sess.RunawayToolLoopCount),
		strconv.Itoa(sess.DataVersion),
		sess.Cwd,
		sess.GitBranch,
		sess.SourceSessionID,
		sess.SourceVersion,
		sess.TranscriptFidelity, sess.GroupKey,
		stringValue(sess.TranscriptRevision),
		strconv.Itoa(sess.ParserMalformedLines),
		strconv.FormatBool(sess.IsTruncated),
		stringValue(sess.TerminationStatus),
		strconv.Itoa(sess.SecretLeakCount),
		sess.SecretsRulesVersion,
	}
	// A session the Friction Log never reviewed keeps the fingerprint it had
	// before friction existed, so upgrading with the setting off does not
	// re-push the archive. Length prefixes keep the two shapes distinct.
	if sess.FrictionCount != 0 || sess.FrictionRulesVersion != "" || sess.FrictionHash != "" {
		fields = append(fields,
			strconv.Itoa(sess.FrictionCount),
			sess.FrictionRulesVersion,
			sess.FrictionHash,
		)
	}
	// Only forks carry a fork source, so other sessions keep their fingerprint.
	if sess.ForkedFromSessionID != "" {
		fields = append(fields, "forked_from", sess.ForkedFromSessionID)
	}
	fields = append(fields, usageEventFingerprint)
	fields = append(fields, sess.Labels...)
	var b strings.Builder
	for _, f := range fields {
		fmt.Fprintf(&b, "%d:%s", len(f), f)
	}
	return b.String()
}

func sameSessionOwner(
	existingOwnerMarker, existingMachine, markerID, pushedMachine string,
	legacyMarkerMachines []string,
) bool {
	if existingOwnerMarker != "" {
		return existingOwnerMarker == markerID
	}
	if existingMachine == "" {
		return true
	}
	if existingMachine == "local" {
		return true
	}
	if slices.Contains(legacyMarkerMachines, existingMachine) {
		return true
	}
	return existingMachine == pushedMachine
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func float64Value(value *float64) string {
	if value == nil {
		return ""
	}
	return fmt.Sprintf("%g", *value)
}

func intPtrValue(value *int) string {
	if value == nil {
		return ""
	}
	return strconv.Itoa(*value)
}

// nilStr converts a nil or empty *string to SQL NULL.
// Sanitizes before checking emptiness so strings like "\x00"
// that reduce to "" are correctly returned as NULL.
func nilStr(s *string) any {
	if s == nil {
		return nil
	}
	v := sanitizePG(*s)
	if v == "" {
		return nil
	}
	return v
}

// optionalSQLiteTimestamp converts an empty SQLite timestamp to SQL NULL and
// rejects non-empty values that would otherwise be silently mirrored as NULL.
func optionalSQLiteTimestamp(value string) (any, error) {
	if value == "" {
		return nil, nil
	}
	t, ok := ParseSQLiteTimestamp(value)
	if !ok {
		return nil, fmt.Errorf("invalid SQLite timestamp %q", value)
	}
	return t, nil
}

// pushSession upserts a single session into PG.
// Local file metadata remains SQLite-only. The file hash is copied into the
// backend-neutral transcript_revision column so PG readers can observe
// transcript content changes without depending on local sync metadata.
func (s *Sync) pushSession(
	ctx context.Context, tx *sql.Tx, sess db.Session, markerID string,
	legacyMarkerMachines []string,
) error {
	externalParent, err := s.externalParent(ctx, sess.ID)
	if err != nil {
		return err
	}
	receivedByPush, err := s.receivedByPush(ctx, sess.ID)
	if err != nil {
		return err
	}
	return writePGSession(ctx, tx, sess, markerID, legacyMarkerMachines, pgSessionWriteOptions{
		ExternalParent: externalParent, ReceivedByPush: receivedByPush,
		Machine: s.machine, ArchiveID: s.archiveID, DatabaseGeneration: s.databaseGeneration, UsageOnly: s.local.ArchiveContent().UsageOnly(),
	})
}

func (s *Sync) receivedByPush(ctx context.Context, id string) (bool, error) {
	if s.local == nil {
		return false, nil
	}
	pushed, err := s.local.SessionPushReservations(ctx, []string{id})
	if err != nil {
		return false, fmt.Errorf("reading session push receipt for %s: %w", id, err)
	}
	return pushed[id], nil
}

func (s *Sync) externalParent(ctx context.Context, id string) (string, error) {
	if s.local == nil {
		return "", nil
	}
	link, err := s.local.GetSessionExternalParent(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading external parent for %s: %w", id, err)
	}
	return link.ParentSessionID, nil
}

type pgSessionWriteOptions struct {
	ExternalParent string
	// ReceivedByPush marks a transcript another archive pushed here. Its tool
	// calls only name other sessions; they never show that it launched them.
	ReceivedByPush     bool
	Machine, ArchiveID string
	DatabaseGeneration string
	UsageOnly          bool
	SkipAliases        bool
	// InsertOnly leaves an existing row unchanged, so the upsert affects no
	// rows unless it creates the session.
	InsertOnly bool
}

// pgSessionUpsert builds the guarded upsert that writes one session row.
func pgSessionUpsert(sess db.Session, markerID string, legacyMarkerMachines []string, options pgSessionWriteOptions) (string, []any, error) {
	// Read provenance before normalization replaces RelationshipType, which
	// the fallback for sessions without stored provenance derives it from.
	parserRelationship := db.PersistedParserRelationship(sess)
	relationshipInferred := db.SessionRelationshipInferred(sess)
	sess.RelationshipType = db.SessionRelationship(sess)
	createdAt, ok := ParseSQLiteTimestamp(sess.CreatedAt)
	if !ok {
		return "", nil, fmt.Errorf(
			"parsing session %s created_at: invalid SQLite timestamp %q",
			sess.ID, sess.CreatedAt,
		)
	}
	startedAt, err := optionalSQLiteTimestamp(stringValue(sess.StartedAt))
	if err != nil {
		return "", nil, fmt.Errorf("parsing session %s started_at: %w", sess.ID, err)
	}
	endedAt, err := optionalSQLiteTimestamp(stringValue(sess.EndedAt))
	if err != nil {
		return "", nil, fmt.Errorf("parsing session %s ended_at: %w", sess.ID, err)
	}
	deletedAt, err := optionalSQLiteTimestamp(stringValue(sess.DeletedAt))
	if err != nil {
		return "", nil, fmt.Errorf("parsing session %s deleted_at: %w", sess.ID, err)
	}
	isAutomated := sess.IsAutomated
	pushedMachine := db.MirroredSessionMachine(sess, options.Machine)
	if legacyMarkerMachines == nil {
		legacyMarkerMachines = []string{}
	}
	legacyMarkerMachinesJSON, err := json.Marshal(legacyMarkerMachines)
	if err != nil {
		return "", nil, fmt.Errorf("encoding legacy marker machines: %w", err)
	}
	query := `
		WITH candidate AS (
			SELECT $1::text AS id, $2::text AS machine, $3::text AS owner_marker, $5::text AS agent
		), excluded_session AS (
			SELECT scope.id FROM excluded_sessions scope CROSS JOIN candidate
			WHERE scope.id = candidate.id OR (scope.include_codex_pages
				AND left(right(candidate.id, 37), 1) = '_' AND scope.id = left(candidate.id, -37)
				AND (scope.agent IS NULL OR scope.agent = candidate.agent)
				AND (` + pgCodexScopeOwnerMatchSQL + `
					OR (scope.owner_marker = '' AND scope.machine IN (SELECT jsonb_array_elements_text($69::jsonb)))))
		), inherited_trash AS (
			SELECT deleted_at FROM sessions
			WHERE id = left($1, -37) AND left(right($1, 37), 1) = '_'
			  AND agent = $5 AND provenance_kind = 'legacy'
			  AND trash_includes_codex_pages AND deleted_at IS NOT NULL
			  AND (owner_marker = $3 OR (owner_marker = '' AND (
				machine = $2 OR machine IN ('', 'local')
				OR machine IN (SELECT jsonb_array_elements_text($69::jsonb)))))
		)
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent,
			first_message, display_name, source_display_name,
			session_name, created_at, started_at, ended_at,
			deleted_at, source_deleted_at, deletion_cause,
			message_count, user_message_count,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens,
			is_automated, data_version,
			cwd, git_branch, source_session_id,
			source_version, parser_malformed_lines,
			is_truncated, termination_status,
			parent_session_id, parser_parent_session_id, relationship_type, external_parent_session_id,
			tool_failure_signal_count, tool_retry_count,
			edit_churn_count, consecutive_failure_max,
			outcome, outcome_confidence,
			ended_with_role, final_failure_streak,
			signals_pending_since,
			compaction_count, mid_task_compaction_count,
			context_pressure_max,
			health_score, health_grade,
			has_tool_calls, has_context_data,
			secret_leak_count, secrets_rules_version,
			quality_signal_version,
			short_prompt_count, unstructured_start,
			missing_success_criteria_count,
			missing_verification_count, duplicate_prompt_count,
			no_code_context_count, runaway_tool_loop_count,
			transcript_fidelity, transcript_revision,
			agent_label, entrypoint, session_kind,
			source_archive_id, source_database_generation, file_path,
			project_assigned, prompt_evidence_discarded, group_key,
			trash_includes_codex_pages, source_trash_includes_codex_pages,
			pr_links, labels,
			friction_count, friction_rules_version, friction_hash,
			parser_relationship_type, relationship_inferred, spawn_linked, received_by_push,
			forked_from_session_id,
			updated_at
			)
			SELECT
				$1, $2, $3, $4, $5, $6, $7, $8,
				$9, $10, $11, $12,
				COALESCE($13, (SELECT deleted_at FROM inherited_trash)), $14, $15,
				$16, $17, $18, $19,
				$20, $21, $22, $23,
				$24, $25, $26, $27, $28, $29, $30,
				$31, $32, $33, NULLIF($78, ''),
				$34, $35, $36, $37,
				$38, $39, $40, $41,
				$42,
				$43, $44,
				$45,
				$46, $47, $48, $49,
				$50, $51,
				$52, $53, $54, $55, $56, $57, $58, $59, $60, $61,
				$62, $63, $64, $65, $66, $67, $68,
				$70, $71, $72, $72, $73, $74::text[], $75, $76, $77,
				$80, $81, $82, $83, $84, NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM excluded_session
			)
			ON CONFLICT (id) DO UPDATE SET
			machine = EXCLUDED.machine,
			owner_marker = EXCLUDED.owner_marker,
			project = EXCLUDED.project,
			agent = EXCLUDED.agent,
			agent_label = EXCLUDED.agent_label,
			entrypoint = EXCLUDED.entrypoint,
			session_kind = EXCLUDED.session_kind,
			pr_links = EXCLUDED.pr_links,
			labels = EXCLUDED.labels,
			source_archive_id = EXCLUDED.source_archive_id,
			source_database_generation = EXCLUDED.source_database_generation,
			file_path = EXCLUDED.file_path,
			project_assigned = EXCLUDED.project_assigned,
			first_message = EXCLUDED.first_message,
			display_name = CASE
				WHEN EXCLUDED.prompt_evidence_discarded THEN NULL
				WHEN sessions.display_name IS DISTINCT FROM
					sessions.source_display_name THEN sessions.display_name
				ELSE EXCLUDED.display_name
			END,
			source_display_name = CASE
				WHEN EXCLUDED.prompt_evidence_discarded THEN NULL
				ELSE EXCLUDED.display_name
			END,
			session_name = CASE
				WHEN EXCLUDED.prompt_evidence_discarded THEN NULL
				ELSE EXCLUDED.session_name
			END,
			created_at = EXCLUDED.created_at,
			started_at = EXCLUDED.started_at,
			ended_at = EXCLUDED.ended_at,
			deleted_at = CASE
				WHEN sessions.deleted_at IS DISTINCT FROM
					sessions.source_deleted_at THEN sessions.deleted_at
				ELSE EXCLUDED.deleted_at
			END,
			deletion_cause = CASE
				WHEN sessions.deleted_at IS DISTINCT FROM
					sessions.source_deleted_at THEN sessions.deletion_cause
				ELSE EXCLUDED.deletion_cause
			END,
			source_deleted_at = EXCLUDED.source_deleted_at,
			trash_includes_codex_pages = CASE
				WHEN sessions.deleted_at IS DISTINCT FROM sessions.source_deleted_at
					OR sessions.trash_includes_codex_pages IS DISTINCT FROM
						sessions.source_trash_includes_codex_pages
				THEN sessions.trash_includes_codex_pages
				ELSE EXCLUDED.trash_includes_codex_pages
			END,
			source_trash_includes_codex_pages = EXCLUDED.trash_includes_codex_pages,
			message_count = EXCLUDED.message_count,
			user_message_count = EXCLUDED.user_message_count,
			total_output_tokens = EXCLUDED.total_output_tokens,
			peak_context_tokens = EXCLUDED.peak_context_tokens,
			has_total_output_tokens = EXCLUDED.has_total_output_tokens,
			has_peak_context_tokens = EXCLUDED.has_peak_context_tokens,
			is_automated = EXCLUDED.is_automated,
			prompt_evidence_discarded = EXCLUDED.prompt_evidence_discarded,
			data_version = EXCLUDED.data_version,
			cwd = EXCLUDED.cwd,
			git_branch = EXCLUDED.git_branch,
			source_session_id = EXCLUDED.source_session_id,
			forked_from_session_id = EXCLUDED.forked_from_session_id,
			source_version = EXCLUDED.source_version,
			group_key = EXCLUDED.group_key,
			transcript_fidelity = EXCLUDED.transcript_fidelity,
			transcript_revision = EXCLUDED.transcript_revision,
			parser_malformed_lines = EXCLUDED.parser_malformed_lines,
			is_truncated = EXCLUDED.is_truncated,
			termination_status = EXCLUDED.termination_status,
			parent_session_id = EXCLUDED.parent_session_id,
			parser_parent_session_id = EXCLUDED.parser_parent_session_id,
			external_parent_session_id = EXCLUDED.external_parent_session_id,
			relationship_type = EXCLUDED.relationship_type,
			parser_relationship_type = EXCLUDED.parser_relationship_type,
			relationship_inferred = EXCLUDED.relationship_inferred,
			spawn_linked = EXCLUDED.spawn_linked,
			received_by_push = EXCLUDED.received_by_push,
			tool_failure_signal_count = EXCLUDED.tool_failure_signal_count,
			tool_retry_count = EXCLUDED.tool_retry_count,
			edit_churn_count = EXCLUDED.edit_churn_count,
			consecutive_failure_max = EXCLUDED.consecutive_failure_max,
			outcome = EXCLUDED.outcome,
			outcome_confidence = EXCLUDED.outcome_confidence,
			ended_with_role = EXCLUDED.ended_with_role,
			final_failure_streak = EXCLUDED.final_failure_streak,
			signals_pending_since = EXCLUDED.signals_pending_since,
			compaction_count = EXCLUDED.compaction_count,
			mid_task_compaction_count = EXCLUDED.mid_task_compaction_count,
			context_pressure_max = EXCLUDED.context_pressure_max,
			health_score = EXCLUDED.health_score,
			health_grade = EXCLUDED.health_grade,
			has_tool_calls = EXCLUDED.has_tool_calls,
			has_context_data = EXCLUDED.has_context_data,
			secret_leak_count = EXCLUDED.secret_leak_count,
			secrets_rules_version = EXCLUDED.secrets_rules_version,
			friction_count = EXCLUDED.friction_count,
			friction_rules_version = EXCLUDED.friction_rules_version,
			friction_hash = EXCLUDED.friction_hash,
			quality_signal_version = EXCLUDED.quality_signal_version,
			short_prompt_count = EXCLUDED.short_prompt_count,
			unstructured_start = EXCLUDED.unstructured_start,
			missing_success_criteria_count = EXCLUDED.missing_success_criteria_count,
			missing_verification_count = EXCLUDED.missing_verification_count,
			duplicate_prompt_count = EXCLUDED.duplicate_prompt_count,
			no_code_context_count = EXCLUDED.no_code_context_count,
			runaway_tool_loop_count = EXCLUDED.runaway_tool_loop_count,
			updated_at = NOW()
		WHERE ((
				sessions.owner_marker = ''
				AND (sessions.machine = EXCLUDED.machine
					OR sessions.machine = 'local'
					OR sessions.machine = ''
					OR sessions.machine IN (
						SELECT jsonb_array_elements_text($69::jsonb)
					))
			)
			OR sessions.owner_marker = EXCLUDED.owner_marker)
			AND NOT EXISTS (
				SELECT 1 FROM excluded_session
			)
			AND NOT $79::boolean
			AND (
			sessions.machine IS DISTINCT FROM EXCLUDED.machine
			OR sessions.owner_marker IS DISTINCT FROM EXCLUDED.owner_marker
			OR sessions.project IS DISTINCT FROM EXCLUDED.project
			OR sessions.agent IS DISTINCT FROM EXCLUDED.agent
			OR sessions.agent_label IS DISTINCT FROM EXCLUDED.agent_label
			OR sessions.entrypoint IS DISTINCT FROM EXCLUDED.entrypoint
			OR sessions.session_kind IS DISTINCT FROM EXCLUDED.session_kind
			OR sessions.pr_links IS DISTINCT FROM EXCLUDED.pr_links
			OR sessions.labels IS DISTINCT FROM EXCLUDED.labels
			OR sessions.source_archive_id IS DISTINCT FROM EXCLUDED.source_archive_id
			OR sessions.source_database_generation IS DISTINCT FROM
				EXCLUDED.source_database_generation
			OR sessions.file_path IS DISTINCT FROM EXCLUDED.file_path
			OR sessions.project_assigned IS DISTINCT FROM EXCLUDED.project_assigned
			OR sessions.first_message IS DISTINCT FROM EXCLUDED.first_message
			OR (EXCLUDED.prompt_evidence_discarded AND (
				sessions.display_name IS NOT NULL OR
				sessions.source_display_name IS NOT NULL OR
				sessions.session_name IS NOT NULL))
			OR sessions.source_display_name IS DISTINCT FROM EXCLUDED.display_name
			OR sessions.session_name IS DISTINCT FROM EXCLUDED.session_name
			OR sessions.created_at IS DISTINCT FROM EXCLUDED.created_at
			OR sessions.started_at IS DISTINCT FROM EXCLUDED.started_at
			OR sessions.ended_at IS DISTINCT FROM EXCLUDED.ended_at
			OR sessions.source_deleted_at IS DISTINCT FROM EXCLUDED.source_deleted_at
			OR (sessions.deleted_at IS NOT DISTINCT FROM sessions.source_deleted_at
				AND sessions.deleted_at IS DISTINCT FROM EXCLUDED.deleted_at)
			OR sessions.source_trash_includes_codex_pages IS DISTINCT FROM EXCLUDED.trash_includes_codex_pages
			OR sessions.deletion_cause IS DISTINCT FROM EXCLUDED.deletion_cause
			OR sessions.message_count IS DISTINCT FROM EXCLUDED.message_count
			OR sessions.user_message_count IS DISTINCT FROM EXCLUDED.user_message_count
			OR sessions.total_output_tokens IS DISTINCT FROM EXCLUDED.total_output_tokens
			OR sessions.peak_context_tokens IS DISTINCT FROM EXCLUDED.peak_context_tokens
			OR sessions.has_total_output_tokens IS DISTINCT FROM EXCLUDED.has_total_output_tokens
			OR sessions.has_peak_context_tokens IS DISTINCT FROM EXCLUDED.has_peak_context_tokens
			OR sessions.prompt_evidence_discarded IS DISTINCT FROM EXCLUDED.prompt_evidence_discarded
			OR sessions.is_automated IS DISTINCT FROM EXCLUDED.is_automated
			OR sessions.data_version IS DISTINCT FROM EXCLUDED.data_version
			OR sessions.cwd IS DISTINCT FROM EXCLUDED.cwd
			OR sessions.git_branch IS DISTINCT FROM EXCLUDED.git_branch
			OR sessions.source_session_id IS DISTINCT FROM EXCLUDED.source_session_id
			OR sessions.forked_from_session_id IS DISTINCT FROM EXCLUDED.forked_from_session_id
			OR sessions.source_version IS DISTINCT FROM EXCLUDED.source_version
			OR sessions.group_key IS DISTINCT FROM EXCLUDED.group_key
			OR sessions.transcript_fidelity IS DISTINCT FROM EXCLUDED.transcript_fidelity
			OR sessions.transcript_revision IS DISTINCT FROM EXCLUDED.transcript_revision
			OR sessions.parser_malformed_lines IS DISTINCT FROM EXCLUDED.parser_malformed_lines
			OR sessions.is_truncated IS DISTINCT FROM EXCLUDED.is_truncated
			OR sessions.termination_status IS DISTINCT FROM EXCLUDED.termination_status
			OR sessions.parent_session_id IS DISTINCT FROM EXCLUDED.parent_session_id
			OR sessions.parser_parent_session_id IS DISTINCT FROM EXCLUDED.parser_parent_session_id
			OR sessions.external_parent_session_id IS DISTINCT FROM EXCLUDED.external_parent_session_id
			OR sessions.relationship_type IS DISTINCT FROM EXCLUDED.relationship_type
			OR sessions.parser_relationship_type IS DISTINCT FROM EXCLUDED.parser_relationship_type
			OR sessions.relationship_inferred IS DISTINCT FROM EXCLUDED.relationship_inferred
			OR sessions.spawn_linked IS DISTINCT FROM EXCLUDED.spawn_linked
			OR sessions.received_by_push IS DISTINCT FROM EXCLUDED.received_by_push
			OR sessions.tool_failure_signal_count IS DISTINCT FROM EXCLUDED.tool_failure_signal_count
			OR sessions.tool_retry_count IS DISTINCT FROM EXCLUDED.tool_retry_count
			OR sessions.edit_churn_count IS DISTINCT FROM EXCLUDED.edit_churn_count
			OR sessions.consecutive_failure_max IS DISTINCT FROM EXCLUDED.consecutive_failure_max
			OR sessions.outcome IS DISTINCT FROM EXCLUDED.outcome
			OR sessions.outcome_confidence IS DISTINCT FROM EXCLUDED.outcome_confidence
			OR sessions.ended_with_role IS DISTINCT FROM EXCLUDED.ended_with_role
			OR sessions.final_failure_streak IS DISTINCT FROM EXCLUDED.final_failure_streak
			OR sessions.signals_pending_since IS DISTINCT FROM EXCLUDED.signals_pending_since
			OR sessions.compaction_count IS DISTINCT FROM EXCLUDED.compaction_count
			OR sessions.mid_task_compaction_count IS DISTINCT FROM EXCLUDED.mid_task_compaction_count
			OR sessions.context_pressure_max IS DISTINCT FROM EXCLUDED.context_pressure_max
			OR sessions.health_score IS DISTINCT FROM EXCLUDED.health_score
			OR sessions.health_grade IS DISTINCT FROM EXCLUDED.health_grade
			OR sessions.has_tool_calls IS DISTINCT FROM EXCLUDED.has_tool_calls
			OR sessions.has_context_data IS DISTINCT FROM EXCLUDED.has_context_data
			OR sessions.secret_leak_count IS DISTINCT FROM EXCLUDED.secret_leak_count
			OR sessions.secrets_rules_version IS DISTINCT FROM EXCLUDED.secrets_rules_version
			OR sessions.friction_count IS DISTINCT FROM EXCLUDED.friction_count
			OR sessions.friction_rules_version IS DISTINCT FROM EXCLUDED.friction_rules_version
			OR sessions.friction_hash IS DISTINCT FROM EXCLUDED.friction_hash
			OR sessions.quality_signal_version IS DISTINCT FROM EXCLUDED.quality_signal_version
			OR sessions.short_prompt_count IS DISTINCT FROM EXCLUDED.short_prompt_count
			OR sessions.unstructured_start IS DISTINCT FROM EXCLUDED.unstructured_start
			OR sessions.missing_success_criteria_count IS DISTINCT FROM EXCLUDED.missing_success_criteria_count
			OR sessions.missing_verification_count IS DISTINCT FROM EXCLUDED.missing_verification_count
			OR sessions.duplicate_prompt_count IS DISTINCT FROM EXCLUDED.duplicate_prompt_count
			OR sessions.no_code_context_count IS DISTINCT FROM EXCLUDED.no_code_context_count
			OR sessions.runaway_tool_loop_count IS DISTINCT FROM EXCLUDED.runaway_tool_loop_count)`
	args := []any{
		sess.ID, pushedMachine, markerID,
		sanitizePG(sess.Project),
		sess.Agent,
		nilStr(sess.FirstMessage),
		nilStr(sess.DisplayName),
		nilStr(sess.DisplayName),
		nilStr(sess.SessionName),
		createdAt,
		startedAt,
		endedAt,
		deletedAt,
		deletedAt,
		nilStr(sess.DeletionCause),
		sess.MessageCount, sess.UserMessageCount,
		sess.TotalOutputTokens, sess.PeakContextTokens,
		sess.HasTotalOutputTokens, sess.HasPeakContextTokens,
		isAutomated, sess.DataVersion,
		sanitizePG(sess.Cwd), sanitizePG(sess.GitBranch),
		sanitizePG(sess.SourceSessionID),
		sanitizePG(sess.SourceVersion),
		sess.ParserMalformedLines,
		sess.IsTruncated, nilStr(sess.TerminationStatus),
		nilStr(sess.ParentSessionID),
		nilStr(sess.ParserParentSessionID),
		sess.RelationshipType,
		sess.ToolFailureSignalCount, sess.ToolRetryCount,
		sess.EditChurnCount, sess.ConsecutiveFailureMax,
		sess.Outcome, sess.OutcomeConfidence,
		sanitizePG(sess.EndedWithRole), sess.FinalFailureStreak,
		nilStr(sess.SignalsPendingSince),
		sess.CompactionCount, sess.MidTaskCompactionCount,
		sess.ContextPressureMax,
		sess.HealthScore, nilStr(sess.HealthGrade),
		sess.HasToolCalls, sess.HasContextData,
		sess.SecretLeakCount, sess.SecretsRulesVersion,
		sess.QualitySignalVersion,
		sess.ShortPromptCount, sess.UnstructuredStart,
		sess.MissingSuccessCriteriaCount,
		sess.MissingVerificationCount, sess.DuplicatePromptCount,
		sess.NoCodeContextCount, sess.RunawayToolLoopCount,
		sanitizePG(sess.TranscriptFidelity),
		db.TranscriptRevisionValue(sess.TranscriptRevision),
		sanitizePG(sess.AgentLabel),
		sanitizePG(sess.Entrypoint),
		sanitizePG(sess.SessionKind),
		options.ArchiveID,
		options.DatabaseGeneration,
		sess.FilePath,
		sess.ProjectAssigned,
		string(legacyMarkerMachinesJSON),
		options.UsageOnly,
		sanitizePG(sess.GroupKey),
		sess.TrashIncludesCodexPages,
		db.EncodePRLinks(sess.PRLinks),
		db.LabelsArg(sess.Labels),
		sess.FrictionCount, sess.FrictionRulesVersion, sess.FrictionHash,
		sanitizePG(options.ExternalParent),
		options.InsertOnly,
		parserRelationship, relationshipInferred, sess.SpawnLinked(),
		options.ReceivedByPush,
		sanitizePG(sess.ForkedFromSessionID),
	}
	return query, args, nil
}

// writePGSession is the shared transaction-owned row kernel. Mirror ownership
// is passed explicitly; it never reads the source archive or global pool.
func writePGSession(ctx context.Context, tx *sql.Tx, sess db.Session, markerID string, legacyMarkerMachines []string, options pgSessionWriteOptions) error {
	query, args, err := pgSessionUpsert(sess, markerID, legacyMarkerMachines, options)
	if err != nil {
		return err
	}
	pushedMachine := db.MirroredSessionMachine(sess, options.Machine)
	var existingMachine sql.NullString
	var existingOwnerMarker sql.NullString
	checkErr := tx.QueryRowContext(ctx,
		`SELECT machine, owner_marker FROM sessions WHERE id = $1`, sess.ID,
	).Scan(&existingMachine, &existingOwnerMarker)
	if checkErr != nil && !errors.Is(checkErr, sql.ErrNoRows) {
		return fmt.Errorf("checking session ownership %s: %w", sess.ID, checkErr)
	}
	if checkErr == nil && !sameSessionOwner(
		existingOwnerMarker.String,
		existingMachine.String,
		markerID,
		pushedMachine,
		legacyMarkerMachines,
	) {
		log.Printf(
			"pgsync: session %s: skipping — already owned by machine %q, "+
				"this pusher is %q; sync from the origin machine to update",
			sess.ID, existingMachine.String, pushedMachine,
		)
		return errSessionOwnershipConflict
	}
	if legacyMarkerMachines == nil {
		legacyMarkerMachines = []string{}
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if rowsAffected, rowsErr := result.RowsAffected(); rowsErr == nil && rowsAffected == 0 {
		excluded, excludedErr := deletePGSessionIfExcluded(ctx, tx, sess, markerID, options.Machine, legacyMarkerMachines)
		if excludedErr != nil {
			return excludedErr
		}
		if excluded {
			return errSessionExcluded
		}
		refreshErr := tx.QueryRowContext(ctx,
			`SELECT machine, owner_marker FROM sessions WHERE id = $1`, sess.ID,
		).Scan(&existingMachine, &existingOwnerMarker)
		if refreshErr != nil {
			// The guarded upsert changed no rows and we cannot
			// re-read the current owner, so we cannot prove this
			// pusher owns the session. Surface the error instead of
			// reporting a blocked write as success, so the caller's
			// retry path handles it rather than pushing messages for
			// a row this pusher did not write.
			return fmt.Errorf(
				"re-reading session %s ownership after blocked upsert: %w",
				sess.ID, refreshErr,
			)
		}
		if !sameSessionOwner(
			existingOwnerMarker.String, existingMachine.String,
			markerID, pushedMachine, legacyMarkerMachines,
		) {
			log.Printf(
				"pgsync: session %s: skipping — already owned by machine %q, this pusher is %q; sync from the origin machine to update",
				sess.ID, existingMachine.String, pushedMachine,
			)
			return errSessionOwnershipConflict
		}
	} else {
		excluded, excludedErr := deletePGSessionIfExcluded(ctx, tx, sess, markerID, options.Machine, legacyMarkerMachines)
		if excludedErr != nil {
			return excludedErr
		}
		if excluded {
			return errSessionExcluded
		}
	}
	if options.UsageOnly {
		if err := clearSessionVectorsTx(ctx, tx, sess.ID); err != nil {
			return err
		}
	}
	if !options.SkipAliases {
		if err := replacePGSessionAliases(ctx, tx, sess); err != nil {
			return err
		}
	}
	return nil
}

// pushMessages replaces a session's changed transcript suffix in PG, or the
// whole transcript when rewriteTranscripts is set. It returns the inserted
// count and whether transcript or usage changes need a session version
// refresh.
func (s *Sync) pushMessages(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	rewriteTranscripts bool,
	sessionUsageFingerprints map[string]string,
	comparisons *pushMessageComparison,
) (count int, changed bool, err error) {
	snapshot, err := s.local.BeginMessageSnapshot(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("%w: %w", errLocalPushRead, err)
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	if s.afterMessageSnapshot != nil {
		s.afterMessageSnapshot()
	}
	defer func() {
		if err == nil && changed {
			// Every caller must publish message changes to read-mode watchers.
			_, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = NOW() WHERE id = $1`, sessionID)
			if err != nil {
				err = fmt.Errorf("bumping message session version: %w", err)
			}
		}
	}()
	boundary := 0
	usageChanged := true
	if !rewriteTranscripts {
		if comparisons == nil {
			comparisons, err = readPushSessionMessageComparisons(ctx, tx, []string{sessionID}, false)
			if err != nil {
				return 0, false, fmt.Errorf("reading pg message comparison: %w", err)
			}
		}
		var transcriptChanged bool
		boundary, transcriptChanged, err = pushSuffixBoundary(ctx, snapshot, sessionID, comparisons.messageFields(sessionID))
		if err != nil {
			return 0, false, fmt.Errorf("%w: %w", errLocalPushRead, err)
		}
		usageFP, known := sessionUsageFingerprints[sessionID]
		if !known {
			usageFP, err = localUsageEventPGFingerprint(ctx, snapshot, sessionID)
			if err != nil {
				return 0, false, fmt.Errorf("%w: %w", errLocalPushRead, err)
			}
		}
		usageChanged = usageFP != comparisons.UsageEventFingerprint[sessionID]
		if !transcriptChanged {
			if usageChanged {
				usageChanged, err = replaceUsageEvents(ctx, tx, snapshot, sessionID)
			}
			return 0, usageChanged, err
		}
	}
	if err := lockPinnedMessagesSession(ctx, tx, sessionID); err != nil {
		return 0, false, err
	}
	savedPins, err := snapshotPinnedMessages(ctx, tx, sessionID, boundary)
	if err != nil {
		return 0, false, err
	}
	if err := identifyLegacyVSCodePinnedReplies(ctx, tx, sessionID, savedPins, snapshot); err != nil {
		return 0, false, err
	}

	if usageChanged {
		usageChanged, err = replaceUsageEvents(ctx, tx, snapshot, sessionID)
		if err != nil {
			return 0, false, err
		}
	}
	count, changed, err = s.copySessionMessages(ctx, tx, sessionID, snapshot, boundary)
	if err != nil {
		return count, false, err
	}
	if err := restorePinnedMessages(ctx, tx, sessionID, savedPins); err != nil {
		return count, false, err
	}
	return count, changed || usageChanged, nil
}

// copySessionMessages replaces a session's changed suffix of messages, tool calls,
// and tool result events with the local transcript. It reads every page from
// one SQLite snapshot. Local sync keeps writing during a push, and a rewrite
// between two page reads could move a pinned message into a range already
// copied, so restoring the pins would drop that pin. Messages that arrive
// after the snapshot go out with the next push.
func (s *Sync) copySessionMessages(
	ctx context.Context, tx pgSessionExecer, sessionID string, snapshot *db.MessageSnapshot, boundary int,
) (count int, changed bool, err error) {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM tool_result_events
		WHERE session_id = $1 AND tool_call_message_ordinal >= $2
	`, sessionID, boundary); err != nil {
		return 0, false, fmt.Errorf(
			"deleting pg tool_result_events: %w", err,
		)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM tool_calls
		WHERE session_id = $1 AND message_ordinal >= $2
	`, sessionID, boundary); err != nil {
		return 0, false, fmt.Errorf(
			"deleting pg tool_calls: %w", err,
		)
	}
	deleted, err := tx.ExecContext(ctx, `
		DELETE FROM messages
		WHERE session_id = $1 AND ordinal >= $2
	`, sessionID, boundary)
	if err != nil {
		return 0, false, fmt.Errorf(
			"deleting pg messages: %w", err,
		)
	}
	deletedCount, err := deleted.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("counting deleted pg messages: %w", err)
	}
	startOrdinal := boundary
	for {
		msgs, err := snapshot.GetMessages(
			ctx, sessionID, startOrdinal,
			db.MaxMessageLimit, true,
		)
		if err != nil {
			return count, false, fmt.Errorf(
				"reading local messages: %w", err,
			)
		}
		if len(msgs) == 0 {
			break
		}

		nextOrdinal := msgs[len(msgs)-1].Ordinal + 1
		if nextOrdinal <= startOrdinal {
			return count, false, fmt.Errorf(
				"pushMessages %s: ordinal did not "+
					"advance (start=%d, last=%d)",
				sessionID, startOrdinal,
				msgs[len(msgs)-1].Ordinal,
			)
		}

		if err := bulkInsertMessages(
			ctx, tx, sessionID, msgs,
		); err != nil {
			return count, false, err
		}
		if err := bulkInsertToolCalls(
			ctx, tx, sessionID, msgs,
		); err != nil {
			return count, false, err
		}
		if err := bulkInsertToolResultEvents(
			ctx, tx, sessionID, msgs,
		); err != nil {
			return count, false, err
		}
		count += len(msgs)
		startOrdinal = nextOrdinal
		if s.afterMessagePage != nil {
			s.afterMessagePage()
		}
	}
	return count, count > 0 || deletedCount > 0, nil
}

// replaceUsageEvents replaces a session's usage_events in PG with the
// current local set. Usage events are synced independently of transcript
// messages because a session can have token/cost accounting with no
// messages at all (e.g. a hermes state.db-only session).
// It reports whether any rows were deleted or inserted.
func replaceUsageEvents(
	ctx context.Context, tx pgSessionExecer, snapshot *db.MessageSnapshot, sessionID string,
) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		DELETE FROM usage_events
		WHERE session_id = $1
	`, sessionID)
	if err != nil {
		return false, fmt.Errorf("deleting pg usage_events: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting deleted pg usage_events: %w", err)
	}
	usageEvents, err := snapshot.GetUsageEvents(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("reading local usage events: %w", err)
	}
	if err := bulkInsertUsageEvents(ctx, tx, usageEvents); err != nil {
		return false, err
	}
	return deleted > 0 || len(usageEvents) > 0, nil
}

type savedPostgresPin struct {
	id                  int64
	sessionID           string
	ordinal             int
	anchorOrdinal       int
	sourceUUID          string
	role                string
	content             string
	sourceUUIDCount     int
	sourceIdentityCount int
	sourceIdentityRank  int
	legacyIdentityCount int
	legacyIdentityRank  int
	messageFound        bool
	note                sql.NullString
	createdAt           time.Time
}

type resolvedPostgresPin struct {
	saved      savedPostgresPin
	target     int
	sourceUUID string
}

// snapshotPinnedMessagesQuery captures each pin plus the identity of
// the message it anchors, before that message is deleted. A populated
// pin source_uuid is the durable anchor and may legitimately disagree
// with message_id after an older ordinal-shifting reconciliation.
// Resolve it when unique and snapshot that resolved row's anchor
// ordinal; for duplicates, accept only the row still at the recorded
// ordinal. Keep the recorded ordinal separately so conflict resolution
// can distinguish a shifted stale pin from a pin already stored on the
// resolved target. UUID-less legacy pins continue to anchor by
// message_id.
const snapshotPinnedMessagesQuery = `
		SELECT p.id, p.message_id,
			COALESCE(anchored.ordinal, p.message_id), p.note, p.created_at,
			CASE WHEN p.source_uuid <> ''
				THEN anchored.ordinal IS NOT NULL
				ELSE current_message.ordinal IS NOT NULL
			END,
			CASE WHEN p.source_uuid <> ''
				THEN p.source_uuid
				ELSE COALESCE(current_message.source_uuid, '')
			END,
			COALESCE(
				CASE WHEN p.source_uuid <> ''
					THEN anchored.role
					ELSE current_message.role
				END,
				''
			),
			COALESCE(
				CASE WHEN p.source_uuid <> ''
					THEN anchored.content
					ELSE current_message.content
				END,
				''
			),
			CASE WHEN p.source_uuid <> '' THEN (
				SELECT COUNT(*)
				FROM messages same_uuid
				WHERE same_uuid.session_id = p.session_id
					AND same_uuid.source_uuid = p.source_uuid
			) ELSE (
				SELECT COUNT(*)
				FROM messages same_uuid
				WHERE same_uuid.session_id = p.session_id
					AND same_uuid.source_uuid = current_message.source_uuid
					AND current_message.source_uuid <> ''
			) END,
			CASE WHEN p.source_uuid <> '' THEN (
				SELECT COUNT(*)
				FROM messages same_identity
				WHERE same_identity.session_id = p.session_id
					AND same_identity.source_uuid = p.source_uuid
					AND same_identity.role = anchored.role
					AND same_identity.content = anchored.content
			) ELSE (
				SELECT COUNT(*)
				FROM messages same_identity
				WHERE same_identity.session_id = p.session_id
					AND same_identity.source_uuid = current_message.source_uuid
					AND same_identity.role = current_message.role
					AND same_identity.content = current_message.content
					AND current_message.source_uuid <> ''
			) END,
			CASE WHEN p.source_uuid <> '' THEN (
				SELECT COUNT(*)
				FROM messages identity_rank
				WHERE identity_rank.session_id = p.session_id
					AND identity_rank.source_uuid = p.source_uuid
					AND identity_rank.role = anchored.role
					AND identity_rank.content = anchored.content
					AND identity_rank.ordinal <= anchored.ordinal
			) ELSE (
				SELECT COUNT(*)
				FROM messages identity_rank
				WHERE identity_rank.session_id = p.session_id
					AND identity_rank.source_uuid = current_message.source_uuid
					AND identity_rank.role = current_message.role
					AND identity_rank.content = current_message.content
					AND identity_rank.ordinal <= current_message.ordinal
					AND current_message.source_uuid <> ''
			) END,
			(
				SELECT COUNT(*)
				FROM messages legacy_identity
				WHERE legacy_identity.session_id = p.session_id
					AND legacy_identity.role = current_message.role
					AND legacy_identity.content = current_message.content
					AND (NOT legacy_identity.is_system OR legacy_identity.source_subtype = 'withdrawn')
			),
			(
				SELECT COUNT(*)
				FROM messages legacy_rank
				WHERE legacy_rank.session_id = p.session_id
					AND legacy_rank.role = current_message.role
					AND legacy_rank.content = current_message.content
					AND (NOT legacy_rank.is_system OR legacy_rank.source_subtype = 'withdrawn')
					AND legacy_rank.ordinal <= current_message.ordinal
			)
		FROM pinned_messages p
		LEFT JOIN messages current_message
			ON current_message.session_id = p.session_id
			AND current_message.ordinal = p.message_id
		LEFT JOIN messages anchored
			ON anchored.session_id = p.session_id
			AND p.source_uuid <> ''
			AND anchored.source_uuid = p.source_uuid
			AND (
				anchored.ordinal = p.message_id
				OR (
					SELECT COUNT(*)
					FROM messages anchor_count
					WHERE anchor_count.session_id = p.session_id
						AND anchor_count.source_uuid = p.source_uuid
				) = 1
			)
		WHERE p.session_id = $1
			AND (p.message_id >= $2 OR
				CASE WHEN p.source_uuid <> '' THEN anchored.ordinal
					ELSE current_message.ordinal
				END IS DISTINCT FROM p.message_id)
		ORDER BY p.id
		FOR UPDATE OF p`

func snapshotPinnedMessages(
	ctx context.Context, tx *sql.Tx, sessionID string, boundary int,
) ([]savedPostgresPin, error) {
	rows, err := tx.QueryContext(
		ctx, snapshotPinnedMessagesQuery, sessionID, boundary,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshotting pg pins: %w", err)
	}
	defer rows.Close()

	var pins []savedPostgresPin
	for rows.Next() {
		var pin savedPostgresPin
		pin.sessionID = sessionID
		if err := rows.Scan(
			&pin.id, &pin.ordinal, &pin.anchorOrdinal,
			&pin.note, &pin.createdAt,
			&pin.messageFound, &pin.sourceUUID,
			&pin.role, &pin.content,
			&pin.sourceUUIDCount, &pin.sourceIdentityCount,
			&pin.sourceIdentityRank,
			&pin.legacyIdentityCount, &pin.legacyIdentityRank,
		); err != nil {
			return nil, fmt.Errorf("scanning pg pin snapshot: %w", err)
		}
		pins = append(pins, pin)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating pg pin snapshots: %w", err)
	}
	return pins, nil
}

func identifyLegacyVSCodePinnedReplies(ctx context.Context, tx *sql.Tx, sessionID string, pins []savedPostgresPin, snapshot *db.MessageSnapshot) error {
	if !slices.ContainsFunc(pins, func(p savedPostgresPin) bool { return p.sourceUUID == "" && p.role == "assistant" && p.messageFound }) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.ordinal, u.content, a.timestamp, s.agent
  FROM messages a JOIN messages u ON u.session_id = a.session_id AND u.ordinal = a.ordinal - 1
  JOIN sessions s ON s.id = a.session_id
  WHERE a.session_id = $1 AND s.agent IN ('vscode-copilot', 'positron')
    AND a.role = 'assistant' AND u.role = 'user' AND NOT a.is_system AND NOT u.is_system
    AND u.content != '' AND a.timestamp = u.timestamp`, sessionID)
	if err != nil {
		return fmt.Errorf("reading pg legacy reply anchors: %w", err)
	}
	defer rows.Close()
	var old []db.LegacyVSCodeReplyAnchor
	for rows.Next() {
		var anchor db.LegacyVSCodeReplyAnchor
		var stamp time.Time
		if err := rows.Scan(&anchor.Ordinal, &anchor.Prompt, &stamp, &anchor.Agent); err != nil {
			return err
		}
		anchor.Timestamp = stamp.UTC().Format(time.RFC3339Nano)
		old = append(old, anchor)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	incoming, err := snapshot.LegacyVSCodeReplyAnchors(sessionID)
	if err != nil {
		return err
	}
	matches := db.MatchLegacyVSCodeReplyAnchors(old, incoming)
	for i := range pins {
		pin := &pins[i]
		if uuid := matches[pin.anchorOrdinal]; uuid != "" && pin.sourceUUID == "" && pin.role == "assistant" && pin.messageFound {
			pin.sourceUUID, pin.sourceUUIDCount = uuid, 1
		}
	}
	return nil
}

// restorePinnedMessages moves the snapshotted pins from their saved session
// to sessionID through the guarded message identity rules. Pins whose message
// can no longer be identified are dropped.
func restorePinnedMessages(
	ctx context.Context, tx *sql.Tx, sessionID string,
	pins []savedPostgresPin,
) error {
	// Delete only rows captured and locked by the snapshot. The session
	// row lock taken before the snapshot (lockPinnedMessagesSession)
	// serializes PinMessage/UnpinMessage against this window, so no
	// same-binary writer can commit a pin between snapshot and restore.
	// The ON CONFLICT DO NOTHING below is defense-in-depth for writers
	// that do not take that lock (e.g. an older binary sharing the same
	// database): such a pin survives and wins any target conflict
	// because it represents the newer user action.
	for _, pin := range pins {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM pinned_messages
			WHERE session_id = $1 AND id = $2`,
			pin.sessionID, pin.id,
		); err != nil {
			return fmt.Errorf(
				"clearing snapshotted pg pin id=%d: %w", pin.id, err,
			)
		}
	}

	resolved := make(map[int]resolvedPostgresPin)
	for _, pin := range pins {
		target, sourceUUID, ok, err := resolvePinnedMessageTarget(
			ctx, tx, sessionID, pin,
		)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		candidate := resolvedPostgresPin{
			saved: pin, target: target, sourceUUID: sourceUUID,
		}
		current, exists := resolved[target]
		if !exists || preferResolvedPostgresPin(candidate, current) {
			resolved[target] = candidate
		}
	}

	ordinals := make([]int, 0, len(resolved))
	for ordinal := range resolved {
		ordinals = append(ordinals, ordinal)
	}
	sort.Ints(ordinals)
	for _, ordinal := range ordinals {
		pin := resolved[ordinal]
		var note any
		if pin.saved.note.Valid {
			note = pin.saved.note.String
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO pinned_messages (
				id, session_id, message_id, ordinal,
				source_uuid, note, created_at
			)
			VALUES ($1, $2, $3, $3, $4, $5, $6)
			ON CONFLICT (session_id, message_id) DO NOTHING`,
			pin.saved.id, sessionID, pin.target,
			pin.sourceUUID, note, pin.saved.createdAt,
		); err != nil {
			return fmt.Errorf(
				"restoring pg pin ord=%d: %w", pin.target, err,
			)
		}
	}
	return nil
}

// legacyDevinScopedSourceUUID maps a bare Devin node/step id stored
// before the scope migration onto the session-scoped form the parser
// now emits. It returns false for non-Devin sessions, remote ids
// without a devin: raw part, empty uuids, and values that already
// carry a scope.
func legacyDevinScopedSourceUUID(sessionID, uuid string) (string, bool) {
	_, rawID := parser.StripHostPrefix(sessionID)
	if !strings.HasPrefix(rawID, "devin:") ||
		uuid == "" ||
		strings.Contains(uuid, ":") {
		return "", false
	}
	return strings.TrimPrefix(rawID, "devin:") + ":" + uuid, true
}

func resolvePinnedMessageTarget(
	ctx context.Context, tx *sql.Tx, sessionID string,
	pin savedPostgresPin,
) (int, string, bool, error) {
	if !pin.messageFound {
		return 0, "", false, nil
	}
	if pin.sourceUUID != "" {
		// Measure uniqueness and occurrence rank across bare and scoped
		// IDs together. A legacy Pi pin lacks the entry timestamp, so
		// match its ID up to the @ delimiter (id and id:skill differ).
		_, rawID := parser.StripHostPrefix(sessionID)
		barePi := strings.HasPrefix(rawID, "pi:") && !strings.Contains(pin.sourceUUID, "@")
		const candidates = `WITH candidates AS (
			SELECT ordinal, source_uuid, role, content FROM messages
			WHERE session_id = $1 AND (source_uuid IN ($2, $3)
				OR ($4 AND left(source_uuid, length($2)+1) = $2 || '@'))
		) `
		scopedUUID := pin.sourceUUID
		if scoped, ok := legacyDevinScopedSourceUUID(
			sessionID, pin.sourceUUID,
		); ok {
			scopedUUID = scoped
		}
		if pin.sourceUUIDCount == 1 {
			target, sourceUUID, ok, err := scanPinnedMessageTarget(
				tx.QueryRowContext(ctx, candidates+`
					SELECT ordinal, source_uuid FROM candidates
					WHERE (SELECT COUNT(*) FROM candidates) = 1`,
					sessionID, pin.sourceUUID, scopedUUID, barePi,
				),
			)
			if err != nil {
				return 0, "", false, fmt.Errorf(
					"resolving unique pg pin uuid=%s: %w",
					pin.sourceUUID, err,
				)
			}
			if ok {
				return target, sourceUUID, true, nil
			}
		}
		// Identical (uuid, role, content) rows are distinguishable only
		// by position, so require the identity multiplicity to be
		// unchanged and re-attach at the pin's occurrence rank inside
		// the group. Rank, unlike the saved ordinal, follows the
		// pinned occurrence across shifts caused by rows inserted
		// before the group. A different count means duplicates were
		// inserted or removed and the rank no longer identifies an
		// occurrence, so the pin is dropped. Both counts measure the
		// combined {bare, scoped} candidate set for the reason given
		// above: coexisting forms inflate the group past the saved
		// multiplicity, so the pin drops instead of attaching to an
		// arbitrary row.
		target, sourceUUID, ok, err := scanPinnedMessageTarget(
			tx.QueryRowContext(ctx, candidates+`
				SELECT m.ordinal, m.source_uuid
				FROM candidates m
				WHERE m.role = $5 AND m.content = $6
					AND (
						SELECT COUNT(*) FROM candidates same_identity
						WHERE same_identity.role = m.role
							AND same_identity.content = m.content
					) = $7
					AND (
						SELECT COUNT(*) FROM candidates identity_rank
						WHERE identity_rank.role = m.role
							AND identity_rank.content = m.content
							AND identity_rank.ordinal <= m.ordinal
					) = $8`,
				sessionID, pin.sourceUUID, scopedUUID, barePi,
				pin.role, pin.content,
				pin.sourceIdentityCount, pin.sourceIdentityRank,
			),
		)
		if err != nil {
			return 0, "", false, fmt.Errorf(
				"resolving ambiguous pg pin uuid=%s ord=%d: %w",
				pin.sourceUUID, pin.anchorOrdinal, err,
			)
		}
		return target, sourceUUID, ok, nil
	}

	// A UUID-less pin re-attaches to the row holding its role,
	// content, and occurrence rank within the (role, content)
	// group, provided the group kept its size. Rank follows the pinned
	// occurrence across ordinal shifts; matching the saved ordinal
	// instead could attach the pin to an earlier equal message that
	// shifted into its place.
	target, sourceUUID, ok, err := scanPinnedMessageTarget(
		tx.QueryRowContext(ctx, `
			SELECT m.ordinal, m.source_uuid
			FROM messages m
			WHERE m.session_id = $1
				AND m.role = $2
				AND m.content = $3
				AND (NOT m.is_system OR m.source_subtype = 'withdrawn')
				AND (
					SELECT COUNT(*)
					FROM messages legacy_identity
					WHERE legacy_identity.session_id = m.session_id
						AND legacy_identity.role = m.role
						AND legacy_identity.content = m.content
						AND (NOT legacy_identity.is_system OR legacy_identity.source_subtype = 'withdrawn')
				) = $4
				AND (
					SELECT COUNT(*)
					FROM messages legacy_rank
					WHERE legacy_rank.session_id = m.session_id
						AND legacy_rank.role = m.role
						AND legacy_rank.content = m.content
						AND (NOT legacy_rank.is_system OR legacy_rank.source_subtype = 'withdrawn')
						AND legacy_rank.ordinal <= m.ordinal
				) = $5`,
			sessionID, pin.role, pin.content,
			pin.legacyIdentityCount, pin.legacyIdentityRank,
		),
	)
	if err != nil {
		return 0, "", false, fmt.Errorf(
			"resolving legacy pg pin ord=%d: %w", pin.ordinal, err,
		)
	}
	return target, sourceUUID, ok, nil
}

func scanPinnedMessageTarget(
	row *sql.Row,
) (int, string, bool, error) {
	var ordinal int
	var sourceUUID string
	if err := row.Scan(&ordinal, &sourceUUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	return ordinal, sourceUUID, true, nil
}

func preferResolvedPostgresPin(
	candidate, current resolvedPostgresPin,
) bool {
	candidateAtTarget := candidate.saved.ordinal == candidate.target
	currentAtTarget := current.saved.ordinal == current.target
	if candidateAtTarget != currentAtTarget {
		return candidateAtTarget
	}
	if !candidate.saved.createdAt.Equal(current.saved.createdAt) {
		return candidate.saved.createdAt.After(current.saved.createdAt)
	}
	return candidate.saved.id > current.saved.id
}

func localMessageRoleTimePGFingerprint(ctx context.Context,
	local *archivedb.DB, sessionID string,
) (string, error) {
	return local.MessageRoleTimeFingerprintWithTimestampNormalizer(ctx,
		sessionID,
		pgPushTimestampFingerprintText,
	)
}

func pgPushTimestampFingerprintText(value string) string {
	t, ok := ParseSQLiteTimestamp(value)
	if !ok {
		return ""
	}
	return FormatISO8601(t.Truncate(time.Microsecond))
}

const msgInsertBatch = 100

// bulkInsertMessages inserts messages using multi-row VALUES.
func bulkInsertMessages(
	ctx context.Context, tx pgSessionExecer,
	sessionID string, msgs []db.Message,
) error {
	for i := 0; i < len(msgs); i += msgInsertBatch {
		end := min(i+msgInsertBatch, len(msgs))
		batch := msgs[i:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO messages (
			session_id, ordinal, role, content, thinking_text, dialogue_text,
			timestamp, has_thinking, has_tool_use,
			content_length, is_system, model, reasoning_effort, token_usage,
			context_tokens, output_tokens,
			usage_output_tokens, usage_web_search_requests,
			provider_id,
			has_context_tokens, has_output_tokens,
			claude_message_id, claude_request_id,
			source_type, source_subtype, prompt_source, direct_skills, source_uuid,
			source_parent_uuid, is_sidechain,
			is_compact_boundary, dialogue_is_content) VALUES `)
		const columns = 32
		args := make([]any, 0, len(batch)*columns)
		for j, m := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			p := j*columns + 1
			fmt.Fprintf(&b,
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				p, p+1, p+2, p+3, p+4,
				p+5, p+6, p+7, p+8, p+9,
				p+10, p+11, p+12, p+13, p+14, p+15,
				p+16, p+17, p+18, p+19, p+20,
				p+21, p+22, p+23, p+24, p+25, p+26, p+27,
				p+28, p+29, p+30, p+31,
			)
			ts, err := optionalSQLiteTimestamp(m.Timestamp)
			if err != nil {
				return fmt.Errorf(
					"parsing message %s ordinal %d timestamp: %w",
					sessionID, m.Ordinal, err,
				)
			}
			// Sanitize every parser-derived string, not just
			// content: model and source fields come from
			// third-party session files and have carried NUL
			// bytes (e.g. raw protobuf fragments), which PG
			// rejects with SQLSTATE 22021.
			var dialogue any
			stored, dialogueIsContent := db.StoredDialogue(m.Content, m.ThinkingText, m.DialogueText)
			if stored != nil {
				dialogue = sanitizePG(*stored)
			}
			tokenUsage := sanitizePG(string(m.TokenUsage))
			usageOutputTokens, usageWebSearchRequests := messageUsageCounters(tokenUsage)
			args = append(args,
				sessionID, m.Ordinal, sanitizePG(m.Role),
				sanitizePG(m.Content),
				sanitizePG(m.ThinkingText), dialogue, ts,
				m.HasThinking,
				m.HasToolUse, m.ContentLength, m.IsSystem,
				sanitizePG(m.Model),
				sanitizePG(m.ReasoningEffort),
				tokenUsage,
				m.ContextTokens, m.OutputTokens,
				usageOutputTokens, usageWebSearchRequests,
				sanitizePG(m.ProviderID),
				m.HasContextTokens, m.HasOutputTokens,
				sanitizePG(m.ClaudeMessageID),
				sanitizePG(m.ClaudeRequestID),
				sanitizePG(m.SourceType),
				sanitizePG(m.SourceSubtype),
				sanitizePG(m.PromptSource),
				m.DirectSkills.Encode(),
				sanitizePG(m.SourceUUID),
				sanitizePG(m.SourceParentUUID),
				m.IsSidechain,
				m.IsCompactBoundary, dialogueIsContent,
			)
		}
		if _, err := tx.ExecContext(
			ctx, b.String(), args...,
		); err != nil {
			return fmt.Errorf(
				"bulk inserting messages: %w", err,
			)
		}
	}
	return nil
}

func bulkInsertUsageEvents(
	ctx context.Context, tx pgSessionExecer, events []db.UsageEvent,
) error {
	if len(events) == 0 {
		return nil
	}
	const usageBatch = 100
	for i := 0; i < len(events); i += usageBatch {
		end := min(i+usageBatch, len(events))
		batch := events[i:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO usage_events (
			session_id, message_ordinal, source, model,
			input_tokens, output_tokens,
			provider_id,
			cache_creation_input_tokens, cache_read_input_tokens,
			reasoning_tokens, cost_microdollars, cost_status, cost_source,
			occurred_at, dedup_key) VALUES `)
		args := make([]any, 0, len(batch)*15)
		for j, ev := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			p := j*15 + 1
			fmt.Fprintf(&b,
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				p, p+1, p+2, p+3, p+4, p+5, p+6,
				p+7, p+8, p+9, p+10, p+11, p+12, p+13, p+14,
			)
			occurred, err := optionalSQLiteTimestamp(ev.OccurredAt)
			if err != nil {
				return fmt.Errorf(
					"parsing usage event %s occurred_at: %w",
					ev.SessionID, err,
				)
			}
			var ordinal any
			if ev.MessageOrdinal != nil {
				ordinal = *ev.MessageOrdinal
			}
			var cost any
			if ev.Cost != nil {
				cost = ev.Cost.Microdollars
			}
			args = append(args,
				ev.SessionID,
				ordinal,
				sanitizePG(ev.Source),
				sanitizePG(ev.Model),
				ev.InputTokens,
				ev.OutputTokens,
				sanitizePG(ev.ProviderID),
				ev.CacheCreationInputTokens,
				ev.CacheReadInputTokens,
				ev.ReasoningTokens,
				cost,
				sanitizePG(ev.CostStatus),
				sanitizePG(ev.CostSource),
				occurred,
				sanitizePG(ev.DedupKey),
			)
		}
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf(
				"bulk inserting usage_events: %w", err,
			)
		}
	}
	return nil
}

func bulkInsertCursorUsageEvents(
	ctx context.Context, tx *sql.Tx, events []db.CursorUsageEvent, conversations bool,
) error {
	if len(events) == 0 {
		return nil
	}
	const cursorBatch = 100
	for i := 0; i < len(events); i += cursorBatch {
		end := min(i+cursorBatch, len(events))
		batch := events[i:end]

		var b strings.Builder
		table := "cursor_usage_events"
		if conversations {
			table = "cursor_usage_conversations"
		}
		b.WriteString(`INSERT INTO ` + table + ` (
			occurred_at, model, kind,
			input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens,
			charged_microdollars, cursor_token_fee_microdollars,
			user_id, user_email, is_headless, dedup_key, agent`)
		if conversations {
			b.WriteString(", fingerprint")
		}
		b.WriteString(`) VALUES `)
		args := make([]any, 0, len(batch)*14)
		for j, ev := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			width := 14
			if conversations {
				width++
			}
			p := j*width + 1
			fmt.Fprintf(&b,
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d",
				p, p+1, p+2, p+3, p+4, p+5, p+6,
				p+7, p+8, p+9, p+10, p+11, p+12, p+13,
			)
			if conversations {
				fmt.Fprintf(&b, ", $%d", p+14)
			}
			b.WriteByte(')')
			occurredAt, ok := ParseSQLiteTimestamp(ev.OccurredAt)
			if !ok {
				return fmt.Errorf("parsing cursor usage occurred_at %q", ev.OccurredAt)
			}
			agent := ev.Agent
			if agent == "" {
				agent = "cursor"
			}
			args = append(args,
				occurredAt,
				sanitizePG(ev.Model),
				sanitizePG(ev.Kind),
				ev.InputTokens,
				ev.OutputTokens,
				ev.CacheWriteTokens,
				ev.CacheReadTokens,
				ev.Charged.Microdollars,
				ev.CursorTokenFee.Microdollars,
				sanitizePG(ev.UserID),
				sanitizePG(ev.UserEmail),
				ev.IsHeadless,
				sanitizePG(ev.DedupKey),
				sanitizePG(agent),
			)
			if conversations {
				args = append(args, sanitizePG(usagedb.CursorUsageFingerprint(ev.DedupKey)))
			}
		}
		b.WriteString(` ON CONFLICT DO NOTHING`)
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("bulk inserting cursor_usage_events: %w", err)
		}
	}
	return nil
}

// bulkInsertToolCalls inserts tool calls using multi-row VALUES.
func bulkInsertToolCalls(
	ctx context.Context, tx pgSessionExecer,
	sessionID string, msgs []db.Message,
) error {
	// Collect all tool calls from messages.
	type tcRow struct {
		ordinal int
		index   int
		tc      db.ToolCall
	}
	var rows []tcRow
	for _, m := range msgs {
		for i, tc := range m.ToolCalls {
			rows = append(rows, tcRow{m.Ordinal, db.ResolvedToolCallIndex(i, tc), tc})
		}
	}
	if len(rows) == 0 {
		return nil
	}

	const tcBatch = 50
	for i := 0; i < len(rows); i += tcBatch {
		end := min(i+tcBatch, len(rows))
		batch := rows[i:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO tool_calls (
			session_id, tool_name, category,
			call_index, tool_use_id, input_json,
			skill_name, result_content_length,
			result_content, subagent_session_id,
			message_ordinal, file_path, observed_outcome, observed_repeat, sequence_ending) VALUES `)
		args := make([]any, 0, len(batch)*15)
		for j, r := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			p := j*15 + 1
			fmt.Fprintf(&b,
				"($%d,$%d,$%d,$%d,$%d,$%d,"+
					"$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				p, p+1, p+2, p+3, p+4, p+5,
				p+6, p+7, p+8, p+9, p+10, p+11, p+12, p+13, p+14,
			)
			args = append(args,
				sessionID,
				sanitizePG(r.tc.ToolName),
				sanitizePG(r.tc.Category),
				r.index,
				sanitizePG(r.tc.ToolUseID),
				nilIfEmpty(r.tc.InputJSON),
				nilIfEmpty(r.tc.SkillName),
				db.NilIfZero(r.tc.ResultContentLength),
				nilIfEmpty(db.DedupToolCallResultSummary(
					r.tc.ResultContent, r.tc.ResultEvents,
				)),
				nilIfEmpty(r.tc.SubagentSessionID),
				r.ordinal,
				nilIfEmpty(r.tc.FilePath), r.tc.ObservedOutcome, r.tc.ObservedRepeat, r.tc.SequenceEnding,
			)
		}
		if _, err := tx.ExecContext(
			ctx, b.String(), args...,
		); err != nil {
			return fmt.Errorf(
				"bulk inserting tool_calls: %w", err,
			)
		}
	}
	return nil
}

func bulkInsertToolResultEvents(
	ctx context.Context, tx pgSessionExecer,
	sessionID string, msgs []db.Message,
) error {
	type evRow struct {
		ordinal int
		index   int
		ev      db.ToolResultEvent
	}
	var rows []evRow
	for _, m := range msgs {
		for i, tc := range m.ToolCalls {
			callIndex := db.ResolvedToolCallIndex(i, tc)
			for _, ev := range tc.ResultEvents {
				rows = append(rows, evRow{m.Ordinal, callIndex, ev})
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}

	const evBatch = 100
	for i := 0; i < len(rows); i += evBatch {
		end := min(i+evBatch, len(rows))
		batch := rows[i:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO tool_result_events (
			session_id, tool_call_message_ordinal, call_index,
			tool_use_id, agent_id, subagent_session_id,
			source, status, content, content_length,
			timestamp, event_index) VALUES `)
		args := make([]any, 0, len(batch)*12)
		for j, r := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			p := j*12 + 1
			fmt.Fprintf(&b,
				"($%d,$%d,$%d,$%d,$%d,$%d,"+
					"$%d,$%d,$%d,$%d,$%d,$%d)",
				p, p+1, p+2, p+3, p+4, p+5,
				p+6, p+7, p+8, p+9, p+10, p+11,
			)
			ts, err := optionalSQLiteTimestamp(r.ev.Timestamp)
			if err != nil {
				return fmt.Errorf(
					"parsing tool result event %s ordinal %d timestamp: %w",
					sessionID, r.ordinal, err,
				)
			}
			args = append(args,
				sessionID,
				r.ordinal,
				r.index,
				nilIfEmpty(r.ev.ToolUseID),
				nilIfEmpty(r.ev.AgentID),
				nilIfEmpty(r.ev.SubagentSessionID),
				sanitizePG(r.ev.Source),
				sanitizePG(r.ev.Status),
				sanitizePG(r.ev.Content),
				r.ev.ContentLength,
				ts,
				r.ev.EventIndex,
			)
		}
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("bulk inserting tool_result_events: %w", err)
		}
	}
	return nil
}

// pushSecretFindings replaces a session's secret findings in PG.
// It deletes all existing rows for the session then bulk-inserts
// the current local set. It reports whether it changed any rows
// (deleted existing or inserted new) so the caller can bump
// sessions.updated_at for secret-only changes that pushSession and
// pushMessages would otherwise miss. Per-finding rules_version is
// pushed via this table; the session-level
// sessions.secrets_rules_version is pushed by pushSession alongside
// the rest of the session columns.
func (s *Sync) pushSecretFindings(
	ctx context.Context, tx pgSessionExecer, sessionID string,
) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`DELETE FROM secret_findings WHERE session_id = $1`,
		sessionID,
	)
	if err != nil {
		return false, fmt.Errorf(
			"deleting pg secret_findings for %s: %w",
			sessionID, err,
		)
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(
			"counting deleted secret_findings for %s: %w",
			sessionID, err,
		)
	}

	findings, err := s.local.SessionSecretFindings(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf(
			"%w: reading local secret_findings for %s: %w",
			errLocalPushRead, sessionID, err,
		)
	}
	if len(findings) == 0 {
		return deleted > 0, nil
	}

	if err := bulkInsertSecretFindings(ctx, tx, sessionID, findings); err != nil {
		return false, err
	}
	return true, nil
}

func bulkInsertSecretFindings(ctx context.Context, tx pgSessionExecer, sessionID string, findings []db.SecretFinding) error {
	const sfBatch = 50
	for i := 0; i < len(findings); i += sfBatch {
		end := min(i+sfBatch, len(findings))
		batch := findings[i:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO secret_findings (
			session_id, rule_name, confidence,
			location_kind, message_ordinal,
			call_index, event_index,
			match_start, match_end, match_index,
			redacted_match, rules_version) VALUES `)
		const cols = 12
		args := make([]any, 0, len(batch)*cols)
		for j, f := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			p := j*cols + 1
			fmt.Fprintf(&b,
				"($%d,$%d,$%d,$%d,$%d,"+
					"$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				p, p+1, p+2, p+3, p+4,
				p+5, p+6, p+7, p+8, p+9, p+10, p+11,
			)
			args = append(args,
				f.SessionID, f.RuleName, f.Confidence,
				f.LocationKind, f.MessageOrdinal,
				f.CallIndex, f.EventIndex,
				f.MatchStart, f.MatchEnd, f.MatchIndex,
				sanitizePG(f.RedactedMatch), f.RulesVersion,
			)
		}
		if _, err := tx.ExecContext(
			ctx, b.String(), args...,
		); err != nil {
			return fmt.Errorf(
				"bulk inserting secret_findings for %s: %w",
				sessionID, err,
			)
		}
	}
	return nil
}

func (s *Sync) pushSessionWithImageText(ctx context.Context, tx *sql.Tx, sess db.Session, markerID string, legacy []string) error {
	rows, err := s.local.SessionImageTextRows(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("reading local image text: %w", err)
	}
	sess.DataVersion = db.MirrorDataVersion(sess.DataVersion, len(rows) > 0)
	if err := s.pushSession(ctx, tx, sess, markerID, legacy); err != nil {
		return err
	}
	_, err = s.pushImageText(ctx, tx, sess.ID, rows)
	return err
}

// pushImageText replaces a session's image text when the archive's rows
// differ from the published ones and reports whether it changed them. OCR can
// finish without any other session change, so the caller advances updated_at.
func (s *Sync) pushImageText(ctx context.Context, tx *sql.Tx, id string, local []db.ImageTextRow) (bool, error) {
	published, err := publishedImageText(ctx, tx, id)
	if err != nil {
		return false, err
	}
	return replaceImageText(ctx, tx, id, local, published)
}

// replaceImageText rewrites a session's image text unless the published rows
// already match the archive's.
func replaceImageText(ctx context.Context, tx pgSessionExecer, id string, local, published []db.ImageTextRow) (bool, error) {
	rows := make([]db.ImageTextRow, len(local))
	for i, r := range local {
		rows[i] = db.ImageTextRow{
			SessionID: sanitizePG(r.SessionID), SourceKind: sanitizePG(r.SourceKind),
			MessageOrdinal: r.MessageOrdinal, CallIndex: r.CallIndex, EventIndex: r.EventIndex,
			ImageIndex: r.ImageIndex, ImageHash: sanitizePG(r.ImageHash),
			Processor: sanitizePG(r.Processor), Provider: sanitizePG(r.Provider),
			Model: sanitizePG(r.Model), Revision: sanitizePG(r.Revision), Text: sanitizePG(r.Text),
		}
	}
	if slices.Equal(published, rows) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM image_text WHERE session_id=$1`, id); err != nil {
		return false, fmt.Errorf("deleting pg image text: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO image_text (session_id,source_kind,message_ordinal,call_index,event_index,image_index,image_hash,processor,provider,model,revision,text) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			r.SessionID, r.SourceKind, r.MessageOrdinal, r.CallIndex, r.EventIndex, r.ImageIndex,
			r.ImageHash, r.Processor, r.Provider, r.Model, r.Revision, r.Text); err != nil {
			return false, fmt.Errorf("inserting pg image text: %w", err)
		}
	}
	return true, nil
}

// publishedImageText reads a session's rows in the archive export's order.
func publishedImageText(ctx context.Context, tx *sql.Tx, id string) ([]db.ImageTextRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT session_id,source_kind,message_ordinal,call_index,event_index,image_index,image_hash,processor,provider,model,revision,text
		FROM image_text WHERE session_id=$1
		ORDER BY source_kind COLLATE "C",message_ordinal,call_index,event_index,image_index,processor COLLATE "C"`, id)
	if err != nil {
		return nil, fmt.Errorf("reading pg image text: %w", err)
	}
	defer rows.Close()
	var out []db.ImageTextRow
	for rows.Next() {
		var r db.ImageTextRow
		if err := rows.Scan(&r.SessionID, &r.SourceKind, &r.MessageOrdinal, &r.CallIndex, &r.EventIndex, &r.ImageIndex,
			&r.ImageHash, &r.Processor, &r.Provider, &r.Model, &r.Revision, &r.Text); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// normalizeSyncTimestamps ensures schema exists and normalizes
// local sync state timestamps.
func (s *Sync) normalizeSyncTimestamps(
	ctx context.Context,
) error {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	if err := s.ensureSchemaLocked(ctx); err != nil {
		return err
	}
	return NormalizeLocalSyncStateTimestamps(ctx, s.effectiveSyncState())
}

// sanitizePG strips null bytes and replaces invalid UTF-8
// sequences so text can be safely inserted into PostgreSQL,
// which enforces strict UTF-8 encoding. It delegates to
// db.SanitizeUTF8 so the local fingerprint builders apply the
// exact same normalization.
func sanitizePG(s string) string {
	return db.SanitizeUTF8(s)
}

func nilIfEmpty(s string) any {
	s = sanitizePG(s)
	if s == "" {
		return nil
	}
	return s
}

// cursorUsageHighWaterKeyPrefix, followed by the source archive id, names
// the sync_metadata row recording the largest local cursor_usage_events id
// this target holds, as "<id>:<database generation>".
const cursorUsageHighWaterKeyPrefix = "cursor_usage_max_id:"

// syncCursorUsageEvents sends the account usage rows the target has not
// received from this archive yet. Local ids only grow within one database
// generation; a rebuild renumbers them, so a stored id from another
// generation, or a full push, sends every row again. The dedup index makes
// rows the target already holds no-ops.
func (s *Sync) syncCursorUsageEvents(ctx context.Context, full bool) error {
	if err := s.syncCursorUsageTable(ctx, full, false); err != nil {
		return err
	}
	return s.syncCursorUsageTable(ctx, full, true)
}

func (s *Sync) syncCursorUsageTable(ctx context.Context, full, conversations bool) error {
	// Cursor admin rows are global and unattributed, so project-filtered pushes
	// cannot sync them honestly.
	if s.isFiltered() {
		return nil
	}

	localMax, err := s.local.MaxCursorUsageEventID(ctx)
	if err != nil {
		return err
	}
	if localMax == 0 {
		return nil
	}
	key := cursorUsageHighWaterKeyPrefix + s.archiveID
	if conversations {
		key = "cursor_conversation_max_id_v1:" + s.archiveID
	}
	var sinceID int64
	if !full {
		var stored string
		err = s.pg.QueryRowContext(ctx,
			`SELECT value FROM sync_metadata WHERE key = $1`, key).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading cursor usage high-water id: %w", err)
		}
		sinceID, err = storage.ParseUsagePosition(stored, s.databaseGeneration)
		if err != nil {
			return fmt.Errorf("parsing cursor usage high-water id %q: %w", stored, err)
		}
	}
	if sinceID >= localMax {
		return nil
	}

	events, err := s.local.GetCursorUsageEvents(ctx, sinceID)
	if err != nil {
		return fmt.Errorf("loading local cursor usage events: %w", err)
	}
	if len(events) == 0 {
		return nil
	}
	maxID := sinceID
	for _, ev := range events {
		maxID = max(maxID, ev.ID)
	}

	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning cursor usage sync tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	selected := make([]db.CursorUsageEvent, 0, len(events))
	for _, ev := range events {
		ev, ok := usagedb.CursorUsageMirrorRow(ev, conversations)
		if !ok {
			continue
		}
		selected = append(selected, ev)
	}
	if err := bulkInsertCursorUsageEvents(ctx, tx, selected, conversations); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		key, strconv.FormatInt(maxID, 10)+":"+s.databaseGeneration,
	); err != nil {
		return fmt.Errorf("recording cursor usage high-water id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing pg cursor usage sync: %w", err)
	}
	return nil
}

// lockCuratedCodexThreads locks the PostgreSQL thread rows with ids and
// returns those holding curation a user added remotely: pins, a star, a
// rename, or a trash change.
func lockCuratedCodexThreads(ctx context.Context, tx *sql.Tx, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM sessions WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids,
	); err != nil {
		return nil, fmt.Errorf("locking Codex threads: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id FROM sessions s
		WHERE s.id = ANY($1) AND (
			EXISTS (SELECT 1 FROM pinned_messages p WHERE p.session_id = s.id)
			OR EXISTS (SELECT 1 FROM starred_sessions st WHERE st.session_id = s.id)
			OR s.display_name IS DISTINCT FROM s.source_display_name
			OR s.deleted_at IS DISTINCT FROM s.source_deleted_at)
		ORDER BY s.id`,
		ids,
	)
	if err != nil {
		return nil, fmt.Errorf("checking Codex thread curation: %w", err)
	}
	defer rows.Close()
	var curated []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("checking Codex thread curation: %w", err)
		}
		curated = append(curated, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking Codex thread curation: %w", err)
	}
	return curated, nil
}
