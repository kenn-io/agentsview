package usagedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/usagefacts"
)

const (
	usageFillMaxAttempts          = 3
	UsageFillShardMinSessions     = 1024
	usageCursorCopyBatchSize      = 1_000
	usageFillNotificationDebounce = 100 * time.Millisecond
	// Readers use only relative order within a session. Separate ranges keep
	// appends to one fact kind from moving facts of another kind.
	usageActivityFactBase = 1 << 29
	usageEventFactBase    = 1 << 30
)

// Batch and queue limits. They are variables so tests can cross them with a
// few rows.
var (
	usageFillInstallBatchSize     = 256
	usageFillNotificationCapacity = 1024
	usageFactSpoolBatchSize       = 1_000
)

var errUsageCacheSourceChanged = errors.New("usage cache source archive changed")

const usageCoverageTimeout = 30 * time.Second

var usageCoverageInterval = 15 * time.Second

type usageCoverageWorkKey struct{}

// A coverage lease must outlive shared work even when its waiter times out.
func waitUsageCoverageWork(ctx context.Context, done <-chan struct{}) {
	coordinatorDone, ok := ctx.Value(usageCoverageWorkKey{}).(<-chan struct{})
	if !ok {
		return
	}
	select {
	case <-done:
	case <-coordinatorDone:
	}
}

type usageFillResult struct {
	InstallRevision int64
	Deleted         bool
	source          usageSourceVersion
}

type usageFillInstallExpectation struct {
	InstallRevision int64
	Exists          bool
}

type usageFillCall struct {
	done   chan struct{}
	result usageFillResult
	err    error
}

type usageCursorFillCall struct {
	done chan struct{}
	err  error
}

// usageFillObserver exposes lifecycle boundaries to deterministic tests. Its
// callbacks must never be used for production work.
type usageFillObserver struct {
	messageNormalized      func()
	beforeExtract          func([]usageSourceVersion)
	afterExtract           func([]usageSourceVersion)
	beforeInstall          func([]usageSourceVersion)
	afterNotificationBatch func()
	afterCoverage          func()
	afterMaintenance       func()
	beforeDeletionSweep    func()
}

type UsageFillCoordinator struct {
	Archive *Usage
	cache   *UsageCache
	Ctx     context.Context
	cancel  context.CancelFunc

	mu           sync.Mutex
	calls        map[string]*usageFillCall
	cursorCall   *usageCursorFillCall
	cursorTarget int64
	observer     usageFillObserver
	notify       chan usageFillNotification
	Overflow     map[string]bool
	done         chan struct{}
	coverageDone chan struct{}

	notificationDone func()
}

type usageFillNotification struct {
	sessionID string
	cursor    bool
}

func newUsageFillCoordinator(
	parent context.Context, archive *Usage, cache *UsageCache,
) *UsageFillCoordinator {
	ctx, cancel := context.WithCancel(parent)
	c := &UsageFillCoordinator{
		Archive: archive, cache: cache, Ctx: ctx, cancel: cancel,
		calls:        make(map[string]*usageFillCall),
		notify:       make(chan usageFillNotification, usageFillNotificationCapacity),
		done:         make(chan struct{}),
		coverageDone: make(chan struct{}),
	}
	go c.runNotifications()
	go c.runCoverage()
	return c
}

func (c *UsageFillCoordinator) Close() {
	c.cancel()
	<-c.done
	<-c.coverageDone
}

