package clickhouse

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// sessionPushBatchSize is the default number of sessions that share one set
// of insert blocks and delete statements. push_batch_size overrides it.
const sessionPushBatchSize = 100

// idBatchSize bounds IN (...) lists sent to ClickHouse.
const idBatchSize = 500

// dependentTables are the per-session tables replaced on every push, in
// delete order. Tool calls and their result events go before messages: a
// push that fails between two deletes then leaves messages without calls,
// never calls whose copied message ordinal and timestamp name a message
// that is gone. Image text goes first for the same reason.
var dependentTables = []string{
	"image_text", "tool_result_events", "tool_calls", "messages", "usage_events",
	"session_plan_usage", "session_usage_totals", "secret_findings", "commit_links",
	"pinned_messages",
}

// topLevelDependentTables lists the dependent tables that a push can write
// independently of messages. Child tables of messages (tool_calls,
// tool_result_events, image_text) are only written alongside messages at the
// same push_version, so checking these tables suffices to detect concurrent
// dependent writes right before session publication without probing unused
// child tables after beforeSessionRows.
var topLevelDependentTables = []string{
	"messages", "usage_events", "session_plan_usage", "session_usage_totals",
	"secret_findings", "commit_links", "pinned_messages",
}

var (
	lastPushVersion      atomic.Uint64
	archiveVersionFloors sync.Map // map[string]*atomic.Uint64
)

// newPushVersion returns a strictly monotonic wall-clock version stamped on
// rows. ReplacingMergeTree keeps the highest version per ordering key, and
// monotonicity ensures concurrent in-process pushes never share a version.
// Remote future-dated versions are tracked per-archive via
// archiveVersionFloors rather than polluting this global wall-clock counter.
func newPushVersion() uint64 {
	for {
		prev := lastPushVersion.Load()
		next := max(uint64(time.Now().UnixNano()), prev+1)
		if lastPushVersion.CompareAndSwap(prev, next) {
			return next
		}
	}
}

func archiveVersionFloor(key string) *atomic.Uint64 {
	if v, ok := archiveVersionFloors.Load(key); ok {
		return v.(*atomic.Uint64)
	}
	fresh := &atomic.Uint64{}
	actual, _ := archiveVersionFloors.LoadOrStore(key, fresh)
	return actual.(*atomic.Uint64)
}

func (s *Sync) versionFloorMapKey() string {
	return s.target.URL + "\x00" + s.target.Database + "\x00" + s.archiveID
}

func (s *Sync) observeArchiveVersion(v uint64) {
	if v == 0 || s == nil || s.archiveID == "" {
		return
	}
	floor := archiveVersionFloor(s.versionFloorMapKey())
	for {
		prev := floor.Load()
		if v <= prev {
			return
		}
		if floor.CompareAndSwap(prev, v) {
			return
		}
	}
}

// nextPushVersion allocates a strictly increasing push_version for s.archiveID
// on s.target above both wall-clock time and every previously observed or
// allocated version for this archive, without propagating clock skew across
// unrelated archives or ClickHouse targets.
func (s *Sync) nextPushVersion() uint64 {
	base := newPushVersion()
	if s == nil || s.archiveID == "" {
		return base
	}
	floor := archiveVersionFloor(s.versionFloorMapKey())
	for {
		prev := floor.Load()
		next := max(base, prev+1)
		if floor.CompareAndSwap(prev, next) {
			return next
		}
	}
}

// persistVersionFloorIfNeeded durably records minVer in sync_metadata for
// s.archiveID whenever minVer is ahead of the local wall clock, so consecutive
// edits and deletions after a restart keep allocating strictly higher versions.
func (s *Sync) persistVersionFloorIfNeeded(ctx context.Context, minVer uint64) error {
	return s.persistVersionFloor(ctx, minVer, true)
}

// persistFutureVersionFloor durably records an observed remote future version
// in sync_metadata for the next push without advancing the current in-flight
// push's in-memory version floor, so individual session retries within the
// failing push do not immediately jump past a concurrent in-flight write.
func (s *Sync) persistFutureVersionFloor(ctx context.Context, minVer uint64) error {
	return s.persistVersionFloor(ctx, minVer, false)
}

func (s *Sync) persistVersionFloor(ctx context.Context, minVer uint64, observeInMemory bool) error {
	if s == nil || s.conn == nil || s.archiveID == "" || minVer == 0 {
		return nil
	}
	if observeInMemory {
		s.observeArchiveVersion(minVer)
	}
	if minVer <= uint64(time.Now().UnixNano()) {
		return nil
	}
	floorKey := s.archiveKey(versionFloorKeyBase)
	curVal, curVer, curFound, err := readMetadataKey(ctx, s.conn, floorKey)
	if err != nil {
		return err
	}
	var stored uint64
	if curFound {
		stored, _ = strconv.ParseUint(curVal, 10, 64)
		stored = max(stored, curVer)
	}
	if stored >= minVer {
		if observeInMemory {
			s.observeArchiveVersion(stored)
		}
		return nil
	}
	target := max(minVer, stored+1)
	writtenVer, err := writeMetadataMonotonic(ctx, s.conn, map[string]string{
		floorKey: strconv.FormatUint(target, 10),
	}, target)
	if err != nil {
		return err
	}
	if observeInMemory {
		s.observeArchiveVersion(writtenVer)
	}
	return nil
}

type fullPushRunGuard struct {
	key        string
	value      string
	version    uint64
	found      bool
	databaseID string
}

func runGuardPredicate(runGuard *fullPushRunGuard) (string, []any) {
	if runGuard == nil {
		return "", nil
	}
	if runGuard.found {
		return " AND (SELECT count() FROM sync_metadata FINAL WHERE key = ? AND value = ? AND push_version = ?) = 1",
			[]any{runGuard.key, runGuard.value, runGuard.version}
	}
	return " AND (SELECT count() FROM sync_metadata FINAL WHERE key = ?) = 0",
		[]any{runGuard.key}
}

func runGuardParamPredicate(runGuard *fullPushRunGuard, params chdriver.Parameters) string {
	if runGuard == nil {
		return ""
	}
	params["run_guard_key"] = chParamString(runGuard.key)
	if runGuard.found {
		params["run_guard_value"] = chParamString(runGuard.value)
		params["run_guard_version"] = strconv.FormatUint(runGuard.version, 10)
		return " AND (SELECT count() FROM sync_metadata FINAL WHERE key = {run_guard_key:String} AND value = {run_guard_value:String} AND push_version = {run_guard_version:UInt64}) = 1"
	}
	return " AND (SELECT count() FROM sync_metadata FINAL WHERE key = {run_guard_key:String}) = 0"
}

func parseCanonicalPushScope(raw string) (projects, exclude []string, ok bool) {
	if raw == "" {
		return nil, nil, true
	}
	var parsed struct {
		Projects []string `json:"projects"`
		Exclude  []string `json:"exclude"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, nil, false
	}
	return parsed.Projects, parsed.Exclude, true
}

func (s *Sync) currentArchivePushScope(ctx context.Context) (projects, exclude []string, ok bool, err error) {
	runKey := s.archiveKey(fullPushRunKeyBase)
	scopeKey := s.archiveKey(pushScopeKeyBase)
	meta, err := readMetadata(ctx, s.conn, runKey, scopeKey)
	if err != nil {
		return nil, nil, false, err
	}
	if rawRun := meta[runKey]; rawRun != "" {
		if run, parseErr := parseFullPushRun(rawRun); parseErr == nil {
			projects, exclude, ok = parseCanonicalPushScope(run.Scope)
			return projects, exclude, ok, nil
		}
		return nil, nil, false, nil
	}
	rawScope, hasScope := meta[scopeKey]
	if !hasScope {
		return nil, nil, false, nil
	}
	projects, exclude, ok = parseCanonicalPushScope(rawScope)
	return projects, exclude, ok, nil
}

func writeSharedSchemaMetaIfNeeded(ctx context.Context, conn *sql.DB) error {
	wantSchema := strconv.Itoa(SchemaVersion)
	wantData := db.CurrentDataVersion()
	cur, err := readMetadata(ctx, conn, schemaVersionKey, sourceDataVersionKey)
	if err != nil {
		return err
	}
	updates := make(map[string]string, 2)
	if cur[schemaVersionKey] != wantSchema {
		updates[schemaVersionKey] = wantSchema
	}
	storedData, parseErr := strconv.Atoi(cur[sourceDataVersionKey])
	if parseErr != nil || storedData < wantData {
		updates[sourceDataVersionKey] = strconv.Itoa(wantData)
	}
	if len(updates) == 0 {
		return nil
	}
	return writeMetadata(ctx, conn, updates)
}

var errMetadataRunSuperseded = errors.New("metadata publication superseded by a newer full push")

func (s *Sync) isRunSuperseded(ctx context.Context) (bool, error) {
	if s.runGuard == nil {
		return false, nil
	}
	curVal, curVer, curFound, err := readMetadataKey(ctx, s.conn, s.runGuard.key)
	if err != nil {
		return false, err
	}
	return curFound != s.runGuard.found || curVal != s.runGuard.value || curVer != s.runGuard.version, nil
}

func (s *Sync) isCutoffSuperseded(ctx context.Context) (bool, error) {
	if s.cutoffGuard == nil {
		return false, nil
	}
	curVal, curVer, curFound, err := readMetadataKey(ctx, s.conn, s.cutoffGuard.key)
	if err != nil {
		return false, err
	}
	return curFound != s.cutoffGuard.found || curVal != s.cutoffGuard.value || curVer != s.cutoffGuard.version, nil
}

func (s *Sync) isDeletionSuperseded(ctx context.Context) (bool, error) {
	if superseded, err := s.isRunSuperseded(ctx); err != nil || superseded {
		return superseded, err
	}
	return s.isCutoffSuperseded(ctx)
}

// ensureRecoveryRunIfSuperseded records a must-finish full-rewrite run marker
// when a superseded push already deleted dependent rows and the superseding
// full push has already cleared the run marker. That guarantees the next watch
// or periodic push repairs any partially deleted session.
func (s *Sync) ensureRecoveryRunIfSuperseded(ctx context.Context) error {
	if s.runGuard == nil {
		return nil
	}
	curVal, curVer, curFound, err := readMetadataKey(ctx, s.conn, s.runGuard.key)
	if err != nil {
		return err
	}
	if curFound && curVal != "" {
		// Another full push is already pending and will repair the mirror.
		return nil
	}
	s.observeArchiveVersion(curVer)
	recovery := s.newFullPushRun(s.nextPushVersion(), s.runGuard.databaseID, "recovering after superseded deletion")
	recovery.MustFinish = true
	recovery.RewriteAll = true
	encoded, err := recovery.encode()
	if err != nil {
		return err
	}
	if curFound {
		_, newVer, err := replaceMetadataIfMatch(ctx, s.conn, s.runGuard.key, "", curVer, encoded)
		if err == nil {
			s.observeArchiveVersion(newVer)
		}
		return err
	}
	newVer, err := writeMetadataMonotonic(ctx, s.conn, map[string]string{s.runGuard.key: encoded}, recovery.Version)
	if err == nil {
		s.observeArchiveVersion(newVer)
	}
	return err
}

// PushWithOptions runs one push: it fingerprints the changed window,
// rewrites changed sessions (dependents first, then a version-bounded
// delete, then the session rows), applies local hard deletes, refreshes
// stars and pins, advances this archive's cursor only when every session
// succeeded, and compacts the rewritten tables after a large rewrite.
func (s *Sync) PushWithOptions(
	ctx context.Context, opts storage.PushOptions, onProgress func(storage.PushProgress),
) (storage.PushResult, error) {
	s.fullRunRecorded = false
	s.usageWritten = false
	s.pinsWritten = false
	s.evictedVectorSessions = nil
	s.runGuard = nil
	s.cutoffGuard = nil
	s.pushVersion = 0
	defer func() {
		s.runGuard = nil
		s.cutoffGuard = nil
		s.pushVersion = 0
	}()
	result, err := s.pushWithOptions(ctx, opts, onProgress)
	if err != nil {
		// The failure may come from a schema changed under this process,
		// so the next push checks the tables again.
		s.forgetEnsuredSchema()
	}
	if err != nil && opts.Full && !s.fullRunRecorded {
		// The push failed before it recorded the requested full push, so
		// nothing can resume it.
		err = storage.PushNotStartedError{Err: err}
	}
	return result, err
}

func (s *Sync) pushWithOptions(
	ctx context.Context, opts storage.PushOptions, onProgress func(storage.PushProgress),
) (storage.PushResult, error) {
	start := time.Now()
	var result storage.PushResult
	if err := s.EnsureSchema(ctx); err != nil {
		return result, err
	}
	conn := s.conn
	if onProgress != nil {
		onProgress(storage.PushProgress{Phase: "preparing"})
	}

	metaKeys := []string{
		s.archiveKey(lastPushCutoffKeyBase),
		s.archiveKey(pushScopeKeyBase),
		s.archiveKey(deletionRevisionKeyBase),
		s.archiveKey(identityRevisionKeyBase),
		s.archiveKey(mappingRevisionKeyBase),
		s.archiveKey(usageSnapshotReadyKeyBase),
		s.archiveKey(messageDialogueReadyKeyBase),
		s.archiveKey(commitLinksReadyKeyBase),
		s.archiveKey(storedCountRepairKeyBase),
		s.archiveKey(launcherRowsReadyKeyBase),
		s.archiveKey(databaseIDKeyBase),
		s.archiveKey(fullPushRunKeyBase),
		s.archiveKey(versionFloorKeyBase),
		s.archiveKey(curationFingerprintKeyBase),
		s.archiveKey(curationLocalFingerprintKeyBase),
		s.archiveKey(cursorUsageMaxIDKeyBase),
		s.archiveKey(cursorConvMaxIDKeyBase),
	}
	runKey := s.archiveKey(fullPushRunKeyBase)
	var (
		meta           map[string]string
		metaVers       map[string]uint64
		runMetaValue   string
		runMetaVersion uint64
		runMetaFound   bool
	)
	const maxStartupMetaAttempts = 5
	for attempt := 0; ; attempt++ {
		preVal, preVer, preFound, err := readMetadataKey(ctx, conn, runKey)
		if err != nil {
			return result, err
		}
		loadedMeta, loadedVers, err := readMetadataWithVersions(ctx, conn, metaKeys...)
		if err != nil {
			return result, err
		}
		if s.hooks != nil && s.hooks.afterStartupMetaRead != nil {
			if err := s.hooks.afterStartupMetaRead(); err != nil {
				return result, err
			}
		}
		postVal, postVer, postFound, err := readMetadataKey(ctx, conn, runKey)
		if err != nil {
			return result, err
		}
		midVal, midFound := loadedMeta[runKey]
		midVer := loadedVers[runKey]
		if preFound == midFound && preVal == midVal && preVer == midVer &&
			midFound == postFound && midVal == postVal && midVer == postVer {
			meta = loadedMeta
			metaVers = loadedVers
			runMetaValue, runMetaVersion, runMetaFound = midVal, midVer, midFound
			break
		}
		if attempt+1 >= maxStartupMetaAttempts {
			return result, errors.New("clickhouse sync_metadata full_push_run changed repeatedly during push startup; retry after concurrent pushes settle")
		}
	}
	storedCutoff := meta[s.archiveKey(lastPushCutoffKeyBase)]
	storedScope := meta[s.archiveKey(pushScopeKeyBase)]
	storedDeletion, _ := strconv.ParseInt(meta[s.archiveKey(deletionRevisionKeyBase)], 10, 64)
	storedIdentity, _ := strconv.ParseInt(meta[s.archiveKey(identityRevisionKeyBase)], 10, 64)
	storedMapping, _ := strconv.ParseInt(meta[s.archiveKey(mappingRevisionKeyBase)], 10, 64)
	s.runGuard = &fullPushRunGuard{
		key:     runKey,
		value:   runMetaValue,
		version: runMetaVersion,
		found:   runMetaFound,
	}
	var observedFloor uint64
	if rawFloor := meta[s.archiveKey(versionFloorKeyBase)]; rawFloor != "" {
		if parsed, err := strconv.ParseUint(rawFloor, 10, 64); err == nil {
			observedFloor = max(observedFloor, parsed)
		}
	}
	for _, ver := range metaVers {
		observedFloor = max(observedFloor, ver)
	}
	s.observeArchiveVersion(observedFloor)
	version := s.nextPushVersion()
	s.pushVersion = version
	if err := s.persistVersionFloorIfNeeded(ctx, version); err != nil {
		return result, err
	}
	cutoff, err := s.local.MirrorPushCutoff(ctx)
	if err != nil {
		return result, err
	}

	// Guard against a mistyped include project filter wiping the mirror: reject
	// any new or changed include filter that matches no local sessions. An
	// unchanged filter that previously succeeded — or started an unfinished
	// full push — is still allowed so deleting or moving its last session
	// locally can clear it (and any orphaned interrupted writes) from the mirror.
	scopeMatchesPrior := storedCutoff != "" && storedScope == s.scopeString()
	if !scopeMatchesPrior && meta[s.archiveKey(fullPushRunKeyBase)] != "" {
		if priorRun, err := parseFullPushRun(meta[s.archiveKey(fullPushRunKeyBase)]); err == nil && priorRun.Scope == s.scopeString() {
			scopeMatchesPrior = true
		}
	}
	if len(s.projects) > 0 && !scopeMatchesPrior {
		matched, err := s.local.HasSessionMatchingProjects(ctx, s.projects)
		if err != nil {
			return result, err
		}
		if !matched {
			names := s.rawProjects
			if len(names) == 0 {
				names = s.projects
			}
			return result, fmt.Errorf("project filter matches no local sessions: %s", strings.Join(names, ", "))
		}
	}

	// A rebuilt archive gets a new database ID. Ids the rebuild retired or
	// renamed are absent locally, and only a full push removes mirror rows
	// missing locally, so a changed ID forces one.
	databaseID, err := s.local.GetDatabaseID(ctx)
	if err != nil {
		return result, fmt.Errorf("loading source database generation: %w", err)
	}
	s.runGuard.databaseID = databaseID
	localDeletion, err := s.local.SessionDeletionPublicationRevision(ctx)
	if err != nil {
		return result, fmt.Errorf("reading local deletion revision: %w", err)
	}
	unchanged, err := s.unchangedSinceLastPush(ctx, opts, meta, storedCutoff, storedScope, databaseID, localDeletion)
	if err != nil {
		return result, err
	}
	if unchanged {
		log.Printf("clickhouse push: no local changes since the last push; skipping sessions")
		if s.local.ArchiveContent().UsageOnly() {
			// Clearing a usage-only archive's vectors is upkeep, like
			// repricing, that the next push without SkipIfUnchanged does.
			result.Vectors.Skipped, result.Vectors.SkippedReason = true, usageOnlyVectorsReason
			result.Duration = time.Since(start)
			return result, nil
		}
		// The vector phase decides for itself whether it has work: a scoped
		// one has none, and a generation-wide one may find vector-only
		// changes.
		var vectorScope []string
		if opts.ScopeVectorsToChangedSessions {
			vectorScope = []string{}
		} else if s.vectorSource != nil {
			// A generation-wide vector phase with a source can write, so it
			// must not write to a mirror a newer AgentsView wrote.
			if err := CheckDataVersionCompat(ctx, conn); err != nil {
				return result, err
			}
		}
		result.Vectors, err = s.pushVectors(ctx, 0, nil, vectorScope, nil, onProgress)
		if err != nil {
			return result, fmt.Errorf("vector push: %w", err)
		}
		result.Duration = time.Since(start)
		return result, nil
	}
	if err := CheckDataVersionCompat(ctx, conn); err != nil {
		return result, err
	}
	full, reason := s.decideFull(opts, storedCutoff, storedScope)
	if !full && meta[s.archiveKey(databaseIDKeyBase)] != databaseID {
		full, reason = true, "archive was rebuilt"
	}
	if !full && meta[s.archiveKey(usageSnapshotReadyKeyBase)] == "" {
		full, reason = true, "preparing complete usage snapshots"
	}
	if !full && meta[s.archiveKey(commitLinksReadyKeyBase)] == "" {
		full, reason = true, "backfilling commit links"
	}
	if !full && meta[s.archiveKey(messageDialogueReadyKeyBase)] == "" {
		full, reason = true, "preparing message dialogue"
	}
	if !full && meta[s.archiveKey(launcherRowsReadyKeyBase)] == "" {
		full, reason = true, "republishing launcher provenance"
	}
	// Rows from before stored_message_count, the current dashboard facts, or
	// content fingerprints, or from an older writer, stay in the old format
	// until a full push republishes them.
	repairing := meta[s.archiveKey(storedCountRepairKeyBase)] != ""
	if !repairing {
		var unknown uint64
		if err := conn.QueryRowContext(ctx,
			"SELECT count() FROM sessions WHERE source_archive_id = ? AND NOT ("+currentSessionRowSQL+")",
			s.archiveID, dashboardFactsVersion,
		).Scan(&unknown); err != nil {
			return result, fmt.Errorf("reading clickhouse session rows in an older format: %w", err)
		}
		if unknown > 0 {
			// Republishing fills the NULLs before every session lands, so keep repairing until a push finishes cleanly.
			if err := writeMetadata(ctx, conn, map[string]string{s.archiveKey(storedCountRepairKeyBase): "1"}); err != nil {
				return result, err
			}
			repairing = true
		}
	}
	if !full && repairing {
		full, reason = true, "republishing session rows from an older format"
	}
	if !full && storedDeletion > localDeletion {
		full, reason = true, "local deletion journal was reset"
	}
	// An unfinished full push stays full until one finishes. Resuming keeps
	// the sessions it already wrote, so restarts converge.
	run, pending, resumed := s.pendingFullPushRun(meta[s.archiveKey(fullPushRunKeyBase)], databaseID)
	if resumed && run.Errored && !run.MustFinish && !full {
		// Before runs were recorded, the push after one that ended with
		// session errors was incremental unless a trigger above persisted.
		// A run that does not match this push, or that replaced one that did
		// not, may have deleted sessions this scope keeps. Only a full push
		// writes back sessions older than the stored cutoff, so such runs stay.
		log.Printf("clickhouse push: dropping the unfinished full push (%s); it ended with session errors and nothing else requires a full push",
			run.Reason)
		replaced, newVer, err := replaceMetadataIfMatch(ctx, conn, runKey, runMetaValue, runMetaVersion, "")
		if err != nil {
			return result, err
		}
		if !replaced {
			return result, errors.New("clickhouse sync_metadata full_push_run changed while clearing errored full push; retry after concurrent pushes settle")
		}
		s.observeArchiveVersion(newVer)
		runMetaValue, runMetaVersion, runMetaFound = "", newVer, true
		s.runGuard.value = runMetaValue
		s.runGuard.version = runMetaVersion
		s.runGuard.found = runMetaFound
		pending, resumed = false, false
	}
	// A full push rewrites only the sessions whose mirror rows differ from
	// the archive, except when the rows it must fix are ones the
	// fingerprints cannot see: --full asks for every session as a repair,
	// and rows written before message dialogue or complete usage snapshots
	// existed lack them while their fingerprints still match.
	rewriteAll := full && (opts.RewriteUnchanged ||
		meta[s.archiveKey(messageDialogueReadyKeyBase)] == "" ||
		meta[s.archiveKey(usageSnapshotReadyKeyBase)] == "")
	if resumed && run.RewriteAll {
		rewriteAll = true
	} else if resumed && rewriteAll {
		// The unfinished run skipped sessions this push must rewrite.
		log.Printf("clickhouse push: starting over instead of resuming the unfinished full push (%s); this push must rewrite every session",
			run.Reason)
		resumed = false
	}
	// A run that replaces one it cannot resume takes over that run's duty to
	// finish without errors.
	mustFinish := pending && (!resumed || run.MustFinish)
	// The resync before a CLI --full push leaves a run that cannot resume,
	// but --full discards it either way, so report the discard for both.
	discardedRun := pending && opts.Full
	if resumed && opts.Full {
		// A requested full push starts its own run; with --full it rewrites
		// every session, including ones the unfinished run wrote.
		log.Printf("clickhouse push: full push requested; starting over instead of resuming the unfinished full push (%s)", run.Reason)
		resumed = false
	}
	switch {
	case resumed:
		full, reason = true, "resuming an unfinished full push, started because: "+run.Reason
	case pending:
		full = true
		if reason == "" {
			reason = run.Reason
		}
	}
	result.Full = full
	switch {
	case discardedRun:
		result.FullReason = reason + "; discarded an unfinished full push"
	case reason != "requested":
		result.FullReason = reason
	}
	if full {
		log.Printf("clickhouse push: full push (%s)", reason)
	}

	if err := s.syncMachineMetadata(ctx, version); err != nil {
		return result, err
	}
	if err := s.syncModelPricing(ctx); err != nil {
		return result, err
	}
	if err := s.syncCursorUsageEvents(ctx, databaseID); err != nil {
		return result, err
	}
	// The run that wrote the record already priced the whole mirror. A push
	// that keeps unchanged sessions keeps their prices too and prices the
	// rows it writes batch by batch.
	if s.pricer, err = s.syncUsagePrices(ctx, rewriteAll && !resumed); err != nil {
		return result, err
	}
	if full && !resumed {
		run = s.newFullPushRun(version, databaseID, reason)
		run.MustFinish = mustFinish
		run.RewriteAll = rewriteAll
		encoded, err := run.encode()
		if err != nil {
			return result, err
		}
		if s.hooks != nil && s.hooks.beforeFullRunRecord != nil {
			if err := s.hooks.beforeFullRunRecord(); err != nil {
				return result, err
			}
		}
		newRunVer, applied, err := writeMetadataGuarded(ctx, conn, map[string]string{runKey: encoded}, version, metadataMatchGuard{
			key:     runKey,
			value:   runMetaValue,
			version: runMetaVersion,
			found:   runMetaFound,
		})
		if err != nil {
			return result, err
		}
		if !applied {
			return result, errors.New("clickhouse sync_metadata full_push_run changed while starting full push; retry after concurrent pushes settle")
		}
		s.observeArchiveVersion(newRunVer)
		runMetaValue = encoded
		runMetaVersion = newRunVer
		runMetaFound = true
		s.runGuard.value = runMetaValue
		s.runGuard.version = runMetaVersion
		s.runGuard.found = runMetaFound
		s.fullRunRecorded = true
	}
	if !full {
		cutoffKey := s.archiveKey(lastPushCutoffKeyBase)
		cutoffVal, cutoffFound := meta[cutoffKey]
		s.cutoffGuard = &metadataMatchGuard{
			key:     cutoffKey,
			value:   cutoffVal,
			version: metaVers[cutoffKey],
			found:   cutoffFound,
		}
		if err := s.applyDeletionDelta(ctx, storedDeletion, localDeletion, &result); err != nil {
			return result, err
		}
	}
	if err := s.pruneUnownedSessionsMissingLocally(ctx, full, &result); err != nil {
		return result, err
	}

	since := storedCutoff
	if full {
		since = ""
	}
	candidates, err := s.local.ListSessionsForMirrorWindow(ctx, since, nil, nil)
	if err != nil {
		return result, fmt.Errorf("listing sessions for clickhouse push: %w", err)
	}
	db.SortSessionsNewestFirst(candidates)
	inScope, outOfScope := s.partitionPushScope(candidates)
	if err := s.deleteResidentSessions(ctx, sessionIDs(outOfScope), &result); err != nil {
		return result, err
	}

	fingerprints, messageRows, err := s.sessionFingerprints(ctx, inScope, onProgress)
	if err != nil {
		return result, err
	}
	writes, resumedMessages, err := s.planSessionWrites(ctx, inScope, fingerprints, messageRows, writePlan{
		full: full, rewriteAll: rewriteAll, resumed: resumed, runVersion: run.Version,
		// Commit links written before the current format need rewriting even
		// where nothing else changed.
		commitLinks: full && meta[s.archiveKey(commitLinksReadyKeyBase)] == "",
	}, &result)
	if err != nil {
		return result, err
	}
	var toWrite, changed []db.Session
	var unchangedInScope []string
	for _, sess := range inScope {
		w := writes[sess.ID]
		if w.any() {
			toWrite = append(toWrite, sess)
		} else if !full {
			unchangedInScope = append(unchangedInScope, sess.ID)
		}
		if w.row {
			changed = append(changed, sess)
		}
	}

	failed := map[string]struct{}{}
	skippedConflicts := map[string]struct{}{}
	batchSize := cmp.Or(s.sessionBatchSize, sessionPushBatchSize)
	for offset := 0; offset < len(toWrite); offset += batchSize {
		end := min(offset+batchSize, len(toWrite))
		if err := s.pushBatchWithRetry(
			ctx, toWrite[offset:end], writes, fingerprints, version,
			offset, len(toWrite), &result, onProgress,
			failed, skippedConflicts,
		); err != nil {
			return result, err
		}
	}
	if len(skippedConflicts) > 0 {
		changed = slices.DeleteFunc(changed, func(sess db.Session) bool {
			_, conflicted := skippedConflicts[sess.ID]
			return conflicted
		})
	}
	if result.SessionRowsOnly > 0 || result.CommitLinksOnly > 0 {
		log.Printf("clickhouse push: rewrote only the session row of %d session(s) and only the commit links of %d whose other rows already matched",
			result.SessionRowsOnly, result.CommitLinksOnly)
	}
	if result.SessionsAppended > 0 {
		log.Printf("clickhouse push: kept the earlier message rows of %d session(s) and wrote the rest", result.SessionsAppended)
	}

	if err := s.adoptPendingUsageModels(ctx); err != nil {
		return result, err
	}
	if full {
		if err := s.deleteSessionsMissingLocally(ctx, sessionIDs(inScope), &result); err != nil {
			return result, err
		}
	}
	if err := s.replaceRetainedCommitLinks(ctx, version); err != nil {
		return result, err
	}
	pushedIDs := make(map[string]struct{}, len(toWrite))
	for _, sess := range toWrite {
		if _, isFailed := failed[sess.ID]; isFailed {
			continue
		}
		if _, isConflict := skippedConflicts[sess.ID]; isConflict {
			continue
		}
		pushedIDs[sess.ID] = struct{}{}
	}
	if s.hooks != nil && s.hooks.beforeCuration != nil {
		if err := s.hooks.beforeCuration(); err != nil {
			return result, err
		}
	}
	supersededRun, err := s.isRunSuperseded(ctx)
	if err != nil {
		return result, err
	}
	identityRevision := storedIdentity
	mappingRevision := storedMapping
	if supersededRun {
		log.Printf("clickhouse push: another full push run superseded this push; skipping curation, vectors, and metadata updates")
		result.Vectors.Skipped = true
		result.Vectors.SkippedReason = "superseded by a newer full push"
	} else {
		curationVersion := max(s.nextPushVersion(), version+1)
		if err := s.refreshCurationIfChanged(ctx, curationVersion, pushedIDs, full); err != nil {
			return result, err
		}

		// A full push re-checks every session's vectors: a resumed one must
		// still cover sessions the unfinished run wrote before it stopped.
		var vectorScope []string
		if opts.ScopeVectorsToChangedSessions && !full && !opts.FullVectors {
			vectorScope = sessionIDs(changed)
		}
		var vectorsFullSince uint64
		switch {
		case rewriteAll:
			vectorsFullSince = run.Version
		case opts.FullVectors:
			vectorsFullSince = version
		}
		result.Vectors, err = s.pushVectors(
			ctx, vectorsFullSince, opts.FullVectorSessions, vectorScope,
			failed, onProgress,
		)
		if err != nil {
			return result, fmt.Errorf("vector push: %w", err)
		}

		if result.Errors == 0 {
			supersededRun, err = s.isRunSuperseded(ctx)
			if err != nil {
				return result, err
			}
			if supersededRun {
				log.Printf("clickhouse push: another full push run superseded this push; skipping project identity and worktree mapping updates")
			} else {
				identityRevision, err = s.syncProjectIdentityObservations(
					ctx, storedIdentity, full, sessionIDs(changed),
				)
				if errors.Is(err, errMetadataRunSuperseded) {
					supersededRun = true
					log.Printf("clickhouse push: another full push run superseded project identity publication")
				} else if err != nil {
					return result, err
				}
			}
			if !supersededRun {
				mappingRevision, err = s.syncWorktreeMappings(ctx, storedMapping, full)
				if errors.Is(err, errMetadataRunSuperseded) {
					supersededRun = true
					log.Printf("clickhouse push: another full push run superseded worktree mapping publication")
				} else if err != nil {
					return result, err
				}
			}
		} else {
			log.Printf(
				"clickhouse push: skipping identity and mapping refresh after %d session push errors",
				result.Errors,
			)
		}
	}

	if result.Errors == 0 {
		// Re-check whether a newer same-archive full push superseded our
		// run marker (including a full push that already completed and cleared
		// the marker at a newer push_version). Never clear a newer marker or
		// overwrite a newer completed push's scope and cutoffs.
		if !supersededRun {
			supersededRun, err = s.isRunSuperseded(ctx)
			if err != nil {
				return result, err
			}
		}
		if !supersededRun && !full && result.SkippedUnchanged > 0 && len(unchangedInScope) > 0 {
			// Ensure every session this incremental push skipped as unchanged
			// is still present and owned in ClickHouse before advancing
			// last_push_cutoff past it: a concurrent deletion push could have
			// removed it after planSessionWrites while leaving last_push_cutoff
			// unchanged.
			ownedNow, foreignNow, err := s.classifyResidentSessions(ctx, unchangedInScope)
			if err != nil {
				return result, err
			}
			for _, id := range unchangedInScope {
				if !ownedNow[id] && !foreignNow[id] {
					supersededRun = true
					log.Printf("clickhouse push: unchanged session %s vanished during incremental push; holding back cutoff for recovery", id)
					break
				}
			}
		}
		if supersededRun {
			log.Printf("clickhouse push: another full push run superseded this push; keeping newer run marker and metadata")
			if result.DeletedStale > 0 {
				if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
					return result, err
				}
			}
		} else {
			completionVersion := max(s.nextPushVersion(), version)
			pushed := map[string]string{
				s.archiveKey(lastPushCutoffKeyBase):   cutoff,
				s.archiveKey(lastPushAtKeyBase):       time.Now().UTC().Format(time.RFC3339),
				s.archiveKey(lastPushMachineKeyBase):  s.machine,
				s.archiveKey(pushScopeKeyBase):        s.scopeString(),
				s.archiveKey(deletionRevisionKeyBase): strconv.FormatInt(localDeletion, 10),
				s.archiveKey(identityRevisionKeyBase): strconv.FormatInt(identityRevision, 10),
				s.archiveKey(mappingRevisionKeyBase):  strconv.FormatInt(mappingRevision, 10),
				s.archiveKey(databaseIDKeyBase):       databaseID,
				s.archiveKey(versionFloorKeyBase):     strconv.FormatUint(completionVersion, 10),
			}
			if meta[s.archiveKey(usageSnapshotReadyKeyBase)] == "" {
				var completed string
				if err := conn.QueryRowContext(ctx, "SELECT toString(toUnixTimestamp(now()))").Scan(&completed); err != nil {
					return result, fmt.Errorf("reading usage snapshot completion time: %w", err)
				}
				pushed[s.archiveKey(usageSnapshotReadyKeyBase)] = completed
			}
			if repairing {
				pushed[s.archiveKey(storedCountRepairKeyBase)] = ""
			}
			if full {
				pushed[s.archiveKey(launcherRowsReadyKeyBase)] = cutoff
				pushed[s.archiveKey(messageDialogueReadyKeyBase)] = cutoff
				pushed[s.archiveKey(commitLinksReadyKeyBase)] = cutoff
				pushed[runKey] = ""
			}
			if s.hooks != nil && s.hooks.beforeCompletionMetadata != nil {
				if err := s.hooks.beforeCompletionMetadata(); err != nil {
					return result, err
				}
			}
			completionGuards := []metadataMatchGuard{{
				key:     runKey,
				value:   runMetaValue,
				version: runMetaVersion,
				found:   runMetaFound,
			}}
			if !full {
				for _, base := range []string{
					lastPushCutoffKeyBase,
					deletionRevisionKeyBase,
					identityRevisionKeyBase,
					mappingRevisionKeyBase,
				} {
					k := s.archiveKey(base)
					val, found := meta[k]
					completionGuards = append(completionGuards, metadataMatchGuard{
						key:     k,
						value:   val,
						version: metaVers[k],
						found:   found,
					})
				}
			}
			writtenMetaVer, applied, err := writeMetadataGuarded(ctx, conn, pushed, completionVersion, completionGuards...)
			if err != nil {
				return result, err
			}
			if !applied {
				log.Printf("clickhouse push: another push superseded completion metadata publication; keeping newer run marker and metadata")
				if result.DeletedStale > 0 {
					if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
						return result, err
					}
				}
			} else {
				s.observeArchiveVersion(writtenMetaVer)
				if err := writeSharedSchemaMetaIfNeeded(ctx, conn); err != nil {
					return result, err
				}
				if !full {
					if supersededAfter, err := s.isRunSuperseded(ctx); err != nil {
						return result, err
					} else if supersededAfter {
						// A concurrent full push changed full_push_run at the same
						// instant this incremental push published progress keys;
						// ensure a full push remains pending so the next push
						// reconciles scope and cutoffs cleanly.
						if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
							return result, err
						}
					}
				}
			}
		}
		// Reads prepare the rows of the sessions pushed since the last
		// refresh themselves, so refresh prepared usage once that work
		// grows past its limit and the last refresh is old enough, instead
		// of waiting for the schedule.
		// A failed trigger is retried by the next push that writes, and
		// where the view refreshes it, by the view's daily refresh.
		started, err := refreshPreparedUsage(ctx, conn, s.usageWritten, s.preparedUsageSpacing)
		if err != nil {
			log.Printf("clickhouse push: prepared usage is behind; usage reads stay correct but slower: %v", err)
		}
		// Usage reads add the rollup's sums only while it was built from the
		// rows prepared_usage holds, so build it once those rows change.
		if err := refreshUsageRollup(ctx, conn, started); err != nil {
			log.Printf("clickhouse push: the usage rollup is behind; usage reads stay correct but slower: %v", err)
		}
	}
	if full && result.Errors > 0 {
		run.Errored = true
		encoded, err := run.encode()
		if err != nil {
			return result, err
		}
		if replaced, newVer, err := replaceMetadataIfMatch(ctx, conn, runKey, runMetaValue, runMetaVersion, encoded); err != nil {
			return result, err
		} else if replaced {
			s.observeArchiveVersion(newVer)
		}
	}
	// A push with session errors leaves its full push run to resume, and
	// the resumed push counts this push's writes again, so only a clean push
	// compacts: the run that finishes merges everything it wrote once.
	if result.Errors == 0 {
		if err := s.compactAfterRewrite(ctx, result.MessagesPushed+resumedMessages); err != nil {
			return result, err
		}
	}
	// A push replaces the tables it maintains, such as prepared usage and
	// the usage rollup, with identical ones, so a clean push leaves the
	// state the schema step recorded. A different state, such as a table
	// dropped during the push, or session errors, which may come from one,
	// leave the next push to check the tables again.
	if result.Errors > 0 || !schemaUnchangedSinceEnsured(ctx, conn, s.schemaKey) {
		s.forgetEnsuredSchema()
	}
	result.Duration = time.Since(start)
	return result, nil
}

// unchangedSinceLastPush reports whether a change-triggered push has
// nothing to write: no option asks for more, nothing requires a full push,
// and the archive holds no session, deletion, project identity, worktree
// mapping, star, pin, or Cursor usage change since the last push finished
// cleanly. meta holds the metadata the push read, and storedCutoff and
// storedScope the cutoff and scope stored in it. The checks read only the
// local archive.
//
// The push it skips would also refresh machine labels, model prices, usage
// prices, retained commit links, prepared usage, and the usage rollup, clear
// a usage-only archive's vectors, and prune rows the archive no longer owns.
// None of them depends on this archive's sessions changing, so the next push
// without SkipIfUnchanged, such as a watcher's interval push, does them.
func (s *Sync) unchangedSinceLastPush(
	ctx context.Context, opts storage.PushOptions, meta map[string]string,
	storedCutoff, storedScope, databaseID string, localDeletion int64,
) (bool, error) {
	if !opts.SkipIfUnchanged || opts.RewriteUnchanged ||
		opts.FullVectors || len(opts.FullVectorSessions) > 0 {
		return false, nil
	}
	if full, _ := s.decideFull(opts, storedCutoff, storedScope); full {
		return false, nil
	}
	// Each of these starts a full push or finishes one.
	for _, base := range []string{
		usageSnapshotReadyKeyBase, messageDialogueReadyKeyBase, commitLinksReadyKeyBase, launcherRowsReadyKeyBase,
	} {
		if meta[s.archiveKey(base)] == "" {
			return false, nil
		}
	}
	if meta[s.archiveKey(databaseIDKeyBase)] != databaseID ||
		meta[s.archiveKey(storedCountRepairKeyBase)] != "" ||
		meta[s.archiveKey(fullPushRunKeyBase)] != "" ||
		meta[s.archiveKey(deletionRevisionKeyBase)] != strconv.FormatInt(localDeletion, 10) {
		return false, nil
	}
	identity, err := s.local.ProjectIdentityPublicationRevision(ctx)
	if err != nil {
		return false, err
	}
	mapping, err := s.local.WorktreeMappingPublicationRevision(ctx)
	if err != nil {
		return false, err
	}
	if meta[s.archiveKey(identityRevisionKeyBase)] != strconv.FormatInt(identity, 10) ||
		meta[s.archiveKey(mappingRevisionKeyBase)] != strconv.FormatInt(mapping, 10) {
		return false, nil
	}
	candidates, err := s.local.ListSessionsForMirrorWindow(ctx, storedCutoff, nil, nil)
	if err != nil {
		return false, fmt.Errorf("listing sessions for clickhouse push: %w", err)
	}
	if len(candidates) > 0 {
		return false, nil
	}
	if !s.isFiltered() {
		for _, key := range []string{cursorUsageMaxIDKeyBase, cursorConvMaxIDKeyBase} {
			events, _, err := s.pendingCursorUsageEvents(ctx, meta[s.archiveKey(key)], databaseID)
			if err != nil {
				return false, err
			}
			if len(events) > 0 {
				return false, nil
			}
		}
	}
	snap, err := s.loadCurationSnapshot(ctx)
	if err != nil {
		return false, err
	}
	localCuration, err := curationLocalFingerprint(snap)
	if err != nil {
		return false, err
	}
	return meta[s.archiveKey(curationFingerprintKeyBase)] != "" &&
		localCuration == meta[s.archiveKey(curationLocalFingerprintKeyBase)], nil
}

func (s *Sync) archiveKey(base string) string {
	return archiveMetadataKey(base, s.archiveID)
}

func (s *Sync) decideFull(opts storage.PushOptions, storedCutoff, storedScope string) (bool, string) {
	switch {
	case opts.Full:
		return true, "requested"
	case storedCutoff == "":
		return true, "first push from this archive"
	case storedScope != s.scopeString():
		return true, "push scope changed"
	}
	return false, ""
}

// partitionPushScope splits window candidates by this Sync's project scope
// in Go. The window is listed without project filters so a session whose
// project moved out of scope is still seen and its mirror rows removed.
func (s *Sync) partitionPushScope(candidates []db.Session) (inScope, outOfScope []db.Session) {
	if !s.isFiltered() {
		return candidates, nil
	}
	for _, sess := range candidates {
		if db.ProjectMatchesPushScope(sess.Project, s.projects, s.excludeProjects) {
			inScope = append(inScope, sess)
		} else {
			outOfScope = append(outOfScope, sess)
		}
	}
	return inScope, outOfScope
}

func sessionIDs(sessions []db.Session) []string {
	ids := make([]string, len(sessions))
	for i, sess := range sessions {
		ids[i] = sess.ID
	}
	return ids
}

// sessionWrite says what a push writes for one session.
type sessionWrite struct {
	// row rewrites the session row and its usage snapshot.
	row bool
	// content rewrites every dependent table under the push's version. It
	// comes with row.
	content bool
	// commitLinks rewrites the session's commit links alone.
	commitLinks bool
	// keptContent is the content fingerprint that let the push keep the
	// dependent rows, keptVersion their content version, which the
	// rewritten session row records as content_version, and
	// keptRowsVersion their newest version, which it records as
	// rows_version.
	keptContent     string
	keptVersion     uint64
	keptRowsVersion uint64
	// keptHashes are the message row hashes the mirror's session row
	// records. A row-only write records them again. With content,
	// keepMessages > 0 is the number of messages the mirror stores, and asks
	// the push to keep the rows before the first one that changed. The batch
	// lowers it to the most leading messages whose rows keptHashes shows are
	// the local ones, and rewrites the session if there are none.
	keptHashes   messageRowHashes
	keepMessages int
}

func (w sessionWrite) any() bool { return w.row || w.commitLinks }

var rewriteSession = sessionWrite{row: true, content: true}

// currentSessionRowSQL is true for a session row in the current format. Its
// one parameter is dashboardFactsVersion. A row without a content
// fingerprint, such as one written before content fingerprints existed,
// makes any later change to its session fields rewrite every table, so
// the repair push republishes the row to record it.
const currentSessionRowSQL = `stored_message_count IS NOT NULL AND dashboard_facts_version = ?
	AND agentsview_content_fingerprint != '' AND is_launched IS NOT NULL`

// mirrorSession is what the mirror's session row records about the rows a
// push wrote for the session.
type mirrorSession struct {
	fingerprint, contentFingerprint, archiveID, snapshotArchiveID, claimArchiveID, machine, claimMachine string
	contentVersion, rowsVersion, sessionVersion, snapshotVersion, claimVersion, claimRetiredVersion      uint64
	// hashes are the message row hashes of the storedMessages messages the
	// mirror holds.
	hashes         messageRowHashes
	storedMessages int
	// hasSession reports whether a row exists in sessions.
	hasSession bool
	// rowCurrent reports a row in the current format: a stored message
	// count, dashboard facts at dashboardFactsVersion, and a content
	// fingerprint.
	rowCurrent bool
}

// effectiveOwner returns the archive and machine currently owning this mirror
// session under the shared (push_version, rank) precedence where rank orders
// sessions > usage_session_snapshots > sync_metadata write claims. When
// usage_session_snapshots wins for a different archive than sessions, machine
// is empty because usage_session_snapshots does not record machine.
func (m mirrorSession) effectiveOwner() (archiveID, machine string) {
	var bestVersion uint64
	consider := func(aid, mach string, version uint64) {
		if aid == "" {
			return
		}
		if archiveID == "" || version > bestVersion {
			archiveID = aid
			machine = mach
			bestVersion = version
		}
	}
	consider(m.archiveID, m.machine, m.sessionVersion)
	snapMachine := ""
	if m.hasSession && m.archiveID == m.snapshotArchiveID {
		snapMachine = m.machine
	}
	consider(m.snapshotArchiveID, snapMachine, m.snapshotVersion)
	consider(m.claimArchiveID, m.claimMachine, m.claimVersion)
	if archiveID == "" {
		machine = m.machine
	}
	return archiveID, machine
}

// effectiveArchiveID returns the archive currently owning this mirror session
// under the shared (push_version, rank) precedence where rank orders
// sessions > usage_session_snapshots > sync_metadata write claims. Every Go
// ownership check and foreignOwnershipGuardSQL apply this exact same ordering.
func (m mirrorSession) effectiveArchiveID() string {
	archiveID, _ := m.effectiveOwner()
	return archiveID
}

func formatConflictOwner(archiveID, machine string) string {
	switch {
	case archiveID != "" && machine != "":
		return fmt.Sprintf("archive %q (machine %q)", archiveID, machine)
	case archiveID != "":
		return fmt.Sprintf("archive %q", archiveID)
	default:
		return fmt.Sprintf("machine %q", machine)
	}
}

// isForeignSessionOwner reports whether a mirror session row belongs to a
// different archive (or, for legacy rows without source_archive_id, a
// different machine).
func isForeignSessionOwner(mirrorArchiveID, mirrorMachine, selfArchiveID, selfMachine string) bool {
	if mirrorArchiveID != "" {
		return mirrorArchiveID != selfArchiveID
	}
	return mirrorMachine != "" && mirrorMachine != selfMachine
}

// planSessionWrite decides what a push writes for a session from its local
// fingerprints and the mirror's row. When the mirror row belongs to another
// archive (or another machine for legacy rows without an archive ID), it
// reports conflict=true with an empty write so callers skip the session. A
// session the mirror lacks is written in full, which repairs rows lost to a
// failed earlier push. Dependent rows stay when the stored fingerprint shows
// they hold the local content: either the whole fingerprint matches, or the
// content fingerprint does. The session row stays only when, in addition, its
// fingerprint and facts are current and, for a full push, it names this
// archive (adopting legacy rows without an archive ID for this machine). When
// the content differs and the mirror's row records hashes of its message rows,
// the plan asks to keep the rows before the first changed message; the batch
// rewrites the whole session if none match.
func planSessionWrite(
	local sessionFingerprint, stored mirrorSession, found bool, archiveID, machine string, full bool,
) (sessionWrite, bool) {
	if !found {
		return rewriteSession, false
	}
	if isForeignSessionOwner(stored.effectiveArchiveID(), stored.machine, archiveID, machine) {
		return sessionWrite{}, true
	}
	if stored.archiveID != "" && stored.archiveID != archiveID {
		return rewriteSession, false
	}
	if stored.claimArchiveID == archiveID && stored.claimVersion > 0 {
		return rewriteSession, false
	}
	sameContent := local.full == stored.fingerprint ||
		(stored.contentFingerprint != "" && local.content == stored.contentFingerprint)
	if !sameContent {
		if stored.hashes.all == "" || stored.storedMessages == 0 {
			return rewriteSession, false
		}
		return sessionWrite{
			row: true, content: true, keptVersion: stored.contentVersion, keptRowsVersion: stored.rowsVersion,
			keptHashes: stored.hashes, keepMessages: stored.storedMessages,
		}, false
	}
	if local.full == stored.fingerprint && stored.rowCurrent && (!full || stored.archiveID == archiveID) {
		return sessionWrite{}, false
	}
	return sessionWrite{
		row: true, keptContent: local.content, keptVersion: stored.contentVersion,
		keptRowsVersion: stored.rowsVersion,
		keptHashes:      stored.hashes,
	}, false
}

// writePlan carries the push-wide inputs of planSessionWrites.
type writePlan struct {
	full, rewriteAll, resumed bool
	// runVersion is the version of the full push run being resumed.
	runVersion uint64
	// commitLinks asks for every kept session's commit links to be rewritten.
	commitLinks bool
}

// planSessionWrites decides what the push writes for each candidate and
// counts the sessions it skips. Sessions already owned by another archive or
// machine are skipped and counted in SkippedConflicts rather than overwritten.
// When the push resumes a full push run, it also returns the message rows the
// run's earlier attempts wrote for the sessions this push keeps, so a resumed
// run compacts like one that ran straight through.
func (s *Sync) planSessionWrites(
	ctx context.Context, sessions []db.Session, fingerprints map[string]sessionFingerprint,
	messageRows map[string]int, plan writePlan, result *storage.PushResult,
) (writes map[string]sessionWrite, resumedMessages int, err error) {
	writes = make(map[string]sessionWrite, len(sessions))
	stored, err := s.readMirrorSessions(ctx, sessionIDs(sessions))
	if err != nil {
		return nil, 0, err
	}
	if plan.rewriteAll {
		var runStored map[string]string
		if plan.resumed {
			if runStored, err = s.readRunFingerprints(ctx, plan.runVersion); err != nil {
				return nil, 0, err
			}
		}
		for _, sess := range sessions {
			pushedMachine := db.MirroredSessionMachine(sess, s.machine)
			if mirror, found := stored[sess.ID]; found && isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
				ownerArchive, ownerMachine := mirror.effectiveOwner()
				log.Printf("clickhouse push: session %s: skipping — owned by %s, this pusher is archive %q (machine %q)",
					sess.ID, formatConflictOwner(ownerArchive, ownerMachine), s.archiveID, pushedMachine)
				result.SkippedConflicts++
				continue
			}
			// A resumed run counts a session as done when it wrote the session
			// as it is now and no newer unretired own claim indicates an
			// interrupted deletion or rewrite. A session missing from runStored
			// reads back as "".
			mirror := stored[sess.ID]
			hasActiveOwnClaim := mirror.claimArchiveID == s.archiveID && mirror.claimVersion > 0
			if plan.resumed && !hasActiveOwnClaim && fingerprints[sess.ID].full == runStored[sess.ID] {
				result.SkippedResumed++
				resumedMessages += messageRows[sess.ID]
				continue
			}
			writes[sess.ID] = rewriteSession
		}
		return writes, resumedMessages, nil
	}
	for _, sess := range sessions {
		mirror, found := stored[sess.ID]
		pushedMachine := db.MirroredSessionMachine(sess, s.machine)
		w, conflict := planSessionWrite(fingerprints[sess.ID], mirror, found, s.archiveID, pushedMachine, plan.full)
		if conflict {
			ownerArchive, ownerMachine := mirror.effectiveOwner()
			if ownerArchive != "" {
				log.Printf("clickhouse push: session %s: skipping — owned by %s, this pusher is archive %q (machine %q)",
					sess.ID, formatConflictOwner(ownerArchive, ownerMachine), s.archiveID, pushedMachine)
			} else {
				log.Printf("clickhouse push: session %s: skipping — already owned by machine %q, this pusher is %q",
					sess.ID, ownerMachine, pushedMachine)
			}
			result.SkippedConflicts++
			continue
		}
		if plan.commitLinks && !w.content {
			w.commitLinks = true
		}
		if !w.any() {
			result.SkippedUnchanged++
		}
		// The run's earlier attempts wrote this session's content when the
		// kept content is at least as new as the run.
		if plan.resumed && found && !w.content && mirror.contentVersion >= plan.runVersion {
			resumedMessages += messageRows[sess.ID]
		}
		writes[sess.ID] = w
	}
	return writes, resumedMessages, nil
}

// readMirrorSessions reads what the mirror's session rows record about the
// given sessions. A session without a row is absent from the result.
func (s *Sync) readMirrorSessions(ctx context.Context, ids []string) (map[string]mirrorSession, error) {
	out := make(map[string]mirrorSession, len(ids))
	for batch := range idBatches(ids) {
		placeholders, args := inArgs(batch)
		if err := func() error {
			rows, err := s.conn.QueryContext(ctx, `SELECT id, agentsview_push_fingerprint,
					agentsview_content_fingerprint, source_archive_id, machine, content_version, rows_version,
					agentsview_message_rows_fingerprint, agentsview_leading_message_rows_fingerprint,
					agentsview_message_rows_checkpoints, ifNull(stored_message_count, 0),
					`+currentSessionRowSQL+`, push_version
				FROM sessions WHERE id IN (`+placeholders+")",
				slices.Concat([]any{dashboardFactsVersion}, args)...)
			if err != nil {
				return fmt.Errorf("reading clickhouse session fingerprints: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var m mirrorSession
				var rowCurrent uint8
				var storedMessages int64
				if err := rows.Scan(&id, &m.fingerprint, &m.contentFingerprint, &m.archiveID,
					&m.machine, &m.contentVersion, &m.rowsVersion, &m.hashes.all, &m.hashes.leading,
					&m.hashes.checkpoints, &storedMessages, &rowCurrent, &m.sessionVersion); err != nil {
					return fmt.Errorf("scanning clickhouse session fingerprint: %w", err)
				}
				m.hasSession = true
				m.rowCurrent = rowCurrent != 0
				m.storedMessages = int(storedMessages)
				out[id] = m
			}
			if err := rows.Err(); err != nil {
				return err
			}
			rows.Close()

			// Read usage_session_snapshots and active sync_metadata write
			// claims for every batch ID so effectiveArchiveID evaluates the
			// same (push_version, rank) precedence as foreignOwnershipGuardSQL
			// even when a competing higher-version claim or snapshot exists
			// alongside an older sessions row.
			snapRows, err := s.conn.QueryContext(ctx,
				"SELECT id, source_archive_id, push_version FROM "+usageSessionSnapshotTable+
					" WHERE id IN ("+placeholders+")", args...)
			if err != nil {
				return fmt.Errorf("reading clickhouse snapshot ownership: %w", err)
			}
			defer snapRows.Close()
			for snapRows.Next() {
				var id, archiveID string
				var snapVersion uint64
				if err := snapRows.Scan(&id, &archiveID, &snapVersion); err != nil {
					return fmt.Errorf("scanning clickhouse snapshot ownership: %w", err)
				}
				if archiveID != "" {
					m := out[id]
					m.snapshotArchiveID = archiveID
					m.snapshotVersion = snapVersion
					out[id] = m
				}
			}
			if err := snapRows.Err(); err != nil {
				return err
			}
			snapRows.Close()

			claims, retiredClaims, err := s.readSessionClaimState(ctx, batch)
			if err != nil {
				return err
			}
			for id, claim := range claims {
				m := out[id]
				m.claimArchiveID = claim.archiveID
				m.claimMachine = claim.machine
				m.claimVersion = claim.version
				if m.machine == "" {
					m.machine = claim.machine
				}
				out[id] = m
			}
			for id, retiredVer := range retiredClaims {
				m := out[id]
				m.claimRetiredVersion = retiredVer
				out[id] = m
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// classifyResidentSessions partitions mirror-resident IDs into those owned by
// this archive (or legacy unowned rows for this machine) and those owned by
// another archive or machine, using the same (push_version, rank) precedence
// as mirrorSession.effectiveArchiveID and foreignOwnershipGuardSQL. IDs absent
// from sessions, usage_session_snapshots, and active write claims appear in
// neither map.
func (s *Sync) classifyResidentSessions(ctx context.Context, ids []string) (owned, foreign map[string]bool, err error) {
	owned = make(map[string]bool, len(ids))
	foreign = make(map[string]bool)
	for batch := range idBatches(uniqueIDs(ids)) {
		placeholders, args := inArgs(batch)
		if err := func() error {
			resident := make(map[string]mirrorSession, len(batch))
			rows, err := s.conn.QueryContext(ctx,
				"SELECT id, source_archive_id, machine, push_version FROM sessions WHERE id IN ("+placeholders+")",
				args...)
			if err != nil {
				return fmt.Errorf("reading clickhouse resident sessions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id, archiveID, machine string
				var sessVersion uint64
				if err := rows.Scan(&id, &archiveID, &machine, &sessVersion); err != nil {
					return fmt.Errorf("scanning clickhouse resident session: %w", err)
				}
				resident[id] = mirrorSession{
					archiveID:      archiveID,
					machine:        machine,
					sessionVersion: sessVersion,
					hasSession:     true,
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
			rows.Close()

			snapRows, err := s.conn.QueryContext(ctx,
				"SELECT id, source_archive_id, push_version FROM "+usageSessionSnapshotTable+
					" WHERE id IN ("+placeholders+")", args...)
			if err != nil {
				return fmt.Errorf("reading clickhouse resident usage snapshots: %w", err)
			}
			defer snapRows.Close()
			for snapRows.Next() {
				var id, archiveID string
				var snapVersion uint64
				if err := snapRows.Scan(&id, &archiveID, &snapVersion); err != nil {
					return fmt.Errorf("scanning clickhouse resident usage snapshot: %w", err)
				}
				if archiveID != "" {
					m := resident[id]
					m.snapshotArchiveID = archiveID
					m.snapshotVersion = snapVersion
					resident[id] = m
				}
			}
			if err := snapRows.Err(); err != nil {
				return err
			}
			snapRows.Close()

			claims, err := s.readSessionClaims(ctx, batch)
			if err != nil {
				return err
			}
			for id, claim := range claims {
				m := resident[id]
				m.claimArchiveID = claim.archiveID
				m.claimVersion = claim.version
				if m.machine == "" {
					m.machine = claim.machine
				}
				resident[id] = m
			}

			var legacyIDs []string
			for id, m := range resident {
				if m.effectiveArchiveID() == "" {
					legacyIDs = append(legacyIDs, id)
				}
			}
			var localMachines map[string]string
			var deletedMachines map[string]string
			if len(legacyIDs) > 0 {
				localMachines, err = s.local.SessionMachinesByIDs(ctx, legacyIDs)
				if err != nil {
					return err
				}
				var missingLocal []string
				for _, id := range legacyIDs {
					if _, ok := localMachines[id]; !ok {
						missingLocal = append(missingLocal, id)
					}
				}
				if len(missingLocal) > 0 {
					deletedMachines, err = s.local.DeletedSessionMachinesByIDs(ctx, missingLocal)
					if err != nil {
						return err
					}
				}
			}
			for id, m := range resident {
				owner := m.effectiveArchiveID()
				pushedMachine := s.machine
				if owner == "" {
					rawMachine, ok := localMachines[id]
					if !ok {
						rawMachine = deletedMachines[id]
					}
					pushedMachine = db.MirroredSessionMachine(db.Session{Machine: rawMachine}, s.machine)
				}
				if isForeignSessionOwner(owner, m.machine, s.archiveID, pushedMachine) {
					foreign[id] = true
				} else {
					owned[id] = true
				}
			}
			return nil
		}(); err != nil {
			return nil, nil, err
		}
	}
	return owned, foreign, nil
}

// ownedResidentSessionIDs returns the subset of ids currently present in the
// mirror and owned by this archive (or legacy unowned rows for this machine).
func (s *Sync) ownedResidentSessionIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	owned, _, err := s.classifyResidentSessions(ctx, ids)
	return owned, err
}

func uniqueIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func idBatches(ids []string) func(func([]string) bool) {
	return guardedIDBatches(ids, 2, sqlStringWorstBytes(sessionClaimKeyPrefix)+32)
}

func inArgs(values []string) (string, []any) {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(values)), ","), args
}

// maxGuardedQueryBytes budgets the parameter-expanded size of SQL statements
// well below ClickHouse's 256 KiB default max_query_size so large batches of
// long session IDs or machine labels never fail query parsing.
const maxGuardedQueryBytes = 128 * 1024

func sqlStringWorstBytes(s string) int {
	// Worst-case SQL string escaping doubles bytes plus quotes/comma.
	return 2*len(s) + 4
}

func sizedIDBatches(ids []string, estBytes func(string) int) func(func([]string) bool) {
	return func(yield func([]string) bool) {
		const boilerplateBytes = 4096
		start := 0
		for start < len(ids) {
			end := start
			used := boilerplateBytes
			for end < len(ids) && end-start < idBatchSize {
				est := estBytes(ids[end])
				if end > start && used+est > maxGuardedQueryBytes {
					break
				}
				used += est
				end++
			}
			if !yield(ids[start:end]) {
				return
			}
			start = end
		}
	}
}

func guardedIDBatches(ids []string, idCopies, extraFixedPerID int) func(func([]string) bool) {
	return sizedIDBatches(ids, func(id string) int {
		return sqlStringWorstBytes(id)*idCopies + extraFixedPerID
	})
}

// deleteResidentSessions removes the given sessions from every table when
// they are currently mirrored and owned by this archive, and counts confirmed
// removals as stale deletions.
func (s *Sync) deleteResidentSessions(ctx context.Context, ids []string, result *storage.PushResult) error {
	if len(ids) == 0 {
		return nil
	}
	resident, err := s.ownedResidentSessionIDs(ctx, ids)
	if err != nil {
		return err
	}
	var remove []string
	for _, id := range uniqueIDs(ids) {
		if resident[id] {
			remove = append(remove, id)
		}
	}
	deleted, err := s.deleteMirrorSessions(ctx, remove)
	result.DeletedStale += deleted
	if err != nil {
		return err
	}
	return nil
}

// derivedSessionTables are filled by materialized views, which see inserts but
// not deletes, so removing a session has to clear them explicitly.
var derivedSessionTables = []string{"usage_messages", "terminal_event_snapshots"}

type sessionClaim struct {
	archiveID string
	machine   string
	version   uint64
}

func sessionClaimKey(sessionID string) string {
	return sessionClaimKeyPrefix + sessionID
}

func encodeSessionClaim(archiveID, machine string) string {
	return archiveID + "\t" + strings.ReplaceAll(machine, "\t", " ")
}

func decodeSessionClaim(value string) (archiveID, machine string, ok bool) {
	if value == "" {
		return "", "", false
	}
	archiveID, machine, _ = strings.Cut(value, "\t")
	if archiveID == "" {
		return "", "", false
	}
	return archiveID, machine, true
}

func claimKeys(ids []string) []string {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = sessionClaimKey(id)
	}
	return keys
}

// readSessionClaims reads active per-session write claims from sync_metadata.
func (s *Sync) readSessionClaims(ctx context.Context, ids []string) (map[string]sessionClaim, error) {
	active, _, err := s.readSessionClaimState(ctx, ids)
	return active, err
}

// readSessionClaimState reads both active per-session write claims and empty
// retirement tombstones from sync_metadata FINAL.
func (s *Sync) readSessionClaimState(ctx context.Context, ids []string) (map[string]sessionClaim, map[string]uint64, error) {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil, nil, nil
	}
	active := make(map[string]sessionClaim)
	retired := make(map[string]uint64)
	for batch := range idBatches(ids) {
		placeholders, args := inArgs(claimKeys(batch))
		if err := func() error {
			rows, err := s.conn.QueryContext(ctx,
				"SELECT key, value, push_version FROM sync_metadata FINAL WHERE key IN ("+placeholders+")",
				args...)
			if err != nil {
				return fmt.Errorf("reading clickhouse session write claims: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var key, value string
				var version uint64
				if err := rows.Scan(&key, &value, &version); err != nil {
					return fmt.Errorf("scanning clickhouse session write claim: %w", err)
				}
				id := strings.TrimPrefix(key, sessionClaimKeyPrefix)
				archiveID, machine, ok := decodeSessionClaim(value)
				if !ok {
					retired[id] = version
					continue
				}
				active[id] = sessionClaim{archiveID: archiveID, machine: machine, version: version}
			}
			return rows.Err()
		}(); err != nil {
			return nil, nil, err
		}
	}
	return active, retired, nil
}

// foreignOwnershipGuardSQL returns a single SQL AND clause excluding rows
// whose session column col is effectively owned in FINAL by another archive
// under the same (push_version, rank) precedence as
// mirrorSession.effectiveArchiveID (rank: sessions > usage_session_snapshots >
// sync_metadata write claims). Binding _ids, _keys, and _aid once in a WITH
// clause keeps the expanded query compact even for large batches.
func foreignOwnershipGuardClause(col, idsExpr, keysExpr, aidExpr string) string {
	ownClaim := "SELECT substring(key, length('" + sessionClaimKeyPrefix + "') + 1) AS id, push_version, 1 AS present" +
		" FROM sync_metadata FINAL WHERE key IN (SELECT arrayJoin(_keys)) AND value != '' AND splitByChar('\\t', value)[1] = _aid"
	ownSession := "SELECT id, push_version, 1 AS present FROM sessions FINAL WHERE id IN (SELECT arrayJoin(_ids)) AND source_archive_id = _aid"
	ownSnapshot := "SELECT id, push_version, 1 AS present FROM " + usageSessionSnapshotTable + " FINAL WHERE id IN (SELECT arrayJoin(_ids)) AND source_archive_id = _aid"

	foreignSession := "SELECT s.id FROM sessions AS s FINAL" +
		" LEFT JOIN (" + ownSnapshot + ") AS mu ON mu.id = s.id" +
		" LEFT JOIN (" + ownClaim + ") AS mc ON mc.id = s.id" +
		" WHERE s.id IN (SELECT arrayJoin(_ids)) AND s.source_archive_id != '' AND s.source_archive_id != _aid" +
		" AND NOT (ifNull(mu.present, 0) = 1 AND ifNull(mu.push_version, 0) > s.push_version)" +
		" AND NOT (ifNull(mc.present, 0) = 1 AND ifNull(mc.push_version, 0) > s.push_version)"

	foreignSnapshot := "SELECT u.id FROM " + usageSessionSnapshotTable + " AS u FINAL" +
		" LEFT JOIN (" + ownSession + ") AS ms ON ms.id = u.id" +
		" LEFT JOIN (" + ownClaim + ") AS mc ON mc.id = u.id" +
		" WHERE u.id IN (SELECT arrayJoin(_ids)) AND u.source_archive_id != '' AND u.source_archive_id != _aid" +
		" AND NOT (ifNull(ms.present, 0) = 1 AND ifNull(ms.push_version, 0) >= u.push_version)" +
		" AND NOT (ifNull(mc.present, 0) = 1 AND ifNull(mc.push_version, 0) > u.push_version)"

	foreignClaim := "SELECT c.id FROM (" +
		"SELECT substring(key, length('" + sessionClaimKeyPrefix + "') + 1) AS id, push_version" +
		" FROM sync_metadata FINAL WHERE key IN (SELECT arrayJoin(_keys)) AND value != '' AND splitByChar('\\t', value)[1] != _aid" +
		") AS c" +
		" LEFT JOIN (" + ownSession + ") AS ms ON ms.id = c.id" +
		" LEFT JOIN (" + ownSnapshot + ") AS mu ON mu.id = c.id" +
		" WHERE NOT (ifNull(ms.present, 0) = 1 AND ifNull(ms.push_version, 0) >= c.push_version)" +
		" AND NOT (ifNull(mu.present, 0) = 1 AND ifNull(mu.push_version, 0) >= c.push_version)"

	return " AND " + col + " NOT IN (" +
		"WITH " + idsExpr + " AS _ids, " + keysExpr + " AS _keys, " + aidExpr + " AS _aid " +
		foreignSession + " UNION ALL " + foreignSnapshot + " UNION ALL " + foreignClaim + ")"
}

func foreignOwnershipGuardSQL(col, idPlaceholders, keyPlaceholders string) string {
	return foreignOwnershipGuardClause(col, "["+idPlaceholders+"]", "["+keyPlaceholders+"]", "?")
}

func foreignOwnershipGuardArgs(idArgs, keyArgs []any, archiveID string) []any {
	return slices.Concat(idArgs, keyArgs, []any{archiveID})
}

// exactDeletionGuardSQL restricts a deletion statement to rows at or below the
// deletion's push_version whose session still holds this exact active write
// claim in sync_metadata FINAL, has no newer sessions or usage_session_snapshots
// row from any archive (and no equal-version foreign row, which outranks a
// claim), and — when runGuard is set — still belongs to the active full_push_run
// state observed by this push. Keeping every predicate flat (no WITH aliases or
// LEFT JOINs inside lightweight DELETE mutations) avoids ClickHouse mutation
// analyzer stalls and behaves identically under join_use_nulls=0 and 1.
func exactDeletionGuardSQL(col, idPlaceholders, keyPlaceholders string, runGuard *fullPushRunGuard, cutoffGuard *metadataMatchGuard) string {
	claimClause := col + " IN (" +
		"SELECT substring(key, length('" + sessionClaimKeyPrefix + "') + 1) " +
		"FROM sync_metadata FINAL " +
		"WHERE key IN (" + keyPlaceholders + ") " +
		"AND value != '' AND splitByChar('\\t', value)[1] = ? AND push_version = ?" +
		")"
	sessionBlock := col + " NOT IN (" +
		"SELECT id FROM sessions FINAL " +
		"WHERE id IN (" + idPlaceholders + ") " +
		"AND (push_version > ? OR (push_version = ? AND source_archive_id != '' AND source_archive_id != ?))" +
		")"
	snapBlock := col + " NOT IN (" +
		"SELECT id FROM " + usageSessionSnapshotTable + " FINAL " +
		"WHERE id IN (" + idPlaceholders + ") " +
		"AND (push_version > ? OR (push_version = ? AND source_archive_id != '' AND source_archive_id != ?))" +
		")"
	guard := " AND push_version <= ? AND " + claimClause + " AND " + sessionBlock + " AND " + snapBlock
	if runGuard != nil {
		if runGuard.found {
			guard += " AND (SELECT count() FROM sync_metadata FINAL WHERE key = ? AND value = ? AND push_version = ?) = 1"
		} else {
			guard += " AND (SELECT count() FROM sync_metadata FINAL WHERE key = ?) = 0"
		}
	}
	if cutoffGuard != nil {
		if cutoffGuard.found {
			guard += " AND (SELECT count() FROM sync_metadata FINAL WHERE key = ? AND value = ? AND push_version = ?) = 1"
		} else {
			guard += " AND (SELECT count() FROM sync_metadata FINAL WHERE key = ?) = 0"
		}
	}
	return guard
}

func exactDeletionGuardArgs(idArgs, keyArgs []any, archiveID string, version uint64, runGuard *fullPushRunGuard, cutoffGuard *metadataMatchGuard) []any {
	args := slices.Concat(
		[]any{version},
		keyArgs,
		[]any{archiveID, version},
		idArgs,
		[]any{version, version, archiveID},
		idArgs,
		[]any{version, version, archiveID},
	)
	if runGuard != nil {
		if runGuard.found {
			args = append(args, runGuard.key, runGuard.value, runGuard.version)
		} else {
			args = append(args, runGuard.key)
		}
	}
	if cutoffGuard != nil {
		if cutoffGuard.found {
			args = append(args, cutoffGuard.key, cutoffGuard.value, cutoffGuard.version)
		} else {
			args = append(args, cutoffGuard.key)
		}
	}
	return args
}

type sessionClaimEntry struct {
	id          string
	machine     string
	fingerprint string
}

// claimSessions establishes per-archive write ownership in sync_metadata before
// writing or deleting any dependent rows for sessions that do not already have
// an owned row in sessions. It returns the subset of candidates that this
// archive now owns in sync_metadata FINAL.
func (s *Sync) claimSessions(ctx context.Context, candidates []db.Session, fingerprints map[string]sessionFingerprint, version uint64) (map[string]bool, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	entries := make([]sessionClaimEntry, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, sess := range candidates {
		if sess.ID == "" || seen[sess.ID] {
			continue
		}
		seen[sess.ID] = true
		entries = append(entries, sessionClaimEntry{
			id:          sess.ID,
			machine:     db.MirroredSessionMachine(sess, s.machine),
			fingerprint: fingerprints[sess.ID].full,
		})
	}
	return s.claimSessionEntries(ctx, entries, version)
}

func (s *Sync) claimSessionEntries(ctx context.Context, entries []sessionClaimEntry, version uint64) (map[string]bool, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	machineByID := make(map[string]string, len(entries))
	fpByID := make(map[string]string, len(entries))
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.id == "" {
			continue
		}
		if _, exists := machineByID[e.id]; exists {
			continue
		}
		machineByID[e.id] = e.machine
		fpByID[e.id] = e.fingerprint
		ids = append(ids, e.id)
	}
	claimed := make(map[string]bool, len(ids))
	for batchIDs := range sizedIDBatches(ids, func(id string) int {
		key := sessionClaimKey(id)
		val := encodeSessionClaim(s.archiveID, machineByID[id])
		return 2*sqlStringWorstBytes(id) + 2*sqlStringWorstBytes(key) + sqlStringWorstBytes(val) + 32
	}) {
		keys := make([]string, len(batchIDs))
		tupleParts := make([]string, len(batchIDs))
		tupleArgs := make([]any, 0, len(batchIDs)*3)
		for i, id := range batchIDs {
			keys[i] = sessionClaimKey(id)
			tupleParts[i] = "(?, ?, ?)"
			tupleArgs = append(tupleArgs, id, keys[i], encodeSessionClaim(s.archiveID, machineByID[id]))
		}
		idPlaceholders, idArgs := inArgs(batchIDs)
		keyPlaceholders, keyArgs := inArgs(keys)
		query := "INSERT INTO sync_metadata (key, value, push_version) " +
			"SELECT item.2, item.3, ? FROM (SELECT arrayJoin([" + strings.Join(tupleParts, ",") + "]) AS item) " +
			"WHERE " + strings.TrimPrefix(foreignOwnershipGuardSQL("item.1", idPlaceholders, keyPlaceholders), " AND ")
		args := slices.Concat(
			[]any{version},
			tupleArgs,
			foreignOwnershipGuardArgs(idArgs, keyArgs, s.archiveID),
		)
		if _, err := s.conn.ExecContext(ctx, query, args...); err != nil {
			return nil, fmt.Errorf("claiming clickhouse session writes: %w", err)
		}
		type rawClaimRow struct {
			value   string
			version uint64
		}
		rawRows := make(map[string]rawClaimRow, len(batchIDs))
		if err := func() error {
			rows, err := s.conn.QueryContext(ctx,
				"SELECT key, value, push_version FROM sync_metadata FINAL WHERE key IN ("+keyPlaceholders+")",
				keyArgs...)
			if err != nil {
				return fmt.Errorf("verifying clickhouse session write claims: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var key, value string
				var rowVersion uint64
				if err := rows.Scan(&key, &value, &rowVersion); err != nil {
					return fmt.Errorf("scanning clickhouse session write claim verification: %w", err)
				}
				rawRows[strings.TrimPrefix(key, sessionClaimKeyPrefix)] = rawClaimRow{value: value, version: rowVersion}
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
		var candidateClaimed, suppressed []string
		for _, id := range batchIDs {
			row, found := rawRows[id]
			if !found {
				continue
			}
			archiveID, _, ok := decodeSessionClaim(row.value)
			switch {
			case ok && archiveID == s.archiveID && row.version == version:
				candidateClaimed = append(candidateClaimed, id)
			case ok && archiveID == s.archiveID:
				// Either an older own claim remained because the ownership
				// guard blocked this insert (e.g., a newer foreign session
				// row superseded the older claim), or a future-dated own claim
				// suppressed this insert in ReplacingMergeTree FINAL.
				suppressed = append(suppressed, id)
			case !ok && row.version >= version:
				// A newer (or equal-version) empty retirement record in
				// sync_metadata FINAL suppressed this claim insert. Verify
				// below whether any foreign archive actually owns the session;
				// if not, fail with a retryable error rather than recording a
				// false conflict and advancing progress.
				suppressed = append(suppressed, id)
			}
		}
		if len(candidateClaimed) > 0 || len(suppressed) > 0 {
			verifyIDs := slices.Concat(candidateClaimed, suppressed)
			mirrors, err := s.readMirrorSessions(ctx, verifyIDs)
			if err != nil {
				return nil, err
			}
			_, foreign, err := s.classifyResidentSessions(ctx, verifyIDs)
			if err != nil {
				return nil, err
			}
			var releaseIDs []string
			var staleErr error
			for _, id := range candidateClaimed {
				if foreign[id] {
					releaseIDs = append(releaseIDs, id)
					continue
				}
				if m, ok := mirrors[id]; ok {
					wantFP := fpByID[id]
					sessionConflict := m.sessionVersion > version ||
						(m.sessionVersion == version && (wantFP == "" || m.archiveID != s.archiveID || m.fingerprint != wantFP))
					snapshotConflict := m.snapshotVersion > version ||
						(m.snapshotVersion == version && (wantFP == "" || m.snapshotArchiveID != s.archiveID))
					if sessionConflict || snapshotConflict {
						releaseIDs = append(releaseIDs, id)
						if staleErr == nil {
							staleErr = fmt.Errorf("clickhouse session %s has newer mirror metadata (sessions=%d, snapshot=%d) than push_version %d; retry after the newer write finishes or check the system clock",
								id, m.sessionVersion, m.snapshotVersion, version)
						}
						continue
					}
				}
				claimed[id] = true
			}
			if len(releaseIDs) > 0 {
				if err := s.releaseSessionClaims(ctx, releaseIDs, version); err != nil {
					return nil, err
				}
			}
			if staleErr != nil {
				return nil, staleErr
			}
			for _, id := range suppressed {
				if !foreign[id] {
					_ = s.persistFutureVersionFloor(ctx, rawRows[id].version)
					return nil, fmt.Errorf("clickhouse session %s write claim did not acquire push_version %d (observed sync_metadata push_version %d); retry after the newer write finishes or check the system clock",
						id, version, rawRows[id].version)
				}
			}
		}
	}
	return claimed, nil
}

// releaseSessionClaims retires this archive's active sync_metadata write claims
// up to version by inserting an empty tombstone at version. Writing a tombstone
// instead of DELETE keeps any unmerged lower-version losing claim superseded in
// ReplacingMergeTree FINAL without overwriting a newer concurrent claim.
func (s *Sync) releaseSessionClaims(ctx context.Context, ids []string, version uint64) error {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil
	}
	for batch := range idBatches(ids) {
		keyPlaceholders, keyArgs := inArgs(claimKeys(batch))
		args := slices.Concat([]any{version}, keyArgs, []any{s.archiveID, version})
		if _, err := s.conn.ExecContext(ctx,
			"INSERT INTO sync_metadata (key, value, push_version) "+
				"SELECT key, '', ? FROM sync_metadata FINAL "+
				"WHERE key IN ("+keyPlaceholders+") AND value != '' AND splitByChar('\\t', value)[1] = ? AND push_version <= ?",
			args...); err != nil {
			return fmt.Errorf("releasing clickhouse session write claims: %w", err)
		}
	}
	return nil
}

// retractSessionPublicationAtVersion removes rows written by this exact push
// version from sessions, usage_session_snapshots, and dependent tables. When
// preserveNewerSameArchive is true, dependent rows are preserved for any
// session that concurrently acquired a newer same-archive sessions or
// usage_session_snapshots row (for example, a metadata-only update or append
// that retains earlier message rows).
func (s *Sync) retractSessionPublicationAtVersion(ctx context.Context, ids []string, version uint64, preserveNewerSameArchive bool) error {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil
	}
	for batch := range idBatches(ids) {
		placeholders, idArgs := inArgs(batch)
		args := slices.Concat(idArgs, []any{version})
		for _, table := range []string{"sessions", usageSessionSnapshotTable} {
			if _, err := s.conn.ExecContext(ctx,
				"DELETE FROM "+table+" WHERE id IN ("+placeholders+") AND push_version = ?",
				args...); err != nil {
				return fmt.Errorf("retracting conflicted clickhouse %s rows: %w", table, err)
			}
		}
	}
	if err := s.deleteSessionRowsAtVersionGuarded(ctx, ids, version, preserveNewerSameArchive); err != nil {
		return err
	}
	return s.releaseSessionClaims(ctx, ids, version)
}

// deleteDependentTables lists every per-session table cleared before
// removing sessions and usage_session_snapshots.
var deleteDependentTables = slices.Concat(dependentTables, derivedSessionTables, []string{"starred_sessions"})

// sessionsWithDeleteRows returns the subset of ids that have any row (or any
// row with push_version > minVersion when minVersion > 0) in any per-session
// dependent, derived, curation, or unshared vector table, mapped to the
// maximum push_version observed for each session.
func (s *Sync) sessionsWithDeleteRows(ctx context.Context, ids []string, minVersion uint64) (map[string]uint64, error) {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	found := make(map[string]uint64)
	versionClause := ""
	if minVersion > 0 {
		versionClause = " AND push_version > ?"
	}
	scanIDs := func(table, query string, args []any) error {
		rows, err := s.conn.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("checking clickhouse %s rows during deletion: %w", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var maxVer uint64
			if err := rows.Scan(&id, &maxVer); err != nil {
				return fmt.Errorf("scanning clickhouse %s row during deletion: %w", table, err)
			}
			if maxVer == 0 {
				maxVer = 1
			}
			if maxVer > found[id] {
				found[id] = maxVer
			}
		}
		return rows.Err()
	}
	for batch := range guardedIDBatches(ids, 2, 32) {
		placeholders, idArgs := inArgs(batch)
		baseArgs := idArgs
		if minVersion > 0 {
			baseArgs = slices.Concat(idArgs, []any{minVersion})
		}
		for _, table := range deleteDependentTables {
			if err := scanIDs(table,
				"SELECT session_id, max(push_version) FROM "+table+
					" WHERE session_id IN ("+placeholders+")"+versionClause+" GROUP BY session_id SETTINGS final = 0",
				baseArgs); err != nil {
				return nil, err
			}
		}
		stateArgs := slices.Concat([]any{s.archiveID}, baseArgs)
		if err := scanIDs("vector_push_state",
			"SELECT session_id, max(push_version) FROM vector_push_state FINAL"+
				" WHERE source_archive_id = ? AND session_id IN ("+placeholders+")"+versionClause+" GROUP BY session_id",
			stateArgs); err != nil {
			return nil, err
		}
		chunkArgs := slices.Concat(baseArgs, []any{s.archiveID}, idArgs)
		if err := scanIDs("vector_chunks",
			"SELECT session_id, max(push_version) FROM vector_chunks"+
				" WHERE session_id IN ("+placeholders+")"+versionClause+
				" AND (session_id, generation_fingerprint) NOT IN ("+
				"SELECT DISTINCT session_id, generation_fingerprint FROM vector_push_state FINAL"+
				" WHERE source_archive_id != ? AND session_id IN ("+placeholders+"))"+
				" GROUP BY session_id SETTINGS final = 0",
			chunkArgs); err != nil {
			return nil, err
		}
		docArgs := slices.Concat(baseArgs, idArgs, []any{s.archiveID}, idArgs)
		if err := scanIDs("vector_documents",
			"SELECT session_id, max(push_version) FROM vector_documents"+
				" WHERE session_id IN ("+placeholders+")"+versionClause+
				" AND session_id NOT IN ("+
				"SELECT DISTINCT vc.session_id FROM vector_chunks AS vc"+
				" WHERE vc.session_id IN ("+placeholders+")"+
				" AND (vc.session_id, vc.generation_fingerprint) IN ("+
				"SELECT DISTINCT session_id, generation_fingerprint FROM vector_push_state FINAL"+
				" WHERE source_archive_id != ? AND session_id IN ("+placeholders+")))"+
				" GROUP BY session_id SETTINGS final = 0",
			docArgs); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// deleteMirrorSessions removes every row for the given sessions while
// guarding every DELETE against concurrent ownership transfer to another
// archive and against supersession by a newer same-archive full push.
// Acquiring a live write claim before deleting preserves verified ownership
// evidence across both sessions and usage_session_snapshots so deleting one
// table never unmasks an older superseded owner in the other and leaves a
// session row without its transcript. Every dependent table is verified empty
// before removing sessions/snapshots or retiring ownership so clock rollbacks
// or concurrent writes never leave orphaned rows behind.
func (s *Sync) deleteMirrorSessions(ctx context.Context, ids []string) (int, error) {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return 0, nil
	}
	if superseded, err := s.isDeletionSuperseded(ctx); err != nil {
		return 0, err
	} else if superseded {
		return 0, errors.New("clickhouse session deletion superseded by a newer push")
	}
	entries := make([]sessionClaimEntry, len(ids))
	for i, id := range ids {
		entries[i] = sessionClaimEntry{id: id, machine: s.machine}
	}
	deleteVersion := s.pushVersion
	if deleteVersion == 0 {
		deleteVersion = s.nextPushVersion()
	}
	if err := s.persistVersionFloorIfNeeded(ctx, deleteVersion); err != nil {
		return 0, err
	}
	claimed, err := s.claimSessionEntries(ctx, entries, deleteVersion)
	if err != nil {
		return 0, err
	}
	claimedIDs := make([]string, 0, len(claimed))
	for _, id := range ids {
		if claimed[id] {
			claimedIDs = append(claimedIDs, id)
		}
	}
	if len(claimedIDs) == 0 {
		return 0, nil
	}
	if s.hooks != nil && s.hooks.beforeDeleteMirrorSessions != nil {
		if err := s.hooks.beforeDeleteMirrorSessions(claimedIDs); err != nil {
			return 0, err
		}
	}
	if superseded, err := s.isDeletionSuperseded(ctx); err != nil {
		return 0, err
	} else if superseded {
		_ = s.releaseSessionClaims(ctx, claimedIDs, deleteVersion)
		return 0, fmt.Errorf("clickhouse session deletion at push_version %d was superseded by a newer push", deleteVersion)
	}
	// Check every dependent, derived, curation, and unshared vector table for
	// rows newer than deleteVersion before running any DELETE so a clock
	// rollback or in-flight write fails cleanly without leaving half-deleted
	// sessions or orphaned stars/messages.
	incompleteSet := make(map[string]bool)
	var incompleteIDs []string
	preNewer, err := s.sessionsWithDeleteRows(ctx, claimedIDs, deleteVersion)
	if err != nil {
		return 0, err
	}
	if len(preNewer) > 0 {
		_, preForeign, err := s.classifyResidentSessions(ctx, slices.Collect(maps.Keys(preNewer)))
		if err != nil {
			return 0, err
		}
		for _, id := range claimedIDs {
			if maxVer := preNewer[id]; maxVer > 0 && !preForeign[id] {
				_ = s.persistFutureVersionFloor(ctx, maxVer)
				incompleteSet[id] = true
				incompleteIDs = append(incompleteIDs, id)
			}
		}
	}
	cleanClaimedIDs := make([]string, 0, len(claimedIDs))
	for _, id := range claimedIDs {
		if !incompleteSet[id] {
			cleanClaimedIDs = append(cleanClaimedIDs, id)
		}
	}
	type evictedVectorKey struct {
		fingerprint string
		sessionID   string
	}
	var candidateEvictedVectors []evictedVectorKey
	depsDeleted := make(map[string]bool, len(cleanClaimedIDs))
	ranDependentDeletes := false
	runSuperseded := false
	for batch := range guardedIDBatches(cleanClaimedIDs, 6, sqlStringWorstBytes(sessionClaimKeyPrefix)+48) {
		if superseded, err := s.isDeletionSuperseded(ctx); err != nil {
			return 0, err
		} else if superseded {
			runSuperseded = true
			break
		}
		s.usageWritten = true
		placeholders, args := inArgs(batch)
		keyPlaceholders, keyArgs := inArgs(claimKeys(batch))
		delGuard := exactDeletionGuardSQL("session_id", placeholders, keyPlaceholders, s.runGuard, s.cutoffGuard)
		delGuardArgs := exactDeletionGuardArgs(args, keyArgs, s.archiveID, deleteVersion, s.runGuard, s.cutoffGuard)
		guardArgs := slices.Concat(args, delGuardArgs)
		depWhere := " WHERE session_id IN (" + placeholders + ")" + delGuard

		// Record which generation/session pairs currently have vector_push_state
		// rows eligible for deletion under this exact claim so pushVectors can
		// include them in SessionsEvicted without double-counting, while still
		// clearing vector_push_state when vectors are disabled.
		if err := func() error {
			rows, err := s.conn.QueryContext(ctx,
				"SELECT DISTINCT generation_fingerprint, session_id FROM vector_push_state FINAL"+
					" WHERE source_archive_id = ? AND session_id != '' AND session_id IN ("+placeholders+")"+delGuard,
				slices.Concat([]any{s.archiveID}, args, delGuardArgs)...)
			if err != nil {
				return fmt.Errorf("reading clickhouse vector_push_state before deletion: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var k evictedVectorKey
				if err := rows.Scan(&k.fingerprint, &k.sessionID); err != nil {
					return fmt.Errorf("scanning clickhouse vector_push_state before deletion: %w", err)
				}
				candidateEvictedVectors = append(candidateEvictedVectors, k)
			}
			return rows.Err()
		}(); err != nil {
			return 0, err
		}

		ranDependentDeletes = true
		for _, id := range batch {
			depsDeleted[id] = true
		}
		// Drop this archive's vector_push_state rows before deleting transcript
		// rows so excluding a session with vectors disabled still invalidates
		// cached vector state if this archive later restores the session after
		// another archive published and removed different vectors for it.
		if _, err := s.conn.ExecContext(ctx,
			"DELETE FROM vector_push_state WHERE source_archive_id = ? AND session_id IN ("+placeholders+")"+delGuard,
			slices.Concat([]any{s.archiveID}, args, delGuardArgs)...); err != nil {
			return 0, fmt.Errorf("deleting clickhouse vector_push_state rows: %w", err)
		}
		// Remove unshared vector chunks per (session_id, generation_fingerprint),
		// then remove vector documents only for sessions that have no surviving
		// chunks backed by another archive's vector_push_state.
		chunkWhere := " WHERE session_id IN (" + placeholders + ")" +
			" AND (session_id, generation_fingerprint) NOT IN (" +
			"SELECT DISTINCT session_id, generation_fingerprint FROM vector_push_state FINAL" +
			" WHERE source_archive_id != ? AND session_id IN (" + placeholders + "))" +
			delGuard
		chunkArgs := slices.Concat(args, []any{s.archiveID}, args, delGuardArgs)
		if _, err := s.conn.ExecContext(ctx, "DELETE FROM vector_chunks"+chunkWhere, chunkArgs...); err != nil {
			return 0, fmt.Errorf("deleting clickhouse vector_chunks rows: %w", err)
		}
		docWhere := " WHERE session_id IN (" + placeholders + ")" +
			" AND session_id NOT IN (" +
			"SELECT DISTINCT vc.session_id FROM vector_chunks AS vc" +
			" WHERE vc.session_id IN (" + placeholders + ")" +
			" AND (vc.session_id, vc.generation_fingerprint) IN (" +
			"SELECT DISTINCT session_id, generation_fingerprint FROM vector_push_state FINAL" +
			" WHERE source_archive_id != ? AND session_id IN (" + placeholders + ")))" +
			delGuard
		docArgs := slices.Concat(args, args, []any{s.archiveID}, args, delGuardArgs)
		if _, err := s.conn.ExecContext(ctx, "DELETE FROM vector_documents"+docWhere, docArgs...); err != nil {
			return 0, fmt.Errorf("deleting clickhouse vector_documents rows: %w", err)
		}
		for _, table := range deleteDependentTables {
			if _, err := s.conn.ExecContext(ctx, "DELETE FROM "+table+depWhere, guardArgs...); err != nil {
				return 0, fmt.Errorf("deleting clickhouse %s rows: %w", table, err)
			}
		}
		if s.hooks != nil && s.hooks.beforeDeleteSessionRows != nil {
			if err := s.hooks.beforeDeleteSessionRows(batch); err != nil {
				return 0, err
			}
		}
		// Verify that every non-foreign session in batch actually cleared all
		// dependent, curation, and unshared vector rows before deleting its
		// sessions and usage_session_snapshots ownership records.
		remaining, err := s.sessionsWithDeleteRows(ctx, batch, 0)
		if err != nil {
			return 0, err
		}
		var sessionDeleteBatch []string
		if len(remaining) > 0 {
			_, remForeign, err := s.classifyResidentSessions(ctx, slices.Collect(maps.Keys(remaining)))
			if err != nil {
				return 0, err
			}
			for _, id := range batch {
				if remaining[id] > 0 {
					if !remForeign[id] && !incompleteSet[id] {
						incompleteSet[id] = true
						incompleteIDs = append(incompleteIDs, id)
					}
					continue
				}
				sessionDeleteBatch = append(sessionDeleteBatch, id)
			}
		} else {
			sessionDeleteBatch = batch
		}
		if len(sessionDeleteBatch) == 0 {
			continue
		}
		sPlaceholders, sArgs := inArgs(sessionDeleteBatch)
		sKeyPlaceholders, sKeyArgs := inArgs(claimKeys(sessionDeleteBatch))
		sGuardArgs := slices.Concat(sArgs, exactDeletionGuardArgs(sArgs, sKeyArgs, s.archiveID, deleteVersion, s.runGuard, s.cutoffGuard))
		idWhere := " WHERE id IN (" + sPlaceholders + ")" +
			exactDeletionGuardSQL("id", sPlaceholders, sKeyPlaceholders, s.runGuard, s.cutoffGuard)
		for _, table := range []string{"sessions", usageSessionSnapshotTable} {
			if _, err := s.conn.ExecContext(ctx, "DELETE FROM "+table+idWhere, sGuardArgs...); err != nil {
				return 0, fmt.Errorf("deleting clickhouse %s: %w", table, err)
			}
		}
	}
	if !runSuperseded {
		var err error
		runSuperseded, err = s.isDeletionSuperseded(ctx)
		if err != nil {
			return 0, err
		}
	}
	// Preserve active write claims for:
	// 1. Any incomplete session lacking a sessions or usage_session_snapshots
	//    row, so orphaned dependent rows remain attributable to this archive.
	// 2. Any session whose dependent DELETEs already ran while its sessions or
	//    usage_session_snapshots row survived at <= deleteVersion (for example,
	//    when a restoring full push superseded this deletion between dependent
	//    and session removal), so fingerprint-aware planning still forces a
	//    full transcript reconstruction instead of treating the empty session
	//    as unchanged.
	releaseIDs := make([]string, 0, len(claimedIDs))
	if len(incompleteIDs) > 0 || (runSuperseded && ranDependentDeletes) {
		preReleaseMirrors, err := s.readMirrorSessions(ctx, claimedIDs)
		if err != nil {
			return 0, err
		}
		for _, id := range claimedIDs {
			m := preReleaseMirrors[id]
			if isForeignSessionOwner(m.effectiveArchiveID(), m.machine, s.archiveID, s.machine) ||
				m.sessionVersion > deleteVersion || m.snapshotVersion > deleteVersion {
				releaseIDs = append(releaseIDs, id)
				continue
			}
			if incompleteSet[id] && !m.hasSession && m.snapshotArchiveID == "" {
				continue
			}
			if depsDeleted[id] && (m.hasSession || m.snapshotArchiveID != "") {
				continue
			}
			releaseIDs = append(releaseIDs, id)
		}
	} else {
		releaseIDs = claimedIDs
	}
	if err := s.releaseSessionClaims(ctx, releaseIDs, deleteVersion); err != nil {
		return 0, err
	}
	postOwned, postForeign, err := s.classifyResidentSessions(ctx, claimedIDs)
	if err != nil {
		return 0, err
	}
	confirmed := 0
	var superseded []string
	for _, id := range claimedIDs {
		switch {
		case incompleteSet[id]:
			continue
		case !postOwned[id] && !postForeign[id]:
			confirmed++
		case postOwned[id]:
			superseded = append(superseded, id)
		}
	}
	for _, k := range candidateEvictedVectors {
		if !postOwned[k.sessionID] && !incompleteSet[k.sessionID] {
			if s.evictedVectorSessions == nil {
				s.evictedVectorSessions = make(map[string]map[string]struct{})
			}
			if s.evictedVectorSessions[k.fingerprint] == nil {
				s.evictedVectorSessions[k.fingerprint] = make(map[string]struct{})
			}
			s.evictedVectorSessions[k.fingerprint][k.sessionID] = struct{}{}
		}
	}
	if runSuperseded {
		if ranDependentDeletes {
			if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
				return confirmed, err
			}
		}
		return confirmed, fmt.Errorf("clickhouse session deletion at push_version %d was superseded by a newer full push run", deleteVersion)
	}
	if len(incompleteIDs) > 0 {
		return confirmed, fmt.Errorf("clickhouse session %s still has newer or remaining dependent rows during deletion at push_version %d; retry after the newer write finishes or check the system clock",
			incompleteIDs[0], deleteVersion)
	}
	if len(superseded) > 0 {
		return confirmed, fmt.Errorf("clickhouse session %s deletion at push_version %d was superseded by a concurrent write; retry after the newer write finishes",
			superseded[0], deleteVersion)
	}
	return confirmed, nil
}

// applyDeletionDelta removes sessions the local archive hard-deleted in
// (after, through] when they are mirrored or claimed by this archive.
// Tombstones are loaded without project filters because a tombstone records
// the session's last project, which may already be out of scope. Checking
// mirror and claim ownership ensures one archive's local deletion removes its
// own interrupted writes while never removing a session owned or in-flight
// from another archive.
func (s *Sync) applyDeletionDelta(ctx context.Context, after, through int64, result *storage.PushResult) error {
	if after >= through {
		return nil
	}
	tombstones, err := s.local.LoadSessionDeletionDelta(ctx, after, through, nil, nil)
	if err != nil {
		return fmt.Errorf("loading session deletion delta: %w", err)
	}
	ids := make([]string, 0, len(tombstones))
	for _, t := range tombstones {
		if t.SessionID != "" {
			ids = append(ids, t.SessionID)
		}
	}
	return s.deleteResidentSessions(ctx, ids, result)
}

// deleteSessionsMissingLocally removes this archive's mirror sessions (and any
// unlanded sessions claimed by an interrupted push from this archive) that a
// full push did not see locally.
func (s *Sync) deleteSessionsMissingLocally(ctx context.Context, keep []string, result *storage.PushResult) error {
	rows, err := s.conn.QueryContext(ctx,
		"SELECT id FROM ("+
			"SELECT id, source_archive_id FROM sessions FINAL "+
			"UNION ALL "+
			"SELECT id, source_archive_id FROM "+usageSessionSnapshotTable+" FINAL "+
			"UNION ALL "+
			"SELECT substring(key, length('"+sessionClaimKeyPrefix+"') + 1) AS id, "+
			"splitByChar('\\t', value)[1] AS source_archive_id "+
			"FROM sync_metadata FINAL "+
			"WHERE startsWith(key, ?) AND value != ''"+
			") WHERE source_archive_id = ?", sessionClaimKeyPrefix, s.archiveID)
	if err != nil {
		return fmt.Errorf("listing clickhouse sessions for archive: %w", err)
	}
	defer rows.Close()
	keepSet := make(map[string]bool, len(keep))
	for _, id := range keep {
		keepSet[id] = true
	}
	var remove []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scanning clickhouse archive session: %w", err)
		}
		if !keepSet[id] {
			remove = append(remove, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	return s.deleteResidentSessions(ctx, remove, result)
}

// pruneUnownedSessionsMissingLocally removes this machine's mirror sessions
// that carry no archive id and that the local archive no longer holds. Pushes
// always record their archive, but a mirror can still hold older rows without
// one. deleteSessionsMissingLocally only sees rows that carry this archive's
// id, so such a row would otherwise stay forever. It never gets a usage
// snapshot either, and one session without a snapshot sends every session of
// its machine to the slower raw usage reads.
//
// A row for a session the archive still holds is left alone; the next push
// of that session records the archive. Rows mirrored under another machine
// name are left alone too, since nothing shows which archive owns them.
func (s *Sync) pruneUnownedSessionsMissingLocally(ctx context.Context, full bool, result *storage.PushResult) error {
	if !full && s.unownedPruned {
		return nil
	}
	rows, err := s.conn.QueryContext(ctx,
		"SELECT id FROM sessions WHERE source_archive_id = '' AND machine = ?", s.machine)
	if err != nil {
		return fmt.Errorf("listing clickhouse sessions without an archive id: %w", err)
	}
	defer rows.Close()
	var unowned []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scanning clickhouse session without an archive id: %w", err)
		}
		unowned = append(unowned, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("listing clickhouse sessions without an archive id: %w", err)
	}
	rows.Close()
	local, err := s.local.SessionProjectsByIDs(ctx, unowned)
	if err != nil {
		return fmt.Errorf("checking which mirror sessions without an archive id the archive holds: %w", err)
	}
	remove := slices.DeleteFunc(unowned, func(id string) bool {
		_, held := local[id]
		return held
	})
	before := result.DeletedStale
	if err := s.deleteResidentSessions(ctx, remove, result); err != nil {
		return err
	}
	if deleted := result.DeletedStale - before; deleted > 0 {
		log.Printf("clickhouse push: removed %d mirror sessions without an archive id that the local archive no longer has",
			deleted)
	}

	// Also clean up hard-deleted imported sessions whose durable deletion
	// tombstone recorded another source machine, so legacy mirror rows lacking
	// a source_archive_id do not remain indefinitely after local hard delete.
	deletedMachines, err := s.local.ListDeletedSessionMachines(ctx)
	if err != nil {
		return fmt.Errorf("listing deleted session machines for unowned prune: %w", err)
	}
	if len(deletedMachines) > 0 {
		var importedDeleted []string
		for id, rawMachine := range deletedMachines {
			if db.MirroredSessionMachine(db.Session{Machine: rawMachine}, s.machine) != s.machine {
				importedDeleted = append(importedDeleted, id)
			}
		}
		if len(importedDeleted) > 0 {
			stillHeld, err := s.local.SessionProjectsByIDs(ctx, importedDeleted)
			if err != nil {
				return fmt.Errorf("checking local archive for deleted imported sessions: %w", err)
			}
			importedDeleted = slices.DeleteFunc(importedDeleted, func(id string) bool {
				_, held := stillHeld[id]
				return held
			})
			if err := s.deleteResidentSessions(ctx, importedDeleted, result); err != nil {
				return err
			}
		}
	}
	s.unownedPruned = true
	return nil
}

// pushBatchWithRetry writes one batch; when the batch fails for a reason
// other than cancellation it retries each session alone and counts the
// ones that still fail.
func (s *Sync) pushBatchWithRetry(
	ctx context.Context, batch []db.Session, writes map[string]sessionWrite,
	fingerprints map[string]sessionFingerprint,
	version uint64, offset, total int, result *storage.PushResult,
	onProgress func(storage.PushProgress),
	failed, skippedConflicts map[string]struct{},
) error {
	// Keep each session's payload unchanged across retries of this version,
	// even if the local archive changes after the batch attempt.
	payloads := make(map[string]sessionPayload, len(batch))
	written, err := s.pushSessionBatch(ctx, batch, writes, fingerprints, version, payloads)
	if err == nil {
		for i, w := range written {
			if w.conflict {
				skippedConflicts[batch[i].ID] = struct{}{}
			}
			countWrite(result, w)
			reportProgress(offset+i+1, total, result, onProgress)
		}
		return nil
	}
	if fatal := fatalPushError(ctx, err); fatal != nil {
		return fatal
	}
	if len(batch) == 1 {
		result.Errors++
		failed[batch[0].ID] = struct{}{}
		log.Printf("clickhouse push: skipping session %s after error: %v", batch[0].ID, err)
		reportProgress(offset+1, total, result, onProgress)
		return nil
	}
	log.Printf("clickhouse push: batch at %d failed; retrying sessions individually: %v", offset, err)
	for i, sess := range batch {
		if err := ctx.Err(); err != nil {
			result.Errors += len(batch) - i
			return err
		}
		// Allocate a fresh version above the failed batch's version so healthy
		// sibling sessions do not collide with claim retirement tombstones
		// written when the failed batch rolled back, and reload each session's
		// payload from local SQLite so sessions deleted or moved out of scope
		// during the failed batch are never resurrected from cached payloads.
		retryVersion := s.nextPushVersion()
		if err := s.persistVersionFloorIfNeeded(ctx, retryVersion); err != nil {
			result.Errors += len(batch) - i
			return err
		}
		retryPayloads := make(map[string]sessionPayload, 1)
		written, err := s.pushSessionBatch(ctx, batch[i:i+1], writes, fingerprints, retryVersion, retryPayloads)
		switch {
		case err == nil:
			if written[0].conflict {
				skippedConflicts[sess.ID] = struct{}{}
			}
			countWrite(result, written[0])
		case fatalPushError(ctx, err) != nil:
			result.Errors += len(batch) - i
			return err
		default:
			result.Errors++
			failed[sess.ID] = struct{}{}
			log.Printf("clickhouse push: skipping session %s after error: %v", sess.ID, err)
		}
		reportProgress(offset+i+1, total, result, onProgress)
	}
	return nil
}

// sessionWritten is what pushSessionBatch wrote for one session. messages
// counts the message rows it wrote.
type sessionWritten struct {
	write    sessionWrite
	messages int
	conflict bool
}

func countWrite(result *storage.PushResult, w sessionWritten) {
	if w.conflict {
		result.SkippedConflicts++
		return
	}
	switch {
	case w.write.content:
		result.SessionsPushed++
		result.MessagesPushed += w.messages
		if w.write.keepMessages > 0 {
			result.SessionsAppended++
		}
	case w.write.row:
		result.SessionsPushed++
		result.SessionRowsOnly++
	}
	if w.write.commitLinks {
		result.CommitLinksOnly++
	}
}

func fatalPushError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func reportProgress(done, total int, result *storage.PushResult, onProgress func(storage.PushProgress)) {
	if onProgress == nil {
		return
	}
	onProgress(storage.PushProgress{
		SessionsDone: done, SessionsTotal: total,
		MessagesDone: result.MessagesPushed, Errors: result.Errors,
		SkippedConflicts: result.SkippedConflicts,
	})
}

// sessionPayload is everything one session contributes to the mirror.
type sessionPayload struct {
	session     db.Session
	isLaunched  bool
	messages    []db.Message
	usage       []db.UsageEvent
	planUsage   *db.SessionPlanUsage
	total       *db.SessionUsageTotal
	commitLinks []db.CommitLinkRow
	imageText   []db.ImageTextRow
	findings    []db.SecretFinding
	pins        []db.PinnedMessage
	fingerprint sessionFingerprint
}

func (s *Sync) loadPayload(ctx context.Context, sess db.Session) (sessionPayload, error) {
	snapshot, err := s.local.LoadSessionMirrorSnapshot(ctx, sess.ID)
	if err != nil {
		return sessionPayload{}, fmt.Errorf("reading local session snapshot %s: %w", sess.ID, err)
	}
	if snapshot == nil {
		return sessionPayload{}, fmt.Errorf("session %s was removed before its snapshot was loaded", sess.ID)
	}
	if !db.ProjectMatchesPushScope(snapshot.Session.Project, s.projects, s.excludeProjects) {
		return sessionPayload{}, fmt.Errorf("session %s moved outside the push scope before its snapshot was loaded", sess.ID)
	}
	// The mirror snapshot predates session totals, so read the total
	// beside it. A total written after the snapshot bumps the session's
	// local_modified_at, so the next push re-selects it.
	total, err := s.local.GetSessionUsageTotal(ctx, sess.ID)
	if err != nil {
		return sessionPayload{}, fmt.Errorf("reading local session total %s: %w", sess.ID, err)
	}
	snapshot.Session.DataVersion = db.MirrorDataVersion(snapshot.Session.DataVersion, len(snapshot.ImageText) > 0)
	fingerprint, err := s.snapshotFingerprint(snapshot, total)
	if err != nil {
		return sessionPayload{}, err
	}
	return sessionPayload{
		session: snapshot.Session, isLaunched: snapshot.IsLaunched, messages: snapshot.Messages, usage: snapshot.Usage,
		planUsage: snapshot.PlanUsage, total: total,
		findings: snapshot.Findings, commitLinks: snapshot.CommitLinks, imageText: snapshot.ImageText,
		pins: snapshot.Pins, fingerprint: fingerprint,
	}, nil
}

// sessionPublication is what a session row records about the dependent rows
// it describes: their oldest and newest versions and message row hashes.
type sessionPublication struct {
	contentVersion uint64
	rowsVersion    uint64
	hashes         messageRowHashes
}

// contentWrite is a session whose dependent rows a batch writes. keep is how
// many leading messages keep their stored rows; 0 writes every row.
type contentWrite struct {
	payload sessionPayload
	keep    int
}

// pushSessionBatch writes one batch in the order the consistency design
// requires: dependents, version-bounded delete of older dependents, then
// session rows carrying the fingerprints. A session whose dependent rows the
// plan keeps gets only its session row and usage snapshot, which record the
// kept rows' version as content_version, or only its commit links. A session
// whose content changed keeps the stored rows of its leading messages that did
// not; see push_append.go. Search hides image text older than the winning session
// row's content_version, including when an older writer publishes a newer
// row after an interrupted push.
func (s *Sync) pushSessionBatch(
	ctx context.Context, batch []db.Session, writes map[string]sessionWrite,
	fingerprints map[string]sessionFingerprint, version uint64, loaded map[string]sessionPayload,
) ([]sessionWritten, error) {
	if s.hooks != nil && s.hooks.beforeBatchWrite != nil {
		if err := s.hooks.beforeBatchWrite(batch); err != nil {
			return nil, err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return nil, err
	} else if superseded {
		return nil, fmt.Errorf("clickhouse batch write at push_version %d was superseded by a newer full push run", version)
	}
	currentMirror, err := s.readMirrorSessions(ctx, sessionIDs(batch))
	if err != nil {
		return nil, err
	}
	type plannedWrite struct {
		batchIdx int
		p        sessionPayload
		w        sessionWrite
		hashes   messageRowHashes
	}
	written := make([]sessionWritten, len(batch))
	batchIndex := make(map[string]int, len(batch))
	planned := make([]plannedWrite, 0, len(batch))
	kept := map[string]keptRows{}
	for i, sess := range batch {
		batchIndex[sess.ID] = i
		pushedMachine := db.MirroredSessionMachine(sess, s.machine)
		if mirror, found := currentMirror[sess.ID]; found &&
			isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
			ownerArchive, ownerMachine := mirror.effectiveOwner()
			log.Printf("clickhouse push: session %s: skipping — owned by %s, this pusher is archive %q (machine %q)",
				sess.ID, formatConflictOwner(ownerArchive, ownerMachine), s.archiveID, pushedMachine)
			written[i] = sessionWritten{conflict: true}
			continue
		}
		p, ok := loaded[sess.ID]
		if !ok {
			var err error
			p, err = s.loadPayload(ctx, sess)
			if err != nil {
				return nil, err
			}
			loaded[sess.ID] = p
		}
		fingerprints[sess.ID] = p.fingerprint
		w := writes[sess.ID]
		if w.row && !w.content && p.fingerprint.content != w.keptContent {
			// The archive changed since the plan, so the kept rows no longer
			// hold this content. A commit-links-only write needs no check: the
			// next push sees the change and rewrites the session.
			w = rewriteSession
		}
		var hashes messageRowHashes
		if w.content {
			// The plan only knew the count of stored messages; keep only the
			// rows that are the ones this push would write.
			var keep int
			var err error
			hashes, keep, err = hashMessageRows(p.messages, p.imageText, w.keptHashes, w.keepMessages)
			if err != nil {
				return nil, err
			}
			if keep > 0 {
				w.keepMessages = keep
				kept[sess.ID] = newKeptRows(p, keep, w.keptVersion, w.keptRowsVersion)
			} else {
				w = rewriteSession
			}
		}
		planned = append(planned, plannedWrite{batchIdx: i, p: p, w: w, hashes: hashes})
	}
	if len(planned) == 0 {
		return written, nil
	}
	keptPublished, err := s.keptRowsPublished(ctx, kept)
	if err != nil {
		return nil, err
	}
	// Establish per-archive write claims in sync_metadata before writing or
	// deleting any dependent rows for sessions not already owned in sessions.
	// Concurrent archives see the claim and skip before touching dependents,
	// and interrupted first pushes remain attributable to this archive so
	// subsequent local hard deletes clean up their orphaned rows safely.
	var needClaim []db.Session
	for _, pw := range planned {
		id := pw.p.session.ID
		if mirror, found := currentMirror[id]; found && mirror.hasSession && mirror.archiveID == s.archiveID && mirror.claimArchiveID != s.archiveID {
			continue
		}
		needClaim = append(needClaim, pw.p.session)
	}
	claimedSet := make(map[string]bool, len(needClaim))
	if len(needClaim) > 0 {
		claimedSet, err = s.claimSessions(ctx, needClaim, fingerprints, version)
		if err != nil {
			return nil, err
		}
		filtered := planned[:0]
		for _, pw := range planned {
			id := pw.p.session.ID
			mirror, found := currentMirror[id]
			alreadyOwnedWithoutClaim := found && mirror.hasSession && mirror.archiveID == s.archiveID && mirror.claimArchiveID != s.archiveID
			if !alreadyOwnedWithoutClaim && !claimedSet[id] {
				log.Printf("clickhouse push: session %s: skipping — claimed concurrently by another archive", id)
				written[pw.batchIdx] = sessionWritten{conflict: true}
				continue
			}
			filtered = append(filtered, pw)
		}
		planned = filtered
		if len(planned) == 0 {
			return written, nil
		}
	}

	// Reject writes older than published metadata or dependent rows before
	// inserting or deleting any dependent rows (including for sessions already
	// owned by this archive that skipped claimSessions). Allow idempotent
	// same-version retries of this exact publication (same archiveID and
	// matching fingerprint for sessions, same archiveID for snapshots/claims)
	// so partial failures after snapshot or session insertion can retry cleanly.
	// When requireAnchor is true (after claimSessions), every session must
	// still hold either this batch's active claim (when ownClaimed) or a live
	// own row in sessions (when !ownClaimed), preventing a concurrent deletion
	// from retiring ownership while this batch resurrects the deleted session.
	isNewerOrConflictingMeta := func(mirror mirrorSession, found bool, wantFP string, ownClaimed, requireAnchor bool) bool {
		if !found {
			return requireAnchor
		}
		if mirror.sessionVersion > version || mirror.snapshotVersion > version ||
			mirror.claimVersion > version || mirror.claimRetiredVersion >= version {
			return true
		}
		if mirror.sessionVersion == version && (mirror.archiveID != s.archiveID || mirror.fingerprint != wantFP) {
			return true
		}
		if mirror.snapshotVersion == version && mirror.snapshotArchiveID != s.archiveID {
			return true
		}
		if ownClaimed {
			if requireAnchor {
				hasOwnClaim := mirror.claimArchiveID == s.archiveID && mirror.claimVersion == version
				hasOwnPub := mirror.hasSession && mirror.archiveID == s.archiveID && mirror.sessionVersion == version
				if !hasOwnClaim && !hasOwnPub {
					return true
				}
			}
			return false
		}
		if mirror.claimArchiveID == s.archiveID && mirror.claimVersion > 0 {
			return true
		}
		if !mirror.hasSession || mirror.archiveID != s.archiveID {
			return true
		}
		return false
	}
	persistMirrorFloor := func(mirror mirrorSession) {
		var maxFloor uint64
		if mirror.archiveID == s.archiveID && mirror.sessionVersion > version {
			maxFloor = max(maxFloor, mirror.sessionVersion)
		}
		if mirror.snapshotArchiveID == s.archiveID && mirror.snapshotVersion > version {
			maxFloor = max(maxFloor, mirror.snapshotVersion)
		}
		if mirror.claimArchiveID == s.archiveID && mirror.claimVersion > version {
			maxFloor = max(maxFloor, mirror.claimVersion)
		}
		if mirror.claimRetiredVersion >= version {
			maxFloor = max(maxFloor, mirror.claimRetiredVersion)
		}
		if maxFloor > 0 {
			_ = s.persistFutureVersionFloor(ctx, maxFloor)
		}
	}
	plannedIDs := make([]string, len(planned))
	var newlyAcquiredIDs []string
	for i, pw := range planned {
		id := pw.p.session.ID
		plannedIDs[i] = id
		if mirror, hadMirror := currentMirror[id]; !hadMirror || !mirror.hasSession || mirror.archiveID != s.archiveID {
			newlyAcquiredIDs = append(newlyAcquiredIDs, id)
		}
	}
	claimedIDs := slices.Collect(maps.Keys(claimedSet))
	for _, pw := range planned {
		id := pw.p.session.ID
		if mirror, found := currentMirror[id]; isNewerOrConflictingMeta(mirror, found, fingerprints[id].full, claimedSet[id], false) {
			persistMirrorFloor(mirror)
			if err := s.releaseSessionClaims(ctx, claimedIDs, version); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("clickhouse session %s has newer mirror metadata (sessions=%d, snapshot=%d) than push_version %d; retry after the newer write finishes or check the system clock",
				id, mirror.sessionVersion, mirror.snapshotVersion, version)
		}
	}
	preNewerDeps, err := s.sessionsWithNewerDependents(ctx, plannedIDs, version)
	if err != nil {
		return nil, err
	}
	if len(preNewerDeps) > 0 {
		for _, maxDepVer := range preNewerDeps {
			_ = s.persistFutureVersionFloor(ctx, maxDepVer)
		}
		if err := s.releaseSessionClaims(ctx, claimedIDs, version); err != nil {
			return nil, err
		}
		for _, id := range plannedIDs {
			if preNewerDeps[id] > 0 {
				return nil, fmt.Errorf("clickhouse session %s has newer dependent rows (push_version > %d); retry after the newer write finishes or check the system clock",
					id, version)
			}
		}
	}
	// Clear any leftover vector_push_state (including stale rows from a former
	// owner after a pre-upgrade exclusion), vector_chunks, and vector_documents
	// on sessions this archive is newly acquiring. Because newlyAcquiredIDs
	// hold no foreign ownership in sessions, usage_session_snapshots, or active
	// claims (enforced by exactDeletionGuardSQL), any pre-existing vector row
	// is stale and must be removed before publishing even when vector uploads
	// are disabled or the local archive has no search documents. If any
	// future-dated row exists (push_version >= version, e.g. from an
	// ahead-of-clock interrupted upload), raise this archive's version floor
	// and fail retryably so the next push cleans it up under exact ownership.
	if len(newlyAcquiredIDs) > 0 {
		for stateBatch := range guardedIDBatches(uniqueIDs(newlyAcquiredIDs), 6, sqlStringWorstBytes(sessionClaimKeyPrefix)+48) {
			placeholders, idArgs := inArgs(stateBatch)
			keyPlaceholders, keyArgs := inArgs(claimKeys(stateBatch))
			delGuard := exactDeletionGuardSQL("session_id", placeholders, keyPlaceholders, s.runGuard, nil)
			delGuardArgs := exactDeletionGuardArgs(idArgs, keyArgs, s.archiveID, version, s.runGuard, nil)

			var maxStateVer, maxChunkVer, maxDocVer uint64
			for _, check := range []struct {
				table string
				dst   *uint64
			}{
				{"vector_push_state", &maxStateVer},
				{"vector_chunks", &maxChunkVer},
				{"vector_documents", &maxDocVer},
			} {
				if err := s.conn.QueryRowContext(ctx,
					"SELECT coalesce(max(push_version), toUInt64(0)) FROM "+check.table+
						" WHERE session_id IN ("+placeholders+") SETTINGS final = 0",
					idArgs...).Scan(check.dst); err != nil {
					return nil, fmt.Errorf("checking stale clickhouse %s for acquired sessions: %w", check.table, err)
				}
			}
			maxVecVer := max(maxStateVer, maxChunkVer, maxDocVer)
			if maxVecVer >= version {
				_ = s.persistFutureVersionFloor(ctx, maxVecVer)
				if err := s.releaseSessionClaims(ctx, claimedIDs, version); err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("clickhouse acquired session %s has newer vector rows (push_version %d >= %d); retry after the newer write finishes or check the system clock",
					stateBatch[0], maxVecVer, version)
			}
			if maxStateVer > 0 {
				if _, err := s.conn.ExecContext(ctx,
					"DELETE FROM vector_push_state WHERE session_id IN ("+placeholders+") AND push_version < ?"+delGuard,
					slices.Concat(idArgs, []any{version}, delGuardArgs)...); err != nil {
					return nil, fmt.Errorf("clearing stale clickhouse vector_push_state for acquired sessions: %w", err)
				}
			}
			if maxChunkVer > 0 {
				if _, err := s.conn.ExecContext(ctx,
					"DELETE FROM vector_chunks WHERE session_id IN ("+placeholders+") AND push_version < ?"+delGuard,
					slices.Concat(idArgs, []any{version}, delGuardArgs)...); err != nil {
					return nil, fmt.Errorf("clearing stale clickhouse vector_chunks for acquired sessions: %w", err)
				}
			}
			if maxDocVer > 0 {
				if _, err := s.conn.ExecContext(ctx,
					"DELETE FROM vector_documents WHERE session_id IN ("+placeholders+") AND push_version < ?"+delGuard,
					slices.Concat(idArgs, []any{version}, delGuardArgs)...); err != nil {
					return nil, fmt.Errorf("clearing stale clickhouse vector_documents for acquired sessions: %w", err)
				}
			}
		}
	}

	var content []contentWrite
	var links, published []sessionPayload
	publications := make(map[string]sessionPublication, len(planned))
	keptThrough := map[string]int{}
	carries := map[string]snapshotCarry{}
	for _, pw := range planned {
		p, w := pw.p, pw.w
		id := p.session.ID
		if w.keepMessages > 0 {
			if keptPublished[id] {
				keptThrough[id] = kept[id].through
				carries[id] = snapshotCarry{rows: w.keptHashes.all, through: keptThrough[id]}
			} else {
				// Another push wrote or removed rows among the ones this push
				// would keep, so they no longer hold this archive's content.
				w = rewriteSession
			}
		} else if w.row && !w.content && w.keptHashes.all != "" && len(p.messages) > 0 {
			// The kept content includes every message.
			carries[id] = snapshotCarry{rows: w.keptHashes.all, through: p.messages[len(p.messages)-1].Ordinal}
		}
		n := 0
		switch {
		case w.content:
			content = append(content, contentWrite{payload: p, keep: w.keepMessages})
			publication := sessionPublication{contentVersion: version, rowsVersion: version, hashes: pw.hashes}
			if w.keepMessages > 0 {
				publication.contentVersion = w.keptVersion
			}
			publications[id] = publication
			n = len(p.messages) - w.keepMessages
		case w.row:
			publications[id] = sessionPublication{
				contentVersion: w.keptVersion, rowsVersion: w.keptRowsVersion, hashes: w.keptHashes,
			}
		}
		if w.row {
			published = append(published, p)
		}
		if w.commitLinks && !w.content {
			links = append(links, p)
		}
		written[pw.batchIdx] = sessionWritten{write: w, messages: n}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return nil, err
	} else if superseded {
		if err := s.releaseSessionClaims(ctx, claimedIDs, version); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("clickhouse batch write at push_version %d was superseded by a newer full push run", version)
	}
	if err := s.insertDependents(ctx, content, version); err != nil {
		return nil, err
	}
	if err := insertCommitLinks(ctx, s.conn, links, version); err != nil {
		return nil, err
	}
	ids := make([]string, len(content))
	for i, c := range content {
		ids[i] = c.payload.session.ID
	}
	// Price the new usage rows right after they become readable. Until this
	// returns, a usage read prices the updated session's events per request.
	if len(ids) > 0 && s.pricer == nil {
		pricer, err := s.newUsagePricer(ctx)
		if err != nil {
			return nil, err
		}
		s.pricer = pricer
	}
	for batchIDs := range idBatches(ids) {
		if err := s.priceUsageBatch(ctx, s.pricer, usagePriceScope{sessionIDs: batchIDs}); err != nil {
			return nil, err
		}
	}
	// Re-check ownership and claims before deleting older dependent rows so a
	// concurrent archive that won ownership while this batch inserted
	// dependents does not lose its older rows to deleteVanishedRows, and remove
	// our own uncommitted rows for any conflicted session so they do not shadow
	// or pollute the winner.
	contentIDSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		contentIDSet[id] = true
	}
	if len(ids) > 0 || len(links) > 0 {
		checkIDs := uniqueIDs(append(slices.Clone(ids), sessionIDs(sessionsOf(links))...))
		vanishMirror, err := s.readMirrorSessions(ctx, checkIDs)
		if err != nil {
			return nil, err
		}
		vanishNewerDeps, err := s.sessionsWithNewerDependents(ctx, checkIDs, version)
		if err != nil {
			return nil, err
		}
		foreignNow := make(map[string]bool)
		var conflictedIDs, staleIDs []string
		for _, sess := range batch {
			pushedMachine := db.MirroredSessionMachine(sess, s.machine)
			mirror, found := vanishMirror[sess.ID]
			if found &&
				isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
				foreignNow[sess.ID] = true
				conflictedIDs = append(conflictedIDs, sess.ID)
				written[batchIndex[sess.ID]] = sessionWritten{conflict: true}
				continue
			}
			if !contentIDSet[sess.ID] && !slices.ContainsFunc(links, func(p sessionPayload) bool { return p.session.ID == sess.ID }) {
				continue
			}
			if isNewerOrConflictingMeta(mirror, found, fingerprints[sess.ID].full, claimedSet[sess.ID], true) ||
				vanishNewerDeps[sess.ID] > 0 {
				persistMirrorFloor(mirror)
				if maxDepVer := vanishNewerDeps[sess.ID]; maxDepVer > 0 {
					_ = s.persistFutureVersionFloor(ctx, maxDepVer)
				}
				staleIDs = append(staleIDs, sess.ID)
			}
		}
		if len(staleIDs) > 0 {
			// Retract only uncommitted rows for sessions that do not have a
			// live own sessions row that may have folded our version via
			// ReplacingMergeTree merges; schedule recovery if a retained
			// session's fingerprint differs.
			retract := make([]string, 0, len(conflictedIDs)+len(checkIDs))
			retract = append(retract, conflictedIDs...)
			needsRecovery := false
			for _, id := range checkIDs {
				if foreignNow[id] {
					continue
				}
				m, ok := vanishMirror[id]
				if ok && m.hasSession && m.archiveID == s.archiveID {
					if m.fingerprint != fingerprints[id].full {
						needsRecovery = true
					}
					continue
				}
				retract = append(retract, id)
			}
			if err := s.deleteSessionRowsAtVersion(ctx, retract, version); err != nil {
				return nil, err
			}
			if err := s.releaseSessionClaims(ctx, slices.Concat(retract, claimedIDs), version); err != nil {
				return nil, err
			}
			if needsRecovery {
				if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
					return nil, err
				}
			}
			return nil, fmt.Errorf("clickhouse session %s has newer mirror data (push_version %d); retry after the newer write finishes or check the system clock",
				staleIDs[0], version)
		}
		if len(foreignNow) > 0 {
			if err := s.deleteSessionRowsAtVersion(ctx, conflictedIDs, version); err != nil {
				return nil, err
			}
			if err := s.releaseSessionClaims(ctx, conflictedIDs, version); err != nil {
				return nil, err
			}
			ids = slices.DeleteFunc(ids, func(id string) bool { return foreignNow[id] })
			links = slices.DeleteFunc(links, func(p sessionPayload) bool { return foreignNow[p.session.ID] })
			published = slices.DeleteFunc(published, func(p sessionPayload) bool { return foreignNow[p.session.ID] })
		}
	}
	retractOnRunSupersession := func(retractCandidates []string) error {
		retractCandidates = uniqueIDs(retractCandidates)
		if len(retractCandidates) > 0 {
			freshMirror, err := s.readMirrorSessions(ctx, retractCandidates)
			if err != nil {
				return err
			}
			var safeRetract []string
			needsRecovery := false
			for _, id := range retractCandidates {
				m, ok := freshMirror[id]
				if ok && m.hasSession && m.archiveID == s.archiveID {
					// ReplacingMergeTree merges (such as OPTIMIZE TABLE FINAL)
					// can fold an earlier unchanged row into this push's
					// version while a newer full push kept the session
					// unchanged. Never retract dependent rows for a session
					// still owned by this archive in sessions FINAL.
					if m.fingerprint != fingerprints[id].full {
						needsRecovery = true
					}
					continue
				}
				safeRetract = append(safeRetract, id)
			}
			if len(safeRetract) > 0 {
				if err := s.deleteSessionRowsAtVersion(ctx, safeRetract, version); err != nil {
					return err
				}
			}
			if needsRecovery {
				if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
					return err
				}
			}
		}
		return s.releaseSessionClaims(ctx, slices.Concat(retractCandidates, claimedIDs), version)
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return nil, err
	} else if superseded {
		retract := uniqueIDs(append(slices.Clone(ids), sessionIDs(sessionsOf(links))...))
		if err := retractOnRunSupersession(retract); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("clickhouse batch write at push_version %d was superseded by a newer full push run", version)
	}
	// The usage_messages view never sees deletes, so a shorter republished
	// session would leave its removed ordinals behind at the old version.
	if err := s.deleteVanishedRows(ctx, ids, slices.Concat(dependentTables, []string{"usage_messages"}),
		keptThrough, version); err != nil {
		return nil, err
	}
	if err := s.deleteVanishedRows(ctx, sessionIDs(sessionsOf(links)), []string{"commit_links"}, nil, version); err != nil {
		return nil, err
	}
	if s.hooks != nil && s.hooks.beforeSessionRows != nil {
		if err := s.hooks.beforeSessionRows(batch); err != nil {
			return nil, err
		}
	}
	// Re-check ownership, active claims, and dependent-row freshness right
	// before publishing snapshots and session rows: a concurrent archive that
	// won the claim or overwrote dependent rows at a higher push_version must
	// not be overwritten by our stale metadata.
	if len(published) > 0 {
		pubIDs := sessionIDs(sessionsOf(published))
		pubMirror, err := s.readMirrorSessions(ctx, pubIDs)
		if err != nil {
			return nil, err
		}
		newerDeps, err := s.sessionsWithNewerDependents(ctx, pubIDs, version)
		if err != nil {
			return nil, err
		}
		stillOwned := published[:0]
		var cleanupIDs, retryableIDs, recheckVanishedIDs []string
		needsPubRecovery := false
		for _, pub := range published {
			pushedMachine := db.MirroredSessionMachine(pub.session, s.machine)
			mirror, hasMirror := pubMirror[pub.session.ID]
			if hasMirror &&
				isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
				ownerArchive, ownerMachine := mirror.effectiveOwner()
				log.Printf("clickhouse push: session %s: skipping publication — owned by %s, this pusher is archive %q (machine %q)",
					pub.session.ID, formatConflictOwner(ownerArchive, ownerMachine), s.archiveID, pushedMachine)
				written[batchIndex[pub.session.ID]] = sessionWritten{conflict: true}
				cleanupIDs = append(cleanupIDs, pub.session.ID)
				continue
			}
			if isNewerOrConflictingMeta(mirror, hasMirror, fingerprints[pub.session.ID].full, claimedSet[pub.session.ID], true) ||
				newerDeps[pub.session.ID] > 0 {
				log.Printf("clickhouse push: session %s: deferring publication — newer mirror rows exist without foreign owner",
					pub.session.ID)
				persistMirrorFloor(mirror)
				if maxDepVer := newerDeps[pub.session.ID]; maxDepVer > 0 {
					_ = s.persistFutureVersionFloor(ctx, maxDepVer)
				}
				if hasMirror && mirror.hasSession && mirror.archiveID == s.archiveID {
					if mirror.fingerprint != fingerprints[pub.session.ID].full {
						needsPubRecovery = true
					}
				} else {
					cleanupIDs = append(cleanupIDs, pub.session.ID)
				}
				retryableIDs = append(retryableIDs, pub.session.ID)
				continue
			}
			stillOwned = append(stillOwned, pub)
			if contentIDSet[pub.session.ID] {
				recheckVanishedIDs = append(recheckVanishedIDs, pub.session.ID)
			}
		}
		if len(cleanupIDs) > 0 {
			if err := s.deleteSessionRowsAtVersion(ctx, cleanupIDs, version); err != nil {
				return nil, err
			}
			if err := s.releaseSessionClaims(ctx, cleanupIDs, version); err != nil {
				return nil, err
			}
		}
		if len(retryableIDs) > 0 {
			if err := s.releaseSessionClaims(ctx, retryableIDs, version); err != nil {
				return nil, err
			}
			if needsPubRecovery {
				if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
					return nil, err
				}
			}
			return nil, fmt.Errorf("clickhouse session %s has newer mirror data (push_version %d); retry after the newer write finishes or check the system clock",
				retryableIDs[0], version)
		}
		if len(recheckVanishedIDs) > 0 {
			vanished, err := s.sessionsWithVanishedRows(ctx, recheckVanishedIDs, topLevelDependentTables, keptThrough, version)
			if err != nil {
				return nil, err
			}
			if len(vanished) > 0 {
				if err := s.deleteVanishedRows(ctx, vanished, slices.Concat(dependentTables, []string{"usage_messages"}),
					keptThrough, version); err != nil {
					return nil, err
				}
			}
		}
		published = stillOwned
	}
	if s.hooks != nil && s.hooks.beforeSnapshotInsert != nil && len(published) > 0 {
		if err := s.hooks.beforeSnapshotInsert(sessionsOf(published)); err != nil {
			return nil, err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return nil, err
	} else if superseded {
		retract := uniqueIDs(slices.Concat(ids, sessionIDs(sessionsOf(links)), sessionIDs(sessionsOf(published))))
		if err := retractOnRunSupersession(retract); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("clickhouse batch write at push_version %d was superseded by a newer full push run", version)
	}
	if err := s.insertUsageSessionSnapshots(ctx, published, publications, carries, version); err != nil {
		return nil, err
	}
	if s.hooks != nil && s.hooks.afterSnapshotInsert != nil && len(published) > 0 {
		if err := s.hooks.afterSnapshotInsert(sessionsOf(published)); err != nil {
			return nil, err
		}
	}
	if err := s.insertSessions(ctx, published, publications, version); err != nil {
		return nil, err
	}
	if s.hooks != nil && s.hooks.afterSessionInsert != nil && len(published) > 0 {
		if err := s.hooks.afterSessionInsert(sessionsOf(published)); err != nil {
			return nil, err
		}
	}
	// Verify every published session after publication: if a higher-version
	// concurrent archive won ownership, retract our lower-version rows and mark
	// conflict; if a higher-version write from THIS archive superseded our
	// session or snapshot row in ReplacingMergeTree FINAL, preserve our
	// dependent rows because the newer publication may be a metadata-only
	// update or append that retained them, and return a retryable error; if our
	// publication disappeared or lost messages to a concurrent deletion,
	// retract our rows at version and return a retryable error; otherwise
	// release any claim acquired for this batch now that sessions records
	// permanent ownership.
	if len(published) > 0 {
		pubSessions := sessionsOf(published)
		pubIDs := sessionIDs(pubSessions)
		postMirror, err := s.readMirrorSessions(ctx, pubIDs)
		if err != nil {
			return nil, err
		}
		if s.hooks != nil && s.hooks.beforePostPubMessageCount != nil {
			if err := s.hooks.beforePostPubMessageCount(pubSessions); err != nil {
				return nil, err
			}
		}
		// Verify that every published non-empty session still has its expected
		// message rows in ClickHouse FINAL so a concurrent same-archive
		// deletion running between dependent insertion and publication never
		// leaves a published session row with zero or partial messages.
		expectMsgCount := make(map[string]int, len(published))
		var checkMsgIDs []string
		for _, pub := range published {
			if len(pub.messages) > 0 {
				expectMsgCount[pub.session.ID] = len(pub.messages)
				checkMsgIDs = append(checkMsgIDs, pub.session.ID)
			}
		}
		actualMsgCount := make(map[string]int, len(checkMsgIDs))
		maxMsgVer := make(map[string]uint64, len(checkMsgIDs))
		for msgBatch := range idBatches(checkMsgIDs) {
			placeholders, args := inArgs(msgBatch)
			if err := func() error {
				rows, err := s.conn.QueryContext(ctx,
					"SELECT session_id, count(), max(push_version) FROM messages FINAL WHERE session_id IN ("+placeholders+") GROUP BY session_id",
					args...)
				if err != nil {
					return fmt.Errorf("verifying clickhouse published message counts: %w", err)
				}
				defer rows.Close()
				for rows.Next() {
					var id string
					var n, maxVer uint64
					if err := rows.Scan(&id, &n, &maxVer); err != nil {
						return fmt.Errorf("scanning clickhouse published message count: %w", err)
					}
					actualMsgCount[id] = int(n)
					maxMsgVer[id] = maxVer
				}
				return rows.Err()
			}(); err != nil {
				return nil, err
			}
		}
		var recheckIDs []string
		for _, sess := range pubSessions {
			pushedMachine := db.MirroredSessionMachine(sess, s.machine)
			mirror, hasMirror := postMirror[sess.ID]
			if hasMirror && isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
				continue
			}
			if hasMirror && (mirror.sessionVersion > version || mirror.snapshotVersion > version) {
				continue
			}
			wantN, check := expectMsgCount[sess.ID]
			if !hasMirror || mirror.sessionVersion != version || mirror.snapshotVersion != version || (check && actualMsgCount[sess.ID] != wantN) {
				recheckIDs = append(recheckIDs, sess.ID)
			}
		}
		if len(recheckIDs) > 0 {
			freshMirror, err := s.readMirrorSessions(ctx, recheckIDs)
			if err != nil {
				return nil, err
			}
			for _, id := range recheckIDs {
				if m, ok := freshMirror[id]; ok {
					postMirror[id] = m
				} else {
					delete(postMirror, id)
				}
			}
		}
		var foreignRetractIDs, sameArchiveRetractIDs, supersededIDs, releaseIDs []string
		for _, sess := range pubSessions {
			pushedMachine := db.MirroredSessionMachine(sess, s.machine)
			mirror, hasMirror := postMirror[sess.ID]
			if hasMirror && isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
				written[batchIndex[sess.ID]] = sessionWritten{conflict: true}
				foreignRetractIDs = append(foreignRetractIDs, sess.ID)
				continue
			}
			sameArchiveNewer := (hasMirror && (mirror.sessionVersion > version || mirror.snapshotVersion > version ||
				(mirror.claimArchiveID == s.archiveID && mirror.claimVersion > version))) ||
				maxMsgVer[sess.ID] > version
			if sameArchiveNewer {
				// A newer same-archive write or publication (such as a
				// metadata-only update or append completing between the mirror
				// metadata read and message-count verification) superseded us.
				// Preserve dependent rows at version because the newer
				// publication may retain them, and only retire our older claim.
				if claimedSet[sess.ID] {
					releaseIDs = append(releaseIDs, sess.ID)
				}
				supersededIDs = append(supersededIDs, sess.ID)
				continue
			}
			if !hasMirror || mirror.sessionVersion != version || mirror.snapshotVersion != version {
				sameArchiveRetractIDs = append(sameArchiveRetractIDs, sess.ID)
				supersededIDs = append(supersededIDs, sess.ID)
				continue
			}
			if wantN, check := expectMsgCount[sess.ID]; check && actualMsgCount[sess.ID] != wantN {
				sameArchiveRetractIDs = append(sameArchiveRetractIDs, sess.ID)
				supersededIDs = append(supersededIDs, sess.ID)
				continue
			}
			if claimedSet[sess.ID] {
				releaseIDs = append(releaseIDs, sess.ID)
			}
		}
		if len(foreignRetractIDs) > 0 {
			if err := s.retractSessionPublicationAtVersion(ctx, foreignRetractIDs, version, false); err != nil {
				return nil, err
			}
		}
		if len(sameArchiveRetractIDs) > 0 {
			if err := s.retractSessionPublicationAtVersion(ctx, sameArchiveRetractIDs, version, true); err != nil {
				return nil, err
			}
		}
		if len(releaseIDs) > 0 {
			if err := s.releaseSessionClaims(ctx, releaseIDs, version); err != nil {
				return nil, err
			}
		}
		if superseded, err := s.isRunSuperseded(ctx); err != nil {
			return nil, err
		} else if superseded {
			// A newer same-archive full push run changed full_push_run while
			// this batch published. Refresh ownership and publication versions
			// right now so a newer metadata-only session update (which reuses
			// our messages) is never damaged, and only retract our exact
			// version when the newer project filter or local deletion requires
			// removing the session (keeping valid in-scope rows that a newer
			// full push accepted unchanged).
			freshMirror, err := s.readMirrorSessions(ctx, pubIDs)
			if err != nil {
				return nil, err
			}
			freshNewerDeps, err := s.sessionsWithNewerDependents(ctx, pubIDs, version)
			if err != nil {
				return nil, err
			}
			newerProjects, newerExclude, hasNewerScope, err := s.currentArchivePushScope(ctx)
			if err != nil {
				return nil, err
			}
			localProjects, err := s.local.SessionProjectsByIDs(ctx, pubIDs)
			if err != nil {
				return nil, err
			}
			var runRetractIDs []string
			for _, sess := range pubSessions {
				pushedMachine := db.MirroredSessionMachine(sess, s.machine)
				mirror, hasMirror := freshMirror[sess.ID]
				if hasMirror && isForeignSessionOwner(mirror.effectiveArchiveID(), mirror.machine, s.archiveID, pushedMachine) {
					continue
				}
				sameArchiveNewer := (hasMirror && (mirror.sessionVersion > version || mirror.snapshotVersion > version ||
					(mirror.claimArchiveID == s.archiveID && mirror.claimVersion > version))) ||
					maxMsgVer[sess.ID] > version || freshNewerDeps[sess.ID] > 0
				if sameArchiveNewer {
					continue
				}
				if !hasMirror || mirror.sessionVersion != version || mirror.snapshotVersion != version {
					continue
				}
				localProj, stillLocal := localProjects[sess.ID]
				if hasNewerScope && stillLocal &&
					db.ProjectMatchesPushScope(sess.Project, newerProjects, newerExclude) &&
					db.ProjectMatchesPushScope(localProj, newerProjects, newerExclude) {
					continue
				}
				runRetractIDs = append(runRetractIDs, sess.ID)
			}
			if len(runRetractIDs) > 0 {
				if err := s.retractSessionPublicationAtVersion(ctx, runRetractIDs, version, true); err != nil {
					return nil, err
				}
			}
			if len(pubIDs) > 0 {
				if err := s.releaseSessionClaims(ctx, pubIDs, version); err != nil {
					return nil, err
				}
			}
			if len(runRetractIDs) > 0 {
				if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
					return nil, err
				}
			}
			return nil, fmt.Errorf("clickhouse batch publication at push_version %d was superseded by a newer full push run", version)
		}
		if len(supersededIDs) > 0 {
			id := supersededIDs[0]
			m := postMirror[id]
			return nil, fmt.Errorf("clickhouse session %s publication at push_version %d was superseded (sessions=%d, snapshot=%d); retry after the newer write finishes or check the system clock",
				id, version, m.sessionVersion, m.snapshotVersion)
		}
	}
	return written, nil
}

// sessionsWithNewerDependents returns the subset of ids that have any row in a
// top-level dependent table written at a push_version strictly greater than
// version, mapped to the maximum push_version observed per session.
func (s *Sync) sessionsWithNewerDependents(ctx context.Context, ids []string, version uint64) (map[string]uint64, error) {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	newer := make(map[string]uint64)
	for batch := range idBatches(ids) {
		placeholders, idArgs := inArgs(batch)
		args := slices.Concat(idArgs, []any{version})
		for _, table := range topLevelDependentTables {
			if err := func() error {
				rows, err := s.conn.QueryContext(ctx,
					"SELECT session_id, max(push_version) FROM "+table+
						" WHERE session_id IN ("+placeholders+") AND push_version > ? GROUP BY session_id SETTINGS final = 0",
					args...)
				if err != nil {
					return fmt.Errorf("checking newer clickhouse %s rows: %w", table, err)
				}
				defer rows.Close()
				for rows.Next() {
					var id string
					var maxVer uint64
					if err := rows.Scan(&id, &maxVer); err != nil {
						return fmt.Errorf("scanning newer clickhouse %s row: %w", table, err)
					}
					if maxVer > newer[id] {
						newer[id] = maxVer
					}
				}
				return rows.Err()
			}(); err != nil {
				return nil, err
			}
		}
	}
	return newer, nil
}

// sessionsWithVanishedRows returns the subset of ids that still have rows in
// tables at push_version < version for keys this push did not write.
func (s *Sync) sessionsWithVanishedRows(
	ctx context.Context, ids, tables []string, keptThrough map[string]int, version uint64,
) ([]string, error) {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool)
	for batchIDs := range guardedIDBatches(ids, 3, 48) {
		placeholders, idArgs := inArgs(batchIDs)
		for _, table := range tables {
			var bound string
			var boundArgs []any
			if column, ok := messageOrdinalColumn[table]; ok {
				bound, boundArgs = keptOrdinalBound(column, ">", batchIDs, keptThrough)
			}
			condition, err := vanishedRowsCondition(table, placeholders, bound)
			if err != nil {
				return nil, err
			}
			args := slices.Concat(idArgs, []any{version}, boundArgs, idArgs, []any{version})
			if err := func() error {
				rows, err := s.conn.QueryContext(ctx,
					"SELECT DISTINCT session_id FROM "+table+" WHERE "+condition+" SETTINGS final = 0",
					args...)
				if err != nil {
					return fmt.Errorf("checking vanished clickhouse %s rows: %w", table, err)
				}
				defer rows.Close()
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err != nil {
						return fmt.Errorf("scanning vanished clickhouse %s row: %w", table, err)
					}
					seen[id] = true
				}
				return rows.Err()
			}(); err != nil {
				return nil, err
			}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// deleteSessionRowsAtVersion removes only the uncommitted dependent rows
// written by this exact push version for conflicted sessions.
func (s *Sync) deleteSessionRowsAtVersion(ctx context.Context, ids []string, version uint64) error {
	return s.deleteSessionRowsAtVersionGuarded(ctx, ids, version, false)
}

func (s *Sync) deleteSessionRowsAtVersionGuarded(ctx context.Context, ids []string, version uint64, preserveNewerSameArchive bool) error {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil
	}
	tables := slices.Concat(dependentTables, derivedSessionTables)
	for batch := range idBatches(ids) {
		placeholders, idArgs := inArgs(batch)
		args := slices.Concat(idArgs, []any{version})
		guardSQL := ""
		var guardArgs []any
		if preserveNewerSameArchive {
			guardSQL = " AND session_id NOT IN (SELECT id FROM sessions FINAL WHERE id IN (" + placeholders + ") AND source_archive_id = ? AND push_version > ?)" +
				" AND session_id NOT IN (SELECT id FROM " + usageSessionSnapshotTable + " FINAL WHERE id IN (" + placeholders + ") AND source_archive_id = ? AND push_version > ?)"
			guardArgs = slices.Concat(idArgs, []any{s.archiveID, version}, idArgs, []any{s.archiveID, version})
		}
		delArgs := slices.Concat(args, guardArgs)
		for _, table := range tables {
			var present uint8
			if err := s.conn.QueryRowContext(ctx,
				"SELECT count() > 0 FROM (SELECT 1 FROM "+table+
					" WHERE session_id IN ("+placeholders+") AND push_version = ? LIMIT 1) SETTINGS final = 0",
				args...).Scan(&present); err != nil {
				return fmt.Errorf("checking conflicted clickhouse %s rows: %w", table, err)
			}
			if present == 0 {
				continue
			}
			if _, err := s.conn.ExecContext(ctx,
				"DELETE FROM "+table+" WHERE session_id IN ("+placeholders+") AND push_version = ?"+guardSQL,
				delArgs...); err != nil {
				return fmt.Errorf("deleting conflicted clickhouse %s rows: %w", table, err)
			}
		}
	}
	return nil
}

func sessionsOf(payloads []sessionPayload) []db.Session {
	out := make([]db.Session, len(payloads))
	for i, p := range payloads {
		out[i] = p.session
	}
	return out
}

// deleteVanishedRows removes, from each table, the rows older pushes wrote for
// the sessions under keys this push did not write. In an ordinal-keyed table
// it leaves alone the rows at or below each session's last kept ordinal in
// keptThrough.
//
// Each DELETE runs as a mutation that writes a new version of every part of
// its table, even when no row matches. A push that only appends to its
// sessions vanishes nothing, so a read first checks each table for such rows,
// and only a table that holds some gets a DELETE. Each table gets its own
// read, the size of its DELETE: the IDs make up most of the query text, and
// one read across every table of a full batch would pass ClickHouse's
// max_query_size.
func (s *Sync) deleteVanishedRows(
	ctx context.Context, ids, tables []string, keptThrough map[string]int, version uint64,
) error {
	for batchIDs := range guardedIDBatches(ids, 5, sqlStringWorstBytes(sessionClaimKeyPrefix)+48) {
		placeholders, idArgs := inArgs(batchIDs)
		keyPlaceholders, keyArgs := inArgs(claimKeys(batchIDs))
		for _, table := range tables {
			var bound string
			var boundArgs []any
			if column, ok := messageOrdinalColumn[table]; ok {
				bound, boundArgs = keptOrdinalBound(column, ">", batchIDs, keptThrough)
			}
			condition, err := vanishedRowsCondition(table, placeholders, bound)
			if err != nil {
				return err
			}
			args := slices.Concat(idArgs, []any{version}, boundArgs, idArgs, []any{version})
			// final=0 so the read sees every row the DELETE would,
			// superseded versions included.
			var vanished uint8
			if err := s.conn.QueryRowContext(ctx, "SELECT count() > 0 FROM (SELECT 1 FROM "+table+
				" WHERE "+condition+" LIMIT 1) SETTINGS final = 0", args...).Scan(&vanished); err != nil {
				return fmt.Errorf("finding older clickhouse %s rows: %w", table, err)
			}
			if vanished == 0 {
				continue
			}
			deleteGuard := foreignOwnershipGuardSQL("session_id", placeholders, keyPlaceholders)
			deleteArgs := slices.Concat(args, foreignOwnershipGuardArgs(idArgs, keyArgs, s.archiveID))
			if _, err := s.conn.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+condition+deleteGuard, deleteArgs...); err != nil {
				return fmt.Errorf("deleting older clickhouse %s rows: %w", table, err)
			}
		}
	}
	return nil
}

// vanishedRowsCondition returns the condition that selects the rows an older
// push wrote to table for the sessions in placeholders under keys this push
// did not write, further limited by bound. It takes the session IDs, the push
// version, bound's arguments, then the session IDs and the push version again.
//
// A key this push rewrote keeps its older row until ReplacingMergeTree
// collapses it, which every final=1 read already does. Deleting those rows too
// would write a patch row for each one: a re-pushed session would write one
// for every row it has, and every later read of the table pays to apply patch
// rows until merges fold them in. The subquery reads without FINAL because
// any row at or above the version marks its key as current.
func vanishedRowsCondition(table, placeholders, bound string) (string, error) {
	var key []string
	if table == "usage_messages" {
		key = usageMessagesOrderBy
	} else {
		spec, ok := tableByName(table)
		if !ok {
			return "", fmt.Errorf("missing clickhouse table specification for %s", table)
		}
		key = spec.orderBy
	}
	columns := strings.Join(key, ", ")
	return "session_id IN (" + placeholders + ") AND push_version < ?" + bound +
		" AND (" + columns + ") NOT IN (SELECT " + columns + " FROM " + table +
		" WHERE session_id IN (" + placeholders + ") AND push_version >= ? SETTINGS final = 0)", nil
}

// insertDependents writes the dependent rows of each session, skipping the
// ordinal-keyed rows of the messages a session keeps.
func (s *Sync) insertDependents(ctx context.Context, writes []contentWrite, version uint64) error {
	var messages, toolCalls, toolResults, images, usage, planUsage, totals, findings, pins, links [][]any
	for _, w := range writes {
		p := w.payload
		if p.planUsage != nil {
			row, err := planUsageRow(p.session.ID, p.planUsage, version)
			if err != nil {
				return err
			}
			planUsage = append(planUsage, row)
		}
		if p.total != nil {
			row, err := sessionUsageTotalRow(p.session.ID, p.total, version)
			if err != nil {
				return err
			}
			totals = append(totals, row)
		}
		for _, m := range p.messages[w.keep:] {
			messages = append(messages, messageRow(m, version))
			for i, tc := range m.ToolCalls {
				callIndex := db.ResolvedToolCallIndex(i, tc)
				toolCalls = append(toolCalls, toolCallRow(m, tc, callIndex, version))
				for _, ev := range tc.ResultEvents {
					toolResults = append(toolResults, toolResultEventRow(m, callIndex, ev, version))
				}
			}
		}
		for _, r := range p.imageText {
			if w.keep > 0 && r.MessageOrdinal <= p.messages[w.keep-1].Ordinal {
				continue
			}
			images = append(images, imageTextRow(r, version))
		}
		for _, ev := range p.usage {
			usage = append(usage, usageEventRow(ev, version))
		}
		for _, r := range p.commitLinks {
			links = append(links, commitLinkRow(r, false, version))
		}
		for i, f := range p.findings {
			findings = append(findings, secretFindingRow(f, i, version))
		}
		for _, pin := range p.pins {
			pins = append(pins, pinnedMessageRow(pin, version))
		}
	}
	if len(pins) > 0 {
		// Durably mark curation reconciliation incomplete BEFORE inserting
		// dependent pins so an interruption before session publication followed
		// by locally unpinning still triggers cleanup on the next push.
		if err := writeMetadata(ctx, s.conn, map[string]string{
			s.archiveKey(curationFingerprintKeyBase): "",
		}); err != nil {
			return err
		}
		s.pinsWritten = true
	}
	for _, block := range []struct {
		table string
		rows  [][]any
	}{
		{"messages", messages},
		{"tool_calls", toolCalls},
		{"tool_result_events", toolResults},
		{"image_text", images},
		{"usage_events", usage},
		{"session_plan_usage", planUsage},
		{"session_usage_totals", totals},
		{"secret_findings", findings},
		{"commit_links", links},
		{"pinned_messages", pins},
	} {
		if err := insertRows(ctx, s.conn, block.table, block.rows); err != nil {
			return err
		}
	}
	return nil
}

func (s *Sync) insertSessions(
	ctx context.Context, payloads []sessionPayload, publications map[string]sessionPublication, version uint64,
) error {
	rows := make([][]any, 0, len(payloads))
	for _, p := range payloads {
		rows = append(rows, s.sessionRow(p, publications[p.session.ID], version))
	}
	return insertRows(ctx, s.conn, "sessions", rows)
}

// insertCommitLinks writes the commit links of sessions whose other rows a
// push keeps.
func insertCommitLinks(ctx context.Context, conn *sql.DB, payloads []sessionPayload, version uint64) error {
	var rows [][]any
	for _, p := range payloads {
		for _, r := range p.commitLinks {
			rows = append(rows, commitLinkRow(r, false, version))
		}
	}
	return insertRows(ctx, conn, "commit_links", rows)
}

// insertRows sends one native block insert per table. The driver's
// database/sql interface batches Exec calls between Begin and Commit.
func insertRows(ctx context.Context, conn *sql.DB, table string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	spec, ok := tableByName(table)
	if !ok {
		return fmt.Errorf("clickhouse table %s has no spec", table)
	}
	return insertRowsSpec(ctx, conn, spec, rows)
}

func insertRowsSpec(ctx context.Context, conn *sql.DB, spec tableSpec, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	table := spec.name
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting clickhouse %s insert: %w", table, err)
	}
	stmt, err := tx.PrepareContext(ctx, insertSQL(spec))
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("preparing clickhouse %s insert: %w", table, err)
	}
	defer stmt.Close()
	for _, row := range rows {
		if len(row) != len(spec.columns)+1 {
			_ = tx.Rollback()
			return fmt.Errorf("clickhouse %s row has %d values for %d columns",
				table, len(row), len(spec.columns)+1)
		}
		if _, err := stmt.ExecContext(ctx, row...); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("appending clickhouse %s row: %w", table, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("writing clickhouse %s rows: %w", table, err)
	}
	return nil
}

func insertSQL(spec tableSpec) string {
	names := make([]string, 0, len(spec.columns)+1)
	for _, c := range spec.columns {
		names = append(names, c.name)
	}
	names = append(names, pushVersionCol)
	return "INSERT INTO " + spec.name + " (" + strings.Join(names, ", ") + ")"
}

// sessionRow renders the session row, which records what publication says
// about the session's dependent rows.
func (s *Sync) sessionRow(p sessionPayload, publication sessionPublication, version uint64) []any {
	sess := p.session
	row := []any{
		sess.ID, sess.Project, sess.ProjectAssigned,
		db.MirroredSessionMachine(sess, s.machine), sess.Agent,
		sess.AgentLabel, sess.Entrypoint, sess.SessionKind,
		nullString(sess.FirstMessage), nullString(sess.DisplayName), nullString(sess.SessionName),
		nullTime(sess.StartedAt), nullTime(sess.EndedAt),
		int64(sess.MessageCount), int64(sess.UserMessageCount),
		nullString(sess.FilePath), nullInt64(sess.FileSize), nullInt64(sess.FileMtime),
		nullInt64(sess.FileInode), nullInt64(sess.FileDevice), nullString(sess.FileHash),
		nullTime(sess.LocalModifiedAt), db.TranscriptRevisionValue(sess.TranscriptRevision),
		nullString(sess.ParentSessionID), sess.RelationshipType, p.isLaunched,
		int64(sess.TotalOutputTokens), int64(sess.PeakContextTokens),
		sess.HasTotalOutputTokens, sess.HasPeakContextTokens, sess.IsAutomated,
		int64(sess.ToolFailureSignalCount), int64(sess.ToolRetryCount),
		int64(sess.EditChurnCount), int64(sess.ConsecutiveFailureMax),
		sess.Outcome, sess.OutcomeConfidence, sess.EndedWithRole, int64(sess.FinalFailureStreak),
		nullString(sess.SignalsPendingSince),
		int64(sess.CompactionCount), int64(sess.MidTaskCompactionCount),
		sess.ContextPressureMax, nullIntPtr(sess.HealthScore), nullString(sess.HealthGrade),
		sess.HasToolCalls, sess.HasContextData,
		int64(sess.QualitySignalVersion), int64(sess.ShortPromptCount), sess.UnstructuredStart,
		int64(sess.MissingSuccessCriteriaCount), int64(sess.MissingVerificationCount),
		int64(sess.DuplicatePromptCount), int64(sess.NoCodeContextCount),
		int64(sess.RunawayToolLoopCount), int64(sess.DataVersion),
		sess.Cwd, sess.GitBranch, sess.SourceSessionID, sess.ForkedFromSessionID, sess.SourceVersion, sess.GroupKey, sess.TranscriptFidelity,
		int64(sess.ParserMalformedLines), sess.IsTruncated,
		nullTime(sess.DeletedAt), nullString(sess.DeletionCause), timeValue(sess.CreatedAt),
		nullString(sess.TerminationStatus),
		int64(sess.SecretLeakCount), sess.SecretsRulesVersion,
		db.EncodePRLinks(sess.PRLinks), db.LabelsArg(sess.Labels),
		lastMessageAt(p.messages), p.fingerprint.full, s.archiveID,
		int64(len(p.messages)),
	}
	row = append(row, computeDashboardFacts(p.messages).row()...)
	return append(row, p.fingerprint.content, publication.contentVersion, publication.hashes.all,
		publication.hashes.leading, publication.hashes.checkpoints, publication.rowsVersion, version)
}

func lastMessageAt(msgs []db.Message) *time.Time {
	var latest *time.Time
	for _, m := range msgs {
		t, ok := parseTimestamp(m.Timestamp)
		if !ok {
			continue
		}
		if latest == nil || t.After(*latest) {
			tt := t
			latest = &tt
		}
	}
	return latest
}

func messageRow(m db.Message, version uint64) []any {
	dialogue, _ := db.StoredDialogue(m.Content, m.ThinkingText, m.DialogueText)
	return []any{
		m.ID, m.SessionID, int64(m.Ordinal), m.Role, m.Content, m.ThinkingText, dialogue,
		timeValue(m.Timestamp), m.HasThinking, m.HasToolUse, int64(m.ContentLength),
		m.IsSystem, m.Model, m.ReasoningEffort, string(m.TokenUsage),
		int64(m.ContextTokens), int64(m.OutputTokens), m.ProviderID,
		m.HasContextTokens, m.HasOutputTokens, m.ClaudeMessageID, m.ClaudeRequestID,
		m.SourceType, m.SourceSubtype, m.PromptSource, m.DirectSkills.Encode(), m.SourceUUID, m.SourceParentUUID,
		m.IsSidechain, m.IsCompactBoundary,
		version,
	}
}

func toolCallRow(m db.Message, tc db.ToolCall, callIndex int, version uint64) []any {
	stored := db.DedupToolCallResultSummary(tc.ResultContent, tc.ResultEvents)
	length := tc.ResultContentLength
	if length == 0 {
		if stored != "" {
			length = len(stored)
		} else if sole, ok := db.SoleToolResultContent(tc.ResultEvents); ok {
			length = len(sole.Content)
		}
	}
	return []any{
		m.ID, int64(m.Ordinal), m.SessionID, tc.ToolName, tc.ObservedOutcome, tc.ObservedRepeat, tc.SequenceEnding, tc.Category, int64(callIndex),
		tc.ToolUseID, tc.InputJSON, tc.SkillName, int64(length),
		stored,
		tc.SubagentSessionID, tc.FilePath,
		timeValue(m.Timestamp), m.Model, true,
		version,
	}
}

func toolResultEventRow(m db.Message, callIndex int, ev db.ToolResultEvent, version uint64) []any {
	return []any{
		m.SessionID, int64(m.Ordinal), int64(callIndex), ev.ToolUseID, ev.AgentID,
		ev.SubagentSessionID, ev.Source, ev.Status, ev.Content, int64(ev.ContentLength),
		timeValue(ev.Timestamp), int64(ev.EventIndex),
		version,
	}
}

func imageTextRow(r db.ImageTextRow, version uint64) []any {
	return []any{
		r.SessionID, r.SourceKind, int64(r.MessageOrdinal), int64(r.CallIndex),
		int64(r.EventIndex), int64(r.ImageIndex), r.ImageHash, r.Processor,
		r.Provider, r.Model, r.Revision, r.Text,
		version,
	}
}

func planUsageRow(sessionID string, p *db.SessionPlanUsage, version uint64) ([]any, error) {
	values, err := db.SessionPlanUsageValues(p)
	if err != nil {
		return nil, fmt.Errorf("encoding plan usage for %s: %w", sessionID, err)
	}
	return slices.Concat([]any{sessionID}, values, []any{version}), nil
}

func sessionUsageTotalRow(sessionID string, t *db.SessionUsageTotal, version uint64) ([]any, error) {
	values, err := db.SessionUsageTotalValues(t)
	if err != nil {
		return nil, fmt.Errorf("encoding session total for %s: %w", sessionID, err)
	}
	return slices.Concat([]any{sessionID}, values, []any{version}), nil
}

func usageEventRow(ev db.UsageEvent, version uint64) []any {
	var cost *int64
	if ev.Cost != nil {
		c := ev.Cost.Microdollars
		cost = &c
	}
	return []any{
		ev.ID, ev.SessionID, nullIntPtr(ev.MessageOrdinal), ev.Source, ev.Model, ev.ProviderID,
		int64(ev.InputTokens), int64(ev.OutputTokens), int64(ev.CacheCreationInputTokens),
		int64(ev.CacheReadInputTokens), int64(ev.ReasoningTokens), cost,
		ev.CostStatus, ev.CostSource, timeValue(ev.OccurredAt), ev.DedupKey,
		version,
	}
}

func secretFindingRow(f db.SecretFinding, index int, version uint64) []any {
	return []any{
		f.SessionID, int64(index), f.RuleName, f.Confidence, f.LocationKind,
		int64(f.MessageOrdinal), nullIntPtr(f.CallIndex), nullIntPtr(f.EventIndex),
		int64(f.MatchStart), int64(f.MatchEnd), int64(f.MatchIndex),
		f.RedactedMatch, f.RulesVersion, nil,
		version,
	}
}

func pinnedMessageRow(p db.PinnedMessage, version uint64) []any {
	return []any{
		p.ID, p.SessionID, p.MessageID, int64(p.Ordinal), "", p.Note,
		timeValue(p.CreatedAt),
		version,
	}
}

func nullString(v *string) *string {
	if v == nil || *v == "" {
		return nil
	}
	return v
}

func nullInt64(v *int64) *int64 { return v }

func nullIntPtr(v *int) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

func nullTime(v *string) *time.Time {
	if v == nil {
		return nil
	}
	return timeValue(*v)
}

// timeValue parses an archive timestamp into UTC. Empty or unparseable
// values become NULL.
func timeValue(v string) *time.Time {
	t, ok := parseTimestamp(v)
	if !ok {
		return nil
	}
	return &t
}

func parseTimestamp(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.000Z",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04:05.999999",
	} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// syncMachineMetadata mirrors machine display labels and proven aliases
// into sync_metadata under the shared key prefixes.
func (s *Sync) syncMachineMetadata(ctx context.Context, version uint64) error {
	labels, err := s.local.GetMachineLabels(ctx)
	if err != nil {
		return fmt.Errorf("reading local machine labels: %w", err)
	}
	aliases, err := s.local.GetMachineAliases(ctx)
	if err != nil {
		return fmt.Errorf("reading local machine aliases: %w", err)
	}
	values := make(map[string]string, len(labels)+len(aliases))
	for machine, label := range labels {
		values[db.MachineLabelKeyPrefix+machine] = label
	}
	for machine, alias := range aliases {
		values[db.MachineAliasKeyPrefix+machine] = alias
	}
	return writeMetadataVersion(ctx, s.conn, values, version)
}