// Ensure makes the requested source versions and Cursor prefix available in
// the cache. Fill work uses the coordinator context, so cancelling a waiter
// detaches that waiter without cancelling shared progress.
func (c *UsageFillCoordinator) Ensure(
	ctx context.Context, versions []usageSourceVersion, cursorHighWater int64,
) (map[string]usageFillResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	results := make(map[string]usageFillResult, len(versions))
	waiting := make(map[string]*usageFillCall)
	owned := make([]usageSourceVersion, 0, len(versions))
	cachedSessions, err := readUsageCachedSessions(ctx, c.cache.DB, usageSourceVersionIDs(versions))
	if err != nil {
		return nil, err
	}
	for _, version := range versions {
		cached, ok := cachedSessions[version.SessionID]
		if ok && cached.source.Equal(version) {
			results[version.SessionID] = cached
			continue
		}

		c.mu.Lock()
		key := usageFillCallKey(version)
		call := c.calls[key]
		if call == nil {
			call = &usageFillCall{done: make(chan struct{})}
			c.calls[key] = call
			owned = append(owned, version)
		}
		waiting[version.SessionID] = call
		c.mu.Unlock()
	}
	if len(owned) > 0 {
		if !c.cache.startDetachedWork(func() { c.fillSessions(owned) }) {
			c.completeSessionCalls(owned, nil, fmt.Errorf(
				"%w before starting detached fill", errUsageCacheSourceChanged,
			))
		}
	}

	for id, call := range waiting {
		select {
		case <-ctx.Done():
			for _, pending := range waiting {
				waitUsageCoverageWork(ctx, pending.done)
			}
			return nil, ctx.Err()
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			results[id] = call.result
		}
	}
	// A fill installs the facts its own archive read transaction saw and
	// reports the exact source version they belong to. That version can be
	// newer than the one the caller asked for, which is a valid answer, so
	// there is no post-hoc comparison against the caller's snapshot here.
	if cursorHighWater > 0 {
		if err := c.ensureCursor(ctx, cursorHighWater); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func usageFillCallKey(version usageSourceVersion) string {
	return strings.Join([]string{
		version.SessionID, version.SyncMarker, version.TranscriptRevision,
		version.UsageEventFingerprint,
	}, "\x00")
}

func usageSourceVersionIDs(versions []usageSourceVersion) []string {
	ids := make([]string, len(versions))
	for i, version := range versions {
		ids[i] = version.SessionID
	}
	return ids
}

func readUsageCachedSessions(
	ctx context.Context, runner usageCacheStatementRunner, sessionIDs []string,
) (map[string]usageFillResult, error) {
	results := make(map[string]usageFillResult, len(sessionIDs))
	err := db.QueryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		rows, err := runner.QueryContext(ctx, `SELECT session_id,
			source_sync_marker, source_transcript_rev,
			usage_event_fingerprint, install_revision, source_usage_generation, source_message_ordinal
			FROM usage_cached_sessions WHERE session_id IN `+placeholders, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var result usageFillResult
			if err := rows.Scan(&result.source.SessionID,
				&result.source.SyncMarker, &result.source.TranscriptRevision,
				&result.source.UsageEventFingerprint, &result.InstallRevision,
				&result.source.UsageGeneration, &result.source.MessageOrdinal); err != nil {
				return err
			}
			results[result.source.SessionID] = result
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("reading cached usage sessions: %w", err)
	}
	return results, nil
}

func (c *UsageFillCoordinator) fillSessions(versions []usageSourceVersion) {
	results, err := c.fillSessionsDetached(c.Ctx, versions)
	c.completeSessionCalls(versions, results, err)
}

func (c *UsageFillCoordinator) completeSessionCalls(
	versions []usageSourceVersion, results map[string]usageFillResult, err error,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, version := range versions {
		key := usageFillCallKey(version)
		call := c.calls[key]
		if call == nil {
			continue
		}
		if results != nil {
			call.result = results[version.SessionID]
		}
		call.err = err
		delete(c.calls, key)
		close(call.done)
	}
}

func (c *UsageFillCoordinator) fillSessionsDetached(
	ctx context.Context,
	versions []usageSourceVersion,
) (map[string]usageFillResult, error) {
	results := make(map[string]usageFillResult, len(versions))
	if len(versions) == 0 {
		return results, nil
	}
	pending := slices.Clone(versions)
	for sourceAttempt := 1; sourceAttempt <= usageFillMaxAttempts; sourceAttempt++ {
		epoch, err := readUsageResetEpoch(ctx, c.cache.DB)
		if err != nil {
			return nil, err
		}
		expected, err := c.captureFillInstallExpectations(ctx, pending)
		if err != nil {
			return nil, err
		}
		if c.observer.beforeExtract != nil {
			c.observer.beforeExtract(slices.Clone(pending))
		}
		// One archive read transaction yields both the facts and the source
		// version they belong to, so the install never has to consult the
		// archive again. The cache expectation prevents an older concurrent
		// extraction from replacing facts installed after this attempt began.
		spool, extracted, err := c.ExtractSessions(ctx, pending, expected)
		if err != nil {
			return nil, err
		}
		if c.observer.afterExtract != nil {
			c.observer.afterExtract(slices.Clone(pending))
		}
		stable := make([]usageSourceVersion, 0, len(pending))
		var deleted []string
		for _, requested := range pending {
			if version, ok := extracted[requested.SessionID]; ok {
				stable = append(stable, version)
				continue
			}
			deleted = append(deleted, requested.SessionID)
		}
		if c.observer.beforeInstall != nil {
			c.observer.beforeInstall(slices.Clone(stable))
		}
		installed, lost, err := c.installSpool(
			ctx, spool, stable, deleted, expected, epoch)
		closeErr := spool.Close()
		if err != nil {
			return nil, errors.Join(err, closeErr)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		maps.Copy(results, installed)
		if len(lost) == 0 {
			return results, nil
		}
		lostSet := make(map[string]bool, len(lost))
		for _, sessionID := range lost {
			lostSet[sessionID] = true
		}
		next := make([]usageSourceVersion, 0, len(lost))
		for _, version := range pending {
			if lostSet[version.SessionID] {
				next = append(next, version)
			}
		}
		pending = next
	}
	return nil, fmt.Errorf(
		"%w: usage cache facts kept changing during fill",
		errUsageCacheSourceChanged)
}

func (c *UsageFillCoordinator) captureFillInstallExpectations(ctx context.Context,
	versions []usageSourceVersion,
) (map[string]usageFillInstallExpectation, error) {
	expected := make(map[string]usageFillInstallExpectation, len(versions))
	cachedSessions, err := readUsageCachedSessions(ctx, c.cache.DB, usageSourceVersionIDs(versions))
	if err != nil {
		return nil, err
	}
	for _, version := range versions {
		cached, ok := cachedSessions[version.SessionID]
		expected[version.SessionID] = usageFillInstallExpectation{
			InstallRevision: cached.InstallRevision,
			Exists:          ok,
		}
	}
	return expected, nil
}

// FillBackground performs cancellable, non-single-flight work for the daemon
// coverage pass. Foreground requests therefore never inherit the background
// owner's cancellation and can independently prioritize the sessions they
// need.
func (c *UsageFillCoordinator) FillBackground(
	ctx context.Context, versions []usageSourceVersion, cursorHighWater int64,
) (map[string]usageFillResult, error) {
	results := make(map[string]usageFillResult, len(versions))
	pending := make([]usageSourceVersion, 0, len(versions))
	cachedSessions, err := readUsageCachedSessions(ctx, c.cache.DB, usageSourceVersionIDs(versions))
	if err != nil {
		return nil, err
	}
	for _, version := range versions {
		cached, ok := cachedSessions[version.SessionID]
		if ok && cached.source.Equal(version) {
			results[version.SessionID] = cached
			continue
		}
		pending = append(pending, version)
	}
	installed, err := c.fillSessionsDetached(ctx, pending)
	if err != nil {
		return nil, err
	}
	maps.Copy(results, installed)
	if cursorHighWater > 0 {
		if err := c.copyCursorThrough(ctx, cursorHighWater); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func isUsageCacheBusy(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") ||
		strings.Contains(message, "database table is locked") ||
		strings.Contains(message, "sqlite_busy")
}

type usageFactSpool struct {
	db             *sql.DB
	path           string
	changeRevision int64
}

func newUsageFactSpool(ctx context.Context) (*usageFactSpool, error) {
	file, err := os.CreateTemp("", "agentsview-usage-facts-spool-*.db")
	if err != nil {
		return nil, fmt.Errorf("creating usage fact spool: %w", err)
	}
	path := file.Name()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("securing usage fact spool: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("closing usage fact spool: %w", err)
	}
	database, err := sql.Open("sqlite3", db.MakeDSN(path, false))
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	database.SetMaxOpenConns(1)
	if _, err := database.ExecContext(ctx, `
		PRAGMA journal_mode=MEMORY;
		PRAGMA synchronous=OFF;
		PRAGMA temp_store=MEMORY`); err != nil {
		_ = database.Close()
		_ = removeUsageCacheFiles(path)
		return nil, fmt.Errorf("configuring usage fact spool: %w", err)
	}
	if _, err := database.ExecContext(ctx, `
		CREATE TABLE facts (
			session_id TEXT NOT NULL, fact_index INTEGER NOT NULL,
			source TEXT NOT NULL, message_ordinal INTEGER,
			timestamp_ms INTEGER, timestamp_ns INTEGER, raw_timestamp TEXT NOT NULL,
			uses_session_start INTEGER NOT NULL, model TEXT NOT NULL,
			provider_id TEXT NOT NULL,
			input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL,
			reasoning_tokens INTEGER NOT NULL,
			cache_creation_tokens INTEGER NOT NULL,
			cache_creation_1h_tokens INTEGER NOT NULL,
			cache_read_tokens INTEGER NOT NULL,
			web_search_requests INTEGER NOT NULL,
			reported_cost_microdollars INTEGER, cost_source TEXT NOT NULL,
			cost_status TEXT NOT NULL,
			request_scoped INTEGER NOT NULL,
			claude_message_id TEXT NOT NULL, claude_request_id TEXT NOT NULL,
			source_uuid TEXT NOT NULL, usage_dedup_key TEXT NOT NULL,
			token_eligible INTEGER NOT NULL, activity_eligible INTEGER NOT NULL,
			ranking_output_tokens INTEGER,
			PRIMARY KEY(session_id, fact_index)
		) WITHOUT ROWID;
		CREATE TABLE sessions (
			session_id TEXT PRIMARY KEY,
			install_revision INTEGER,
			message_count INTEGER NOT NULL DEFAULT 0,
			activity_count INTEGER NOT NULL DEFAULT 0,
			event_count INTEGER NOT NULL DEFAULT 0
		) WITHOUT ROWID`); err != nil {
		_ = database.Close()
		_ = removeUsageCacheFiles(path)
		return nil, fmt.Errorf("initializing usage fact spool: %w", err)
	}
	return &usageFactSpool{db: database, path: path}, nil
}

func (s *usageFactSpool) Close() error {
	return errors.Join(s.db.Close(), removeUsageCacheFiles(s.path))
}

// ExtractSessions reads the requested sessions' usage facts and their source
// versions inside one archive read transaction. Equal cached facts are omitted
// from the spool only when the cache still matches the installation expectation.
// The complete snapshot's fact counts let installation remove obsolete tails.
// Sessions missing from the returned map were deleted as of the snapshot.
func (c *UsageFillCoordinator) ExtractSessions(
	ctx context.Context, versions []usageSourceVersion,
	expected map[string]usageFillInstallExpectation,
) (*usageFactSpool, map[string]usageSourceVersion, error) {
	if c.Archive.usageSource != nil {
		return c.extractExternalSessions(ctx, versions, expected)
	}
	release, err := c.Archive.AcquireBulkRead(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	spool, err := newUsageFactSpool(ctx)
	if err != nil {
		return nil, nil, err
	}
	fail := true
	defer func() {
		if fail {
			_ = spool.Close()
		}
	}()
	conn, err := c.Archive.Reader().Conn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("pinning archive usage fill connection: %w", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("starting archive usage fill snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var databaseID string
	if err := tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		db.ArchiveMetadataDatabaseIDKey,
	).Scan(&databaseID); err != nil {
		return nil, nil, err
	}
	if databaseID != c.cache.databaseID {
		return nil, nil, fmt.Errorf("%w during session fill", errUsageCacheSourceChanged)
	}
	if spool.changeRevision, err = db.ArchiveJournalRevision(ctx, tx, db.ArchiveMetadataUsageChangeRevisionKey, "usage change"); err != nil {
		return nil, nil, err
	}
	ids := usageSourceVersionIDs(versions)
	extracted, err := loadUsageSourceVersions(ctx, tx, ids)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`CREATE TEMP TABLE IF NOT EXISTS usage_fill_sessions(
			session_id TEXT PRIMARY KEY
		) WITHOUT ROWID;
		DELETE FROM usage_fill_sessions`,
	); err != nil {
		return nil, nil, fmt.Errorf("creating usage fill session set: %w", err)
	}
	insert, err := tx.PrepareContext(ctx,
		`INSERT INTO usage_fill_sessions(session_id) VALUES (?)`)
	if err != nil {
		return nil, nil, err
	}
	defer insert.Close()
	for _, id := range ids {
		if _, ok := extracted[id]; !ok {
			continue
		}
		if _, err := insert.ExecContext(ctx, id); err != nil {
			_ = insert.Close()
			return nil, nil, err
		}
	}
	if err := insert.Close(); err != nil {
		return nil, nil, err
	}

	// Pin one cache snapshot for cached sessions and append checks. This connection
	// writes only the disposable spool; WAL lets cache writers keep progressing.
	if _, err := spool.db.ExecContext(ctx,
		`ATTACH DATABASE ? AS comparison`, db.MakeDSN(c.cache.path, true),
	); err != nil {
		return nil, nil, fmt.Errorf("attaching usage fact comparison: %w", err)
	}
	spoolTx, err := spool.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = spoolTx.Rollback() }()
	insertSession, err := spoolTx.PrepareContext(ctx,
		`INSERT INTO sessions(session_id, install_revision) VALUES (?, ?)`)
	if err != nil {
		return nil, nil, err
	}
	defer insertSession.Close()
	for id := range extracted {
		var revision any
		if expectation := expected[id]; expectation.Exists {
			revision = expectation.InstallRevision
		}
		if _, err := insertSession.ExecContext(ctx, id, revision); err != nil {
			return nil, nil, err
		}
	}
	messageIndexes := make(map[string]int, len(versions))
	activityIndexes := make(map[string]int, len(versions))
	eventIndexes := make(map[string]int, len(versions))
	spoolWriter := usageFactSpoolWriter{ctx: ctx, tx: spoolTx, expected: expected}
	defer spoolWriter.Close()
	if err := c.extractUsageAppends(ctx, tx, spoolTx, extracted, expected, messageIndexes); err != nil {
		return nil, nil, err
	}
	if _, err := c.extractUsageMessageFacts(ctx, tx, &spoolWriter, messageIndexes, usageMessageExtraction{query: usageFillMessageFactsSQL}); err != nil {
		return nil, nil, err
	}
	if err := extractUsageActivityFacts(ctx, tx, &spoolWriter, activityIndexes); err != nil {
		return nil, nil, err
	}
	if err := extractUsageEventFacts(ctx, tx, &spoolWriter, eventIndexes); err != nil {
		return nil, nil, err
	}
	if err := spoolWriter.Flush(); err != nil {
		return nil, nil, err
	}
	updateCounts, err := spoolTx.PrepareContext(ctx,
		`UPDATE sessions SET message_count = ?, activity_count = ?, event_count = ? WHERE session_id = ?`)
	if err != nil {
		return nil, nil, err
	}
	defer updateCounts.Close()
	for id := range extracted {
		if _, err := updateCounts.ExecContext(ctx,
			messageIndexes[id], activityIndexes[id], eventIndexes[id], id,
		); err != nil {
			return nil, nil, err
		}
	}
	if err := spoolTx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("committing usage fact spool: %w", err)
	}
	if _, err := spool.db.ExecContext(ctx, `DETACH DATABASE comparison`); err != nil {
		return nil, nil, fmt.Errorf("detaching usage fact comparison: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("closing archive usage fill snapshot: %w", err)
	}
	fail = false
	return spool, extracted, nil
}

// extractUsageAppends retains a cached prefix only when the archive generation
// proves it unchanged and the new token facts sort after its tail.
func (c *UsageFillCoordinator) extractUsageAppends(
	ctx context.Context, archive, comparison *sql.Tx,
	versions map[string]usageSourceVersion, expected map[string]usageFillInstallExpectation,
	indexes map[string]int,
) error {
	cachedTail, err := comparison.PrepareContext(ctx, `SELECT cached.source_message_ordinal,
			COALESCE(tail.fact_index+1, 0), COALESCE(tail.raw_timestamp, '')
			FROM comparison.usage_cached_sessions cached
			LEFT JOIN comparison.usage_facts tail ON tail.cached_session_id=cached.id
			 AND tail.fact_index=(SELECT MAX(fact_index) FROM comparison.usage_facts WHERE cached_session_id=cached.id)
			WHERE cached.session_id=? AND cached.install_revision=? AND cached.source_usage_generation=?
			 AND cached.usage_event_fingerprint=''
			 AND (tail.fact_index IS NULL OR (tail.source='message' AND tail.token_eligible=1))`)
	if err != nil {
		return err
	}
	defer cachedTail.Close()
	for id, version := range versions {
		if !expected[id].Exists || version.UsageGeneration == "" || version.UsageEventFingerprint != "" {
			continue
		}
		var ordinal sql.NullInt64
		var count int
		var tail string
		err := cachedTail.QueryRowContext(ctx,
			id, expected[id].InstallRevision, version.UsageGeneration).Scan(&ordinal, &count, &tail)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := comparison.ExecContext(ctx, `SAVEPOINT usage_append`); err != nil {
			return err
		}
		deltaIndexes := map[string]int{id: count}
		eligible, err := func() (bool, error) {
			delta := usageFactSpoolWriter{ctx: ctx, tx: comparison}
			defer delta.Close()
			eligible, err := c.extractUsageMessageFacts(ctx, archive, &delta, deltaIndexes, usageMessageExtraction{
				query: usageFillAppendFactsSQL, args: []any{id, ordinal}, appendOnly: true, tail: tail,
			})
			if err != nil || !eligible {
				return eligible, err
			}
			return true, delta.Flush()
		}()
		if err != nil {
			return err
		}
		if eligible {
			indexes[id] = deltaIndexes[id]
			if _, err := archive.ExecContext(ctx, `DELETE FROM usage_fill_sessions WHERE session_id=?`, id); err != nil {
				return err
			}
		} else if _, err := comparison.ExecContext(ctx, `ROLLBACK TO usage_append`); err != nil {
			return err
		}
		if _, err := comparison.ExecContext(ctx, `RELEASE usage_append`); err != nil {
			return err
		}
	}
	return nil
}

type usageMessageRow struct {
	usagefacts.MessageInput
	claude bool
}

func (row usageMessageRow) fact() (usagefacts.Fact, bool) {
	// The daemon may serve a report before the archive repair reaches this session.
	if row.claude && row.ProviderID == "" && parser.IsClaudeFastUsage(gjson.Parse(row.TokenUsage)) {
		row.ProviderID = pricing.AnthropicFastProviderID
	}
	return usagefacts.FromMessage(row.MessageInput)
}

type usageMessageExtraction struct {
	query      string
	args       []any
	appendOnly bool
	tail       string
}

func (c *UsageFillCoordinator) extractUsageMessageFacts(
	ctx context.Context, archive *sql.Tx, spool *usageFactSpoolWriter,
	indexes map[string]int, extraction usageMessageExtraction,
) (bool, error) {
	rows, err := archive.QueryContext(ctx, extraction.query, extraction.args...)
	if err != nil {
		return false, fmt.Errorf("extracting token usage messages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sessionID string
		var input usageMessageRow
		if err := rows.Scan(
			&sessionID, &input.Ordinal, &input.Role, &input.Timestamp,
			&input.Model, &input.ProviderID, &input.TokenUsage, &input.ClaudeMessageID,
			&input.ClaudeRequestID, &input.SourceUUID, &input.claude,
		); err != nil {
			return false, err
		}
		if c.observer.messageNormalized != nil {
			c.observer.messageNormalized()
		}
		fact, ok := input.fact()
		if !ok {
			continue
		}
		if extraction.appendOnly && (input.Timestamp < extraction.tail || !fact.TokenEligible) {
			return false, nil
		}
		if err := spool.Add(sessionID, indexes[sessionID], fact); err != nil {
			return false, err
		}
		indexes[sessionID]++
	}
	return true, rows.Err()
}

func extractUsageActivityFacts(
	ctx context.Context, archive *sql.Tx, spool *usageFactSpoolWriter,
	indexes map[string]int,
) error {
	rows, err := archive.QueryContext(ctx, usageFillActivityFactsSQL)
	if err != nil {
		return fmt.Errorf("extracting relaxed activity messages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sessionID string
		var input usagefacts.MessageInput
		if err := rows.Scan(
			&sessionID, &input.Ordinal, &input.Role, &input.Timestamp,
			&input.Model, &input.ProviderID,
		); err != nil {
			return err
		}
		fact, ok := usagefacts.FromMessage(input)
		if ok {
			if err := spool.Add(sessionID, usageActivityFactBase+indexes[sessionID], fact); err != nil {
				return err
			}
			indexes[sessionID]++
		}
	}
	return rows.Err()
}

func extractUsageEventFacts(
	ctx context.Context, archive *sql.Tx, spool *usageFactSpoolWriter,
	indexes map[string]int,
) error {
	rows, err := archive.QueryContext(ctx, usageFillEventFactsSQL)
	if err != nil {
		return fmt.Errorf("extracting usage events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sessionID string
		var ordinal, cost sql.NullInt64
		var eventID int64
		var rawDedupKey string
		var input usagefacts.EventInput
		if err := rows.Scan(
			&eventID, &sessionID, &ordinal, &input.Source, &input.Model,
			&input.ProviderID,
			&input.InputTokens, &input.OutputTokens, &input.CacheCreationTokens,
			&input.CacheReadTokens, &input.ReasoningTokens, &cost,
			&input.CostSource, &input.CostStatus, &input.Timestamp, &rawDedupKey,
		); err != nil {
			return err
		}
		input.DedupKey = usagefacts.EventDedupKey(
			sessionID, input.Source, rawDedupKey, eventID,
		)
		if ordinal.Valid {
			value := int(ordinal.Int64)
			input.MessageOrdinal = &value
		}
		if cost.Valid {
			value := cost.Int64
			input.ReportedCostMicrodollars = &value
		}
		fact, ok := usagefacts.FromEvent(input)
		if ok {
			if err := spool.Add(sessionID, usageEventFactBase+indexes[sessionID], fact); err != nil {
				return err
			}
			indexes[sessionID]++
		}
	}
	return rows.Err()
}

type usageFactSpoolRow struct {
	sessionID string
	index     int
	fact      usagefacts.Fact
}

type usageFactSpoolWriter struct {
	ctx  context.Context
	tx   *sql.Tx
	rows [2][]usageFactSpoolRow

	expected  map[string]usageFillInstallExpectation
	fullBatch [2]*sql.Stmt
}

func (w *usageFactSpoolWriter) Close() {
	for _, stmt := range w.fullBatch {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
}

func (w *usageFactSpoolWriter) Add(
	sessionID string, index int, fact usagefacts.Fact,
) error {
	batch := 0
	if w.expected[sessionID].Exists {
		batch = 1
	}
	w.rows[batch] = append(w.rows[batch], usageFactSpoolRow{
		sessionID: sessionID, index: index, fact: fact,
	})
	if len(w.rows[batch]) < usageFactSpoolBatchSize {
		return nil
	}
	return w.flushBatch(batch)
}

func (w *usageFactSpoolWriter) Flush() error {
	for batch := range w.rows {
		if err := w.flushBatch(batch); err != nil {
			return err
		}
	}
	return nil
}

func (w *usageFactSpoolWriter) flushBatch(batch int) error {
	rows := w.rows[batch]
	if len(rows) == 0 {
		return nil
	}
	const columns = `
		session_id, fact_index, source, message_ordinal, timestamp_ms, timestamp_ns,
		raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
		reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
		cache_read_tokens, web_search_requests, reported_cost_microdollars,
		cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
		source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
	`
	prefix := `INSERT INTO facts(` + columns + `) VALUES `
	if batch == 1 {
		prefix = `WITH incoming(` + columns + `) AS (VALUES `
	}
	const placeholders = `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	var query strings.Builder
	query.Grow(len(prefix) + len(rows)*(len(placeholders)+1))
	query.WriteString(prefix)
	args := make([]any, 0, len(rows)*28)
	for rowIndex, row := range rows {
		if rowIndex > 0 {
			query.WriteByte(',')
		}
		query.WriteString(placeholders)
		fact := row.fact
		args = append(args,
			row.sessionID, row.index, fact.Source, fact.MessageOrdinal,
			fact.TimestampMillis, fact.TimestampNanos, fact.RawTimestamp,
			BoolInt(fact.UsesSessionStart),
			fact.Model, fact.InputTokens, fact.OutputTokens, fact.ReasoningTokens, fact.ProviderID,
			fact.CacheCreationTokens, fact.CacheCreation1hTokens,
			fact.CacheReadTokens, fact.WebSearchRequests,
			fact.ReportedCostMicrodollars, fact.CostSource, fact.CostStatus,
			BoolInt(fact.RequestScoped), fact.ClaudeMessageID,
			fact.ClaudeRequestID, fact.SourceUUID, fact.UsageDedupKey,
			BoolInt(fact.TokenEligible), BoolInt(fact.ActivityEligible), fact.RankingOutputTokens,
		)
	}
	if batch == 1 {
		// Never omit rows based on a different cache installation. The final
		// install fence rejects a race even if it occurred before this snapshot.
		query.WriteString(`) INSERT INTO facts(` + columns + `) SELECT * FROM incoming
			WHERE NOT EXISTS (
				SELECT 1 FROM comparison.usage_cached_sessions cached
				JOIN sessions expected ON expected.session_id = cached.session_id
				  AND expected.install_revision = cached.install_revision
				JOIN comparison.usage_facts prior ON prior.cached_session_id = cached.id
				  AND prior.fact_index = incoming.fact_index
				WHERE cached.session_id = incoming.session_id
				  AND (prior.source, prior.message_ordinal, prior.timestamp_ms,
					prior.timestamp_ns, prior.raw_timestamp, prior.uses_session_start,
					prior.model, prior.input_tokens, prior.output_tokens, prior.reasoning_tokens,
					prior.provider_id, prior.cache_creation_tokens, prior.cache_creation_1h_tokens,
					prior.cache_read_tokens, prior.web_search_requests, prior.reported_cost_microdollars,
					prior.cost_source, prior.cost_status, prior.request_scoped, prior.claude_message_id,
					prior.claude_request_id, prior.source_uuid, prior.usage_dedup_key,
					prior.token_eligible, prior.activity_eligible, prior.ranking_output_tokens) IS
					(incoming.source, incoming.message_ordinal, incoming.timestamp_ms,
					incoming.timestamp_ns, incoming.raw_timestamp, incoming.uses_session_start,
					incoming.model, incoming.input_tokens, incoming.output_tokens, incoming.reasoning_tokens,
					incoming.provider_id, incoming.cache_creation_tokens, incoming.cache_creation_1h_tokens,
					incoming.cache_read_tokens, incoming.web_search_requests, incoming.reported_cost_microdollars,
					incoming.cost_source, incoming.cost_status, incoming.request_scoped, incoming.claude_message_id,
					incoming.claude_request_id, incoming.source_uuid, incoming.usage_dedup_key,
					incoming.token_eligible, incoming.activity_eligible, incoming.ranking_output_tokens)
			)`)
	}
	var err error
	if len(rows) == usageFactSpoolBatchSize {
		// Preparing the large VALUES expression is costly. Reuse it within
		// this extraction.
		if w.fullBatch[batch] == nil {
			w.fullBatch[batch], err = w.tx.PrepareContext(w.ctx, query.String()) //nolint:kennlint // sqlclosecheck: Close closes the cached statements.
		}
		if err == nil {
			_, err = w.fullBatch[batch].ExecContext(w.ctx, args...)
		}
	} else {
		_, err = w.tx.ExecContext(w.ctx, query.String(), args...)
	}
	if err != nil {
		return fmt.Errorf("spooling %d usage facts: %w", len(rows), err)
	}
	w.rows[batch] = rows[:0]
	return nil
}

func BoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

const usageFillMessageColumnsSQL = `
	SELECT m.session_id, m.ordinal, m.role, COALESCE(m.timestamp, ''),
	       m.model, m.provider_id, m.token_usage, m.claude_message_id,
	       m.claude_request_id, m.source_uuid, s.agent IN ` + db.ClaudeFastAgentsSQL

const usageFillAppendFactsSQL = usageFillMessageColumnsSQL + `
	FROM sessions s CROSS JOIN messages m INDEXED BY idx_messages_session_ordinal ON m.session_id=s.id
	WHERE s.id=? AND m.ordinal>COALESCE(?, -1)
	ORDER BY m.timestamp, m.ordinal`

const usageFillMessageFactsSQL = usageFillMessageColumnsSQL + `
	FROM usage_fill_sessions f
	CROSS JOIN sessions s ON s.id = f.session_id
	CROSS JOIN messages m INDEXED BY idx_messages_usage_session_covering
	  ON m.session_id = f.session_id
	WHERE m.token_usage != '' AND m.model != '' AND m.model != '<synthetic>'
	ORDER BY f.session_id, m.timestamp, m.ordinal`

const usageFillActivityFactsSQL = `
	SELECT m.session_id, m.ordinal, m.role, COALESCE(m.timestamp, ''), m.model, m.provider_id
	FROM usage_fill_sessions f
	CROSS JOIN messages m INDEXED BY idx_messages_session_role
	  ON m.session_id = f.session_id
	WHERE m.role = 'assistant' AND m.model != '<synthetic>'
	  AND NOT (m.token_usage != '' AND m.model != '')
	ORDER BY m.session_id, m.ordinal`

const usageFillEventFactsSQL = `
	SELECT e.id, e.session_id, e.message_ordinal, e.source, e.model, e.provider_id,
	       e.input_tokens, e.output_tokens, e.cache_creation_input_tokens,
	       e.cache_read_input_tokens, e.reasoning_tokens,
	       e.cost_microdollars, e.cost_source, e.cost_status, COALESCE(e.occurred_at, ''),
	       e.dedup_key
	FROM usage_fill_sessions f
	CROSS JOIN usage_events e INDEXED BY idx_usage_events_session
	  ON e.session_id = f.session_id
	WHERE e.model != ''
	ORDER BY e.session_id, COALESCE(e.occurred_at, ''), e.id`

func (c *UsageFillCoordinator) installSpool(
	ctx context.Context, spool *usageFactSpool,
	stable []usageSourceVersion, deleted []string,
	expected map[string]usageFillInstallExpectation, epoch int64,
) (map[string]usageFillResult, []string, error) {
	installed := make(map[string]usageFillResult, len(stable))
	if len(stable) == 0 && len(deleted) == 0 {
		return installed, nil, nil
	}
	var lost []string
	// The loop body runs at least once so a batch that only removes deleted
	// sessions still commits.
	for start := 0; start == 0 || start < len(stable); start += usageFillInstallBatchSize {
		end := min(start+usageFillInstallBatchSize, len(stable))
		// Deletions belong to the first transaction only.
		batchDeleted := deleted
		if start > 0 {
			batchDeleted = nil
		}
		var batchInstalled map[string]usageFillResult
		var batchLost []string
		var err error
		for installAttempt := 1; installAttempt <= usageFillMaxAttempts; installAttempt++ {
			batchInstalled, batchLost, err = c.installSpoolBatch(
				ctx, spool, stable[start:end], batchDeleted, expected, epoch,
			)
			if err == nil || !isUsageCacheBusy(err) || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(installed, batchInstalled)
		lost = append(lost, batchLost...)
		if end < len(stable) {
			c.maintainBetweenInstallBatches(ctx)
		}
	}
	return installed, lost, nil
}

func (c *UsageFillCoordinator) installSpoolBatch(
	ctx context.Context, spool *usageFactSpool, stable []usageSourceVersion,
	deleted []string, expected map[string]usageFillInstallExpectation, epoch int64,
) (map[string]usageFillResult, []string, error) {
	conn, err := c.cache.writeDB().Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx,
		`ATTACH DATABASE ? AS usage_fill_spool`, spool.path,
	); err != nil {
		return nil, nil, fmt.Errorf("attaching usage fact spool: %w", err)
	}
	defer func() {
		// Detach even after cancellation so the pooled connection is clean.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx),
			`DETACH DATABASE usage_fill_spool`)
	}()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return nil, nil, fmt.Errorf("locking usage cache for fill: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// Roll back even after cancellation so the pooled connection is clean.
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	if err := verifyUsageResetEpoch(ctx, conn, epoch); err != nil {
		return nil, nil, err
	}

	sessionIDs := append(usageSourceVersionIDs(stable), deleted...)
	cachedSessions, err := readUsageCachedSessions(ctx, conn, sessionIDs)
	if err != nil {
		return nil, nil, err
	}
	eligibleStable := make([]usageSourceVersion, 0, len(stable))
	eligibleDeleted := make([]string, 0, len(deleted))
	var lost []string
	for _, version := range stable {
		cached, exists := cachedSessions[version.SessionID]
		if fillInstallExpectationMatches(cached, exists, expected[version.SessionID]) {
			eligibleStable = append(eligibleStable, version)
		} else {
			lost = append(lost, version.SessionID)
		}
	}
	for _, sessionID := range deleted {
		cached, exists := cachedSessions[sessionID]
		if fillInstallExpectationMatches(cached, exists, expected[sessionID]) {
			eligibleDeleted = append(eligibleDeleted, sessionID)
		} else {
			lost = append(lost, sessionID)
		}
	}
	results := make(map[string]usageFillResult,
		len(eligibleStable)+len(eligibleDeleted))
	for _, sessionID := range eligibleDeleted {
		results[sessionID] = usageFillResult{Deleted: true}
	}
	affected := append([]string(nil), eligibleDeleted...)
	for _, version := range eligibleStable {
		affected = append(affected, version.SessionID)
	}
	oldIdentities, err := usageFactIdentitiesForSessions(ctx, conn, affected)
	if err != nil {
		return nil, nil, err
	}
	if err := deleteUsageCachedSessions(ctx, conn, eligibleDeleted, spool.changeRevision); err != nil {
		return nil, nil, err
	}
	if len(eligibleDeleted)+len(eligibleStable) > 0 {
		if err := recordUsageSourceMutation(ctx, conn, spool.changeRevision); err != nil {
			return nil, nil, err
		}
	}
	stableResults, err := installSpoolSessions(ctx, conn, eligibleStable)
	if err != nil {
		return nil, nil, err
	}
	maps.Copy(results, stableResults)
	sharers, err := c.invalidateChangedIdentitySharers(
		ctx, conn, oldIdentities, eligibleStable, affected,
	)
	if err != nil {
		return nil, nil, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, nil, fmt.Errorf("committing usage cache fill: %w", err)
	}
	committed = true
	c.requeueSessions(sharers)
	return results, lost, nil
}

func fillInstallExpectationMatches(
	cached usageFillResult, exists bool,
	expected usageFillInstallExpectation,
) bool {
	if !exists {
		return !expected.Exists
	}
	return expected.Exists && cached.InstallRevision == expected.InstallRevision
}

// invalidateChangedIdentitySharers compares the dedup identities a fill
// replaced with the ones it installed and invalidates the timezone rollups of
// every other session sharing a changed identity, so their groups reclassify
// against the new membership.
func (c *UsageFillCoordinator) invalidateChangedIdentitySharers(
	ctx context.Context, conn *sql.Conn, oldIdentities usageDedupIdentitySet,
	stable []usageSourceVersion, affected []string,
) ([]string, error) {
	if len(affected) == 0 {
		return nil, nil
	}
	// A cold cache has no rollup installs to invalidate. The caller holds the
	// cache write lock, and every later install rechecks dedup identities under
	// that lock, so skipping the identity diff here cannot leave one stale.
	var hasInstalls bool
	if err := conn.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM usage_rollup_installs)`).Scan(&hasInstalls); err != nil {
		return nil, fmt.Errorf("checking usage rollup installs: %w", err)
	}
	if !hasInstalls {
		return nil, nil
	}
	stableIDs := make([]string, 0, len(stable))
	for _, version := range stable {
		stableIDs = append(stableIDs, version.SessionID)
	}
	newIdentities, err := usageFactIdentitiesForSessions(ctx, conn, stableIDs)
	if err != nil {
		return nil, err
	}
	changed := newUsageDedupIdentitySet()
	changed.mergeDifferences(oldIdentities, newIdentities)
	excluded := make(map[string]bool, len(affected))
	for _, sessionID := range affected {
		excluded[sessionID] = true
	}
	return invalidateUsageDedupSharers(ctx, conn, changed, excluded)
}

// RecheckSourceVersions resolves the archive's current source versions for the
// given sessions. It backs the mutation-notification path, which has to decide
// which sessions to refill or delete; fills and rollup builds read their own
// consistent snapshot instead and never call it.
func (c *UsageFillCoordinator) RecheckSourceVersions(
	ctx context.Context, observed []usageSourceVersion,
) (map[string]usageSourceVersion, int64, error) {
	release, err := c.Archive.AcquireBulkRead(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	conn, err := c.Archive.Reader().Conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	var priorBusyTimeout int
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(
		&priorBusyTimeout); err != nil {
		return nil, 0, err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		return nil, 0, err
	}
	defer func() {
		// Restore the pragma even after cancellation; the connection returns to the pool.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx),
			`PRAGMA busy_timeout=`+strconv.Itoa(priorBusyTimeout))
	}()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var databaseID string
	if err := tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		db.ArchiveMetadataDatabaseIDKey,
	).Scan(&databaseID); err != nil {
		return nil, 0, err
	}
	if databaseID != c.cache.databaseID {
		return nil, 0, fmt.Errorf("%w during session fill", errUsageCacheSourceChanged)
	}
	ids := make([]string, 0, len(observed))
	for _, version := range observed {
		ids = append(ids, version.SessionID)
	}
	current, err := loadUsageSourceVersions(ctx, tx, ids)
	if err != nil {
		return nil, 0, err
	}
	revision, err := db.ArchiveJournalRevision(ctx, tx, db.ArchiveMetadataUsageChangeRevisionKey, "usage change")
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return current, revision, nil
}

// loadUsageSourceVersions reads the current source version of each requested
// session inside the caller's archive read transaction. Sessions absent from
// the result are deleted as of that transaction's snapshot.
func loadUsageSourceVersions(
	ctx context.Context, tx *sql.Tx, ids []string,
) (map[string]usageSourceVersion, error) {
	current := make(map[string]usageSourceVersion, len(ids))
	if err := db.QueryChunked(ids, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		rows, queryErr := tx.QueryContext(ctx, `
			SELECT id, COALESCE(sync_marker, ''),
			       transcript_revision, COALESCE(usage_generation, ''),
			       (SELECT MAX(ordinal) FROM messages WHERE session_id=sessions.id)
			FROM sessions WHERE deleted_at IS NULL AND id IN `+placeholders,
			args...)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		for rows.Next() {
			var version usageSourceVersion
			if scanErr := rows.Scan(&version.SessionID, &version.SyncMarker,
				&version.TranscriptRevision, &version.UsageGeneration, &version.MessageOrdinal); scanErr != nil {
				return scanErr
			}
			current[version.SessionID] = version
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	foundIDs := make([]string, 0, len(current))
	for _, id := range ids {
		if _, ok := current[id]; ok {
			foundIDs = append(foundIDs, id)
		}
	}
	fingerprints, err := db.UsageEventFingerprintsWithQuerier(ctx, tx, foundIDs, nil, false)
	if err != nil {
		return nil, err
	}
	for id, version := range current {
		version.UsageEventFingerprint = fingerprints[id]
		current[id] = version
	}
	return current, nil
}

const (
	// usageInstallPruneFactsSQL removes obsolete fact tails for the installed
	// sessions. CROSS JOIN pins usage_install_sessions outermost so SQLite does
	// not scan an analyzed usage_cached_sessions table and probe the unanalyzed
	// temp table for every cached session.
	usageInstallPruneFactsSQL = `
		DELETE FROM usage_facts WHERE cached_session_id IN (
			SELECT cached.id
			FROM usage_install_sessions install
			CROSS JOIN usage_cached_sessions cached
			  ON cached.session_id = install.session_id
		) AND EXISTS (
			SELECT 1
			FROM usage_cached_sessions cached
			CROSS JOIN usage_fill_spool.sessions complete
			  ON complete.session_id = cached.session_id
			WHERE cached.id = usage_facts.cached_session_id
			  AND NOT (
			    usage_facts.fact_index < complete.message_count
			    OR usage_facts.fact_index - ? >= 0 AND usage_facts.fact_index - ? < complete.activity_count
			    OR usage_facts.fact_index - ? >= 0 AND usage_facts.fact_index - ? < complete.event_count
			  )
		)`

	// usageInstallUpsertFactsSQL upserts spooled facts for the installed
	// sessions. Driving from usage_install_sessions with CROSS JOIN probes
	// usage_cached_sessions once per installed session and reads only those
	// sessions' facts via usage_fill_spool.facts's primary key.
	// Extraction assigns indexes per fact kind to the complete snapshot, but
	// spools only changed/new facts. Retain equal facts and their identity
	// indexes. IS NOT compares nullable fields without treating NULL as a change.
	usageInstallUpsertFactsSQL = `INSERT INTO usage_facts(
		cached_session_id, fact_index, source, message_ordinal, timestamp_ms,
		timestamp_ns, raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
		reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
		cache_read_tokens, web_search_requests, reported_cost_microdollars,
		cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
		source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
	)
	SELECT cached.id, facts.fact_index, facts.source, facts.message_ordinal,
	       facts.timestamp_ms, facts.timestamp_ns,
	       raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
	       reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
	       cache_read_tokens, web_search_requests, reported_cost_microdollars,
	       cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
	       source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
	FROM usage_install_sessions install
	CROSS JOIN usage_cached_sessions cached
	  ON cached.session_id = install.session_id
	CROSS JOIN usage_fill_spool.facts facts
	  ON facts.session_id = install.session_id
	ORDER BY cached.id, facts.fact_index
	ON CONFLICT(cached_session_id, fact_index) DO UPDATE SET
		(source, message_ordinal, timestamp_ms, timestamp_ns, raw_timestamp,
		 uses_session_start, model, input_tokens, output_tokens, reasoning_tokens,
		 provider_id, cache_creation_tokens, cache_creation_1h_tokens,
		 cache_read_tokens, web_search_requests, reported_cost_microdollars,
		 cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
		 source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens) =
		(excluded.source, excluded.message_ordinal, excluded.timestamp_ms,
		 excluded.timestamp_ns, excluded.raw_timestamp, excluded.uses_session_start,
		 excluded.model, excluded.input_tokens, excluded.output_tokens,
		 excluded.reasoning_tokens, excluded.provider_id, excluded.cache_creation_tokens,
		 excluded.cache_creation_1h_tokens, excluded.cache_read_tokens,
		 excluded.web_search_requests, excluded.reported_cost_microdollars,
		 excluded.cost_source, excluded.cost_status, excluded.request_scoped, excluded.claude_message_id,
		 excluded.claude_request_id, excluded.source_uuid, excluded.usage_dedup_key,
		 excluded.token_eligible, excluded.activity_eligible, excluded.ranking_output_tokens)
	WHERE (usage_facts.source, usage_facts.message_ordinal, usage_facts.timestamp_ms,
		 usage_facts.timestamp_ns, usage_facts.raw_timestamp, usage_facts.uses_session_start,
		 usage_facts.model, usage_facts.input_tokens, usage_facts.output_tokens,
		 usage_facts.reasoning_tokens, usage_facts.provider_id, usage_facts.cache_creation_tokens,
		 usage_facts.cache_creation_1h_tokens, usage_facts.cache_read_tokens,
		 usage_facts.web_search_requests, usage_facts.reported_cost_microdollars,
		 usage_facts.cost_source, usage_facts.cost_status, usage_facts.request_scoped, usage_facts.claude_message_id,
		 usage_facts.claude_request_id, usage_facts.source_uuid, usage_facts.usage_dedup_key,
		 usage_facts.token_eligible, usage_facts.activity_eligible, usage_facts.ranking_output_tokens) IS NOT
		(excluded.source, excluded.message_ordinal, excluded.timestamp_ms,
		 excluded.timestamp_ns, excluded.raw_timestamp, excluded.uses_session_start,
		 excluded.model, excluded.input_tokens, excluded.output_tokens,
		 excluded.reasoning_tokens, excluded.provider_id, excluded.cache_creation_tokens,
		 excluded.cache_creation_1h_tokens, excluded.cache_read_tokens,
		 excluded.web_search_requests, excluded.reported_cost_microdollars,
		 excluded.cost_source, excluded.cost_status, excluded.request_scoped, excluded.claude_message_id,
		 excluded.claude_request_id, excluded.source_uuid, excluded.usage_dedup_key,
		 excluded.token_eligible, excluded.activity_eligible, excluded.ranking_output_tokens)`
)

func installSpoolSessions(
	ctx context.Context, cacheConn *sql.Conn, versions []usageSourceVersion,
) (map[string]usageFillResult, error) {
	results := make(map[string]usageFillResult, len(versions))
	if len(versions) == 0 {
		return results, nil
	}
	var revisionText string
	if err := cacheConn.QueryRowContext(ctx,
		`SELECT value FROM usage_cache_metadata WHERE key = ?`,
		usageCacheMetadataNextInstallRevision,
	).Scan(&revisionText); err != nil {
		return nil, err
	}
	revision, err := strconv.ParseInt(revisionText, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("parsing usage install revision: %w", err)
	}
	// Keep usage_install_sessions as a rowid table so session_id primary-key
	// scans and lookups use a compact covering index instead of traversing
	// large usage_event_fingerprint payloads stored in a WITHOUT ROWID B-tree.
	if _, err := cacheConn.ExecContext(ctx, `
		CREATE TEMP TABLE IF NOT EXISTS usage_install_sessions(
			session_id TEXT PRIMARY KEY, source_sync_marker TEXT NOT NULL,
			source_transcript_rev TEXT NOT NULL,
			source_usage_generation TEXT NOT NULL, source_message_ordinal INTEGER,
			usage_event_fingerprint TEXT NOT NULL,
			install_revision INTEGER NOT NULL
		);
		DELETE FROM usage_install_sessions`); err != nil {
		return nil, err
	}
	var statement strings.Builder
	statement.WriteString(`INSERT INTO usage_install_sessions(
		session_id, source_sync_marker, source_transcript_rev,
		usage_event_fingerprint, install_revision, source_usage_generation, source_message_ordinal) VALUES `)
	args := make([]any, 0, len(versions)*7)
	for i, version := range versions {
		if i > 0 {
			statement.WriteByte(',')
		}
		statement.WriteString(`(?, ?, ?, ?, ?, ?, ?)`)
		installRevision := revision + int64(i)
		args = append(args, version.SessionID, version.SyncMarker,
			version.TranscriptRevision, version.UsageEventFingerprint,
			installRevision, version.UsageGeneration, version.MessageOrdinal)
		results[version.SessionID] = usageFillResult{
			InstallRevision: installRevision, source: version,
		}
	}
	if _, err := cacheConn.ExecContext(ctx, statement.String(), args...); err != nil {
		return nil, err
	}
	var incomplete int
	if err := cacheConn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM usage_install_sessions install
		LEFT JOIN usage_fill_spool.sessions complete
		  ON complete.session_id = install.session_id
		WHERE complete.session_id IS NULL`,
	).Scan(&incomplete); err != nil {
		return nil, err
	}
	if incomplete != 0 {
		return nil, errors.New("usage fact spool is missing complete session counts")
	}
	if _, err := cacheConn.ExecContext(ctx, `
		INSERT INTO usage_cached_sessions(
			session_id, source_sync_marker, source_transcript_rev,
			usage_event_fingerprint, install_revision, source_usage_generation, source_message_ordinal
		)
		SELECT session_id, source_sync_marker, source_transcript_rev,
		       usage_event_fingerprint, install_revision, source_usage_generation, source_message_ordinal
		FROM usage_install_sessions WHERE 1
		ON CONFLICT(session_id) DO UPDATE SET
			source_usage_generation=excluded.source_usage_generation,
			source_message_ordinal=excluded.source_message_ordinal,
			source_sync_marker=excluded.source_sync_marker,
			source_transcript_rev=excluded.source_transcript_rev,
			usage_event_fingerprint=excluded.usage_event_fingerprint,
			install_revision=excluded.install_revision`); err != nil {
		return nil, err
	}
	if _, err := cacheConn.ExecContext(
		ctx, usageInstallPruneFactsSQL,
		usageActivityFactBase, usageActivityFactBase, usageEventFactBase, usageEventFactBase,
	); err != nil {
		return nil, err
	}
	if _, err := cacheConn.ExecContext(ctx, usageInstallUpsertFactsSQL); err != nil {
		return nil, err
	}
	if _, err := cacheConn.ExecContext(ctx, `
		UPDATE usage_cache_metadata SET value = ? WHERE key = ?`,
		strconv.FormatInt(revision+int64(len(versions)), 10),
		usageCacheMetadataNextInstallRevision,
	); err != nil {
		return nil, err
	}
	return results, nil
}

func (c *UsageFillCoordinator) ensureCursor(ctx context.Context, target int64) error {
	for {
		current, err := c.cursorHighWater(ctx)
		if err != nil || current >= target {
			return err
		}
		if usageWorkDeferred(ctx) {
			return ErrUsageCacheWarming
		}
		c.mu.Lock()
		if target > c.cursorTarget {
			c.cursorTarget = target
		}
		call := c.cursorCall
		if call == nil {
			call = &usageCursorFillCall{done: make(chan struct{})}
			c.cursorCall = call
			if !c.cache.startDetachedWork(c.fillCursor) {
				c.cursorCall = nil
				c.cursorTarget = 0
				call.err = fmt.Errorf(
					"%w before starting detached Cursor fill",
					errUsageCacheSourceChanged,
				)
				close(call.done)
			}
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-call.done:
			if call.err != nil {
				return call.err
			}
		}
	}
}

func (c *UsageFillCoordinator) cursorHighWater(ctx context.Context) (int64, error) {
	var text string
	if err := c.cache.DB.QueryRowContext(ctx,
		`SELECT value FROM usage_cache_metadata WHERE key = ?`,
		usageCacheMetadataCursorHighWaterMark,
	).Scan(&text); err != nil {
		return 0, err
	}
	return strconv.ParseInt(text, 10, 64)
}

func (c *UsageFillCoordinator) fillCursor() {
	var err error
	for err == nil {
		c.mu.Lock()
		target := c.cursorTarget
		c.mu.Unlock()
		err = c.copyCursorThrough(c.Ctx, target)
		c.mu.Lock()
		if err != nil || c.cursorTarget == target {
			call := c.cursorCall
			c.cursorCall = nil
			c.cursorTarget = 0
			call.err = err
			close(call.done)
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
	}
}

type usageCursorInstall struct {
	id, charged int64
	agent       string
	timestamp   string
	model       string
	dedup       string
	headless    int
	fact        usagefacts.Fact
}

func (c *UsageFillCoordinator) copyCursorThrough(ctx context.Context, target int64) error {
	if c.Archive.usageSource != nil {
		return c.replaceExternalAccounts(ctx, target)
	}
	from, err := c.cursorHighWater(ctx)
	if err != nil || from >= target {
		return err
	}
	for from < target {
		installs, complete, err := c.ReadCursorBatch(ctx, from, target)
		if err != nil {
			return err
		}
		committedThrough := from
		if len(installs) > 0 {
			committedThrough = installs[len(installs)-1].id
		}
		if complete {
			committedThrough = target
		}
		if err := c.installCursorBatch(ctx, installs, committedThrough); err != nil {
			return err
		}
		from = committedThrough
	}
	return nil
}

func (c *UsageFillCoordinator) ReadCursorBatch(
	ctx context.Context, from, target int64,
) ([]usageCursorInstall, bool, error) {
	release, err := c.Archive.AcquireBulkRead(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	archiveTx, err := c.Archive.Reader().BeginTx(
		ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, fmt.Errorf("starting Cursor usage snapshot: %w", err)
	}
	defer func() { _ = archiveTx.Rollback() }()
	var databaseID string
	if err := archiveTx.QueryRowContext(ctx, `
		SELECT value FROM archive_metadata WHERE key = ?`,
		db.ArchiveMetadataDatabaseIDKey,
	).Scan(&databaseID); err != nil {
		return nil, false, fmt.Errorf("reading Cursor source database ID: %w", err)
	}
	if databaseID != c.cache.databaseID {
		return nil, false,
			fmt.Errorf("%w while copying Cursor usage", errUsageCacheSourceChanged)
	}
	rows, err := archiveTx.QueryContext(ctx, `
		SELECT COALESCE(cache_source_id, id), agent, occurred_at, model, input_tokens, output_tokens,
		       cache_write_tokens, cache_read_tokens, charged_microdollars,
		       is_headless, dedup_key
		FROM cursor_usage_events WHERE COALESCE(cache_source_id, id) > ? AND COALESCE(cache_source_id, id) <= ?
		ORDER BY COALESCE(cache_source_id, id) LIMIT ?`, from, target, usageCursorCopyBatchSize)
	if err != nil {
		return nil, false, fmt.Errorf("extracting Cursor usage facts: %w", err)
	}
	defer rows.Close()
	installs := make([]usageCursorInstall, 0, usageCursorCopyBatchSize)
	for rows.Next() {
		var install usageCursorInstall
		var input, output, cacheWrite, cacheRead int64
		if err := rows.Scan(
			&install.id, &install.agent, &install.timestamp, &install.model,
			&input, &output, &cacheWrite, &cacheRead, &install.charged,
			&install.headless, &install.dedup,
		); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		if install.model == "" {
			install.model = "<unknown>"
		}
		install.fact, _ = usagefacts.FromEvent(usagefacts.EventInput{
			AccountBilling: true,
			Source:         install.agent, Timestamp: install.timestamp, Model: install.model,
			InputTokens: input, OutputTokens: output,
			CacheCreationTokens: cacheWrite, CacheReadTokens: cacheRead,
		})
		installs = append(installs, install)
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if err := archiveTx.Commit(); err != nil {
		return nil, false, fmt.Errorf("closing Cursor usage snapshot: %w", err)
	}
	return installs, len(installs) < usageCursorCopyBatchSize, nil
}

func (c *UsageFillCoordinator) installCursorBatch(
	ctx context.Context, installs []usageCursorInstall, committedThrough int64,
) error {
	tx, err := c.cache.writeDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	arrived := newUsageDedupIdentitySet()
	for _, install := range installs {
		arrived.add("", "", "", install.dedup)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO cursor_usage_facts(
			source_id, agent, timestamp_ms, raw_timestamp, model,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			charged_microdollars, is_headless, dedup_key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			install.id, install.agent, install.fact.TimestampMillis,
			install.timestamp, install.model,
			install.fact.InputTokens, install.fact.OutputTokens,
			install.fact.CacheCreationTokens, install.fact.CacheReadTokens,
			install.charged, install.headless, install.dedup,
		); err != nil {
			return err
		}
	}
	// A session usage key equal to a newly arrived Cursor key must fall back
	// to the exception tier, so its finalized rollups are invalidated here.
	sharers, err := invalidateUsageDedupSharers(ctx, tx, arrived, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE usage_cache_metadata
		SET value = MAX(CAST(value AS INTEGER), ?)
		WHERE key = ?`, committedThrough, usageCacheMetadataCursorHighWaterMark,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.requeueSessions(sharers)
	return nil
}

func (m *UsageCacheManager) NotifySessions(sessionIDs []string) {
	m.mu.Lock()
	coordinators := make([]*UsageFillCoordinator, 0, len(m.Generations))
	for _, cache := range m.Generations {
		if cache.Fill != nil {
			coordinators = append(coordinators, cache.Fill)
		}
	}
	m.mu.Unlock()
	for _, coordinator := range coordinators {
		coordinator.enqueueSessions(sessionIDs)
	}
}

func (c *UsageFillCoordinator) enqueueSessions(ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		if id == "" || !c.beginNotificationWork() {
			continue
		}
		select {
		case c.notify <- usageFillNotification{sessionID: id}:
		default:
			if len(c.Overflow) >= usageFillNotificationCapacity {
				continue
			}
			if c.Overflow == nil {
				c.Overflow = make(map[string]bool)
			}
			c.Overflow[id] = true
		}
	}
}

// Called with c.mu held so enqueue and drain cannot split a work lease.
func (c *UsageFillCoordinator) beginNotificationWork() bool {
	if c.Ctx.Err() != nil {
		return false
	}
	if c.notificationDone != nil {
		return true
	}
	c.Archive.usageBackfillMu.Lock()
	begin := c.Archive.usageNotifyWork
	c.Archive.usageBackfillMu.Unlock()
	if begin == nil {
		return true
	}
	done, ok := begin()
	if ok {
		c.notificationDone = done
	}
	return ok
}

func (m *UsageCacheManager) NotifyCursorUsage() {
	m.mu.Lock()
	coordinators := make([]*UsageFillCoordinator, 0, len(m.Generations))
	for _, cache := range m.Generations {
		if cache.Fill != nil {
			coordinators = append(coordinators, cache.Fill)
		}
	}
	m.mu.Unlock()
	for _, coordinator := range coordinators {
		coordinator.mu.Lock()
		if !coordinator.beginNotificationWork() {
			coordinator.mu.Unlock()
			continue
		}
		select {
		case coordinator.notify <- usageFillNotification{cursor: true}:
		default:
		}
		coordinator.mu.Unlock()
	}
}

func (store *Usage) notifyCursorUsage() {
	if store.UsageCache != nil {
		store.UsageCache.NotifyCursorUsage()
	}
}

func (c *UsageFillCoordinator) runCoverage() {
	defer close(c.coverageDone)
	ticker := time.NewTicker(usageCoverageInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.Ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(c.Ctx, usageCoverageTimeout)
			c.runCoveragePass(ctx)
			cancel()
		}
	}
}

func (c *UsageFillCoordinator) runCoveragePass(ctx context.Context) {
	if !c.Archive.isUsageBackfillEnabled() {
		return
	}
	c.Archive.usageBackfillMu.Lock()
	begin := c.Archive.usageNotifyWork
	c.Archive.usageBackfillMu.Unlock()
	done := func() {}
	if begin != nil {
		var ok bool
		done, ok = begin()
		if !ok {
			return
		}
	}
	ctx = context.WithValue(ctx, usageCoverageWorkKey{}, c.Ctx.Done())
	if _, err := c.Archive.advanceUsageCoverage(ctx, c.cache, false); err != nil && ctx.Err() == nil && !errors.Is(err, errUsageCacheSourceChanged) {
		log.Printf("usage cache notification coverage: %v", err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && c.Ctx.Err() == nil {
		log.Printf("usage cache coverage: %v", ctx.Err())
	}
	done()
	if c.observer.afterCoverage != nil {
		c.observer.afterCoverage()
	}
}

func (c *UsageFillCoordinator) runNotifications() {
	defer close(c.done)
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.notificationDone != nil {
			c.notificationDone()
			c.notificationDone = nil
		}
	}()
	pending := make(map[string]bool)
	var cursorPending bool
	var timer *time.Timer
	var timerC <-chan time.Time
	for {
		c.mu.Lock()
		for id := range c.Overflow {
			if len(pending) < 2*usageFillNotificationCapacity {
				pending[id] = true
			}
		}
		clear(c.Overflow)
		if len(pending) == 0 && !cursorPending && len(c.notify) == 0 && c.notificationDone != nil {
			c.notificationDone()
			c.notificationDone = nil
		}
		c.mu.Unlock()
		if len(pending) > 0 && timerC == nil {
			if timer == nil {
				timer = time.NewTimer(usageFillNotificationDebounce)
			} else {
				timer.Reset(usageFillNotificationDebounce)
			}
			timerC = timer.C
		}
		select {
		case <-c.Ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case notification := <-c.notify:
			if notification.cursor {
				cursorPending = true
			} else if notification.sessionID != "" && len(pending) < 2*usageFillNotificationCapacity {
				pending[notification.sessionID] = true
			}
			if timer == nil {
				timer = time.NewTimer(usageFillNotificationDebounce)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(usageFillNotificationDebounce)
			}
			timerC = timer.C
		case <-timerC:
			timerC = nil
			c.processNotificationBatch(pending, cursorPending)
			clear(pending)
			cursorPending = false
		}
	}
}

func (c *UsageFillCoordinator) processNotificationBatch(
	pending map[string]bool, cursorPending bool,
) {
	if c.observer.afterNotificationBatch != nil {
		defer c.observer.afterNotificationBatch()
	}
	if cursorPending {
		var target int64
		err := c.Archive.Reader().QueryRowContext(c.Ctx,
			`SELECT COALESCE(MAX(COALESCE(cache_source_id, id)), 0) FROM cursor_usage_events`,
		).Scan(&target)
		if err == nil && target > 0 {
			_, err = c.Ensure(c.Ctx, nil, target)
		}
		if err != nil && c.Ctx.Err() == nil {
			log.Printf("usage cache Cursor notification fill: %v", err)
		}
	}
	if len(pending) > 0 {
		ids := make([]string, 0, len(pending))
		for id := range pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		requested := make([]usageSourceVersion, len(ids))
		for index, id := range ids {
			requested[index].SessionID = id
		}
		epoch, err := readUsageResetEpoch(c.Ctx, c.cache.DB)
		if err != nil {
			if c.Ctx.Err() == nil {
				log.Printf("usage cache notification epoch: %v", err)
			}
			return
		}
		versions, revision, err := c.RecheckSourceVersions(c.Ctx, requested)
		if err != nil {
			if c.Ctx.Err() == nil {
				log.Printf("usage cache notification source check: %v", err)
			}
		} else {
			current := make([]usageSourceVersion, 0, len(versions))
			deleted := make([]string, 0, len(ids)-len(versions))
			for _, id := range ids {
				if version, exists := versions[id]; exists {
					current = append(current, version)
					continue
				}
				deleted = append(deleted, id)
			}
			if len(deleted) > 0 {
				if err := c.deleteNotificationSessions(deleted, revision, epoch); err != nil &&
					c.Ctx.Err() == nil {
					log.Printf("usage cache notification delete: %v", err)
				}
			}
			if len(current) > 0 {
				fills, err := c.Ensure(c.Ctx, current, 0)
				if err != nil && c.Ctx.Err() == nil {
					log.Printf("usage cache notification fill: %v", err)
				}
				c.Archive.refreshUsageRollups(c.Ctx, c.cache, fills)
			}
		}
	}
}

func (c *UsageFillCoordinator) deleteNotificationSessions(ids []string, revision, epoch int64) error {
	conn, err := c.cache.writeDB().Conn(c.Ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// BEGIN IMMEDIATE: this transaction reads identities before its first
	// delete, so a deferred begin could fail with SQLITE_BUSY_SNAPSHOT
	// under a concurrent fill or install commit.
	if _, err := conn.ExecContext(c.Ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("locking usage cache for session delete: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// Roll back even after cancellation so the pooled connection is clean.
			_, _ = conn.ExecContext(context.WithoutCancel(c.Ctx), `ROLLBACK`)
		}
	}()
	if err := verifyUsageResetEpoch(c.Ctx, conn, epoch); err != nil {
		return err
	}
	removed, err := usageFactIdentitiesForSessions(c.Ctx, conn, ids)
	if err != nil {
		return err
	}
	excluded := make(map[string]bool, len(ids))
	for _, id := range ids {
		excluded[id] = true
	}
	if err := deleteUsageCachedSessions(c.Ctx, conn, ids, revision); err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := recordUsageSourceMutation(c.Ctx, conn, revision); err != nil {
			return err
		}
	}
	// Rebuild the survivors' rollups so groups the deleted sessions kept
	// irreducible can finalize again.
	sharers, err := invalidateUsageDedupSharers(c.Ctx, conn, removed, excluded)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(c.Ctx, `COMMIT`); err != nil {
		return fmt.Errorf("committing usage cache session delete: %w", err)
	}
	committed = true
	c.requeueSessions(sharers)
	return nil
}

func recordUsageSourceMutation(ctx context.Context, conn *sql.Conn, revision int64) error {
	_, err := conn.ExecContext(ctx, `UPDATE usage_cache_metadata SET value = MAX(CAST(value AS INTEGER), ?) WHERE key = ?`, revision, UsageCacheMetadataSourceMutation)
	return err
}

// deleteUsageCachedSessions runs inside the caller's cache write transaction.
// A restore or reimport can be installed after the archive deletion check.
// Lower coverage in the same transaction: the cached-session cascade removes
// missing-install invalidations, so only journal replay can recover that usage.
func deleteUsageCachedSessions(ctx context.Context, conn *sql.Conn, ids []string, revision int64) error {
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		for _, query := range []string{
			`DELETE FROM usage_rollup_installs WHERE session_id = ?`,
			`DELETE FROM usage_cached_sessions WHERE session_id = ?`,
		} {
			if _, err := conn.ExecContext(ctx, query, id); err != nil {
				return err
			}
		}
	}
	_, err := conn.ExecContext(ctx, `
		UPDATE usage_rollup_timezones
		SET change_revision = MIN(change_revision, ?)`, revision)
	return err
}

func (c *UsageFillCoordinator) requeueSessions(ids []string) {
	if c.Archive.isUsageBackfillEnabled() {
		c.enqueueSessions(ids)
	}
}
