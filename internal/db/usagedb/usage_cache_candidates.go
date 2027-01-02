package usagedb

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/usagefacts"
)

type usageQueryKind int

const (
	UsageQueryKindToken usageQueryKind = iota
	usageQueryKindActivity
	usageQueryKindDayTotals
	usageQueryKindTopSessions
	usageQueryKindReporting
)

func (kind usageQueryKind) readsJournaledTotals() bool {
	return kind == usageQueryKindDayTotals || kind == usageQueryKindTopSessions
}

type usageSourceVersion struct {
	CapturePricingDigest  string
	UsageGeneration       string
	MessageOrdinal        sql.NullInt64
	SessionID             string
	SyncMarker            string
	TranscriptRevision    string
	UsageEventFingerprint string
}

func (v usageSourceVersion) Equal(other usageSourceVersion) bool {
	return v.SessionID == other.SessionID &&
		v.SyncMarker == other.SyncMarker &&
		v.TranscriptRevision == other.TranscriptRevision &&
		v.UsageEventFingerprint == other.UsageEventFingerprint
}

type UsageQuerySession struct {
	ID                string
	GroupKey          string
	SessionName       string
	Project           string
	Machine           string
	Agent             string
	GitBranch         string
	CreatedAt         string
	StartedAt         string
	EndedAt           string
	DisplayName       string
	StartedAtMillis   *int64
	StartedAtNanos    *int64
	UserMessageCount  int
	TotalOutputTokens int
	PeakContextTokens int
	HasTotalOutput    bool
	HasPeakContext    bool
	IsAutomated       bool
	TerminationStatus string
	PassesFilter      bool
}

type usageQueryInterval struct {
	FromMillis    int64
	ToMillis      int64
	FromLocalDate string
	ToLocalDate   string
}

type usageQuerySnapshot struct {
	resetEpoch           int64
	exactAccountRevision bool
	catchingUp           bool
	deferAccountBuild    bool
	ChangeIDs            []string
	ChangeRevision       int64
	DatabaseID           string
	Sessions             []UsageQuerySession
	Versions             []usageSourceVersion
	Intervals            []usageQueryInterval
	CursorHighWater      int64
	PricingRows          []export.EffectivePricingRow
	PricingDigest        string
	PricingIdentity      string
	// MissingTimestampsLast follows a source whose ascending order places
	// undated usage after dated usage, as PostgreSQL's NULLS LAST default does.
	MissingTimestampsLast bool
	location              *time.Location
}

// Close exists to make the snapshot boundary explicit to callers. Capture
// copies every value and closes its archive transaction before returning.
func (*usageQuerySnapshot) Close() error { return nil }

type usageQuerySessionRecord struct {
	session UsageQuerySession
	version usageSourceVersion
}

func (store *Usage) CaptureUsageQuery(
	ctx context.Context, filter UsageFilter, kind usageQueryKind,
) (usageQuerySnapshot, error) {
	if store.usageSource != nil {
		return store.captureExternalUsage(ctx, filter, nil, nil)
	}
	return store.captureBulkUsageSnapshot(ctx, filter, func(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
		return captureUsageQueryFrom(ctx, tx, filter, kind, snapshot)
	})
}

func captureUsageQueryFrom(ctx context.Context, tx *sql.Tx, filter UsageFilter, kind usageQueryKind, snapshot *usageQuerySnapshot) error {
	ids, err := discoverUsageCandidates(ctx, tx, filter, kind)
	if err != nil {
		return err
	}
	if err := loadUsageSnapshotSessions(ctx, tx, ids, filter, false, snapshot); err != nil {
		return err
	}
	if err := snapshot.loadUsageEventFingerprints(ctx, tx, ids); err != nil {
		return err
	}
	snapshot.Intervals = usageQueryIntervals(filter)
	return loadUsageCursorHighWater(ctx, tx, snapshot)
}

func loadUsageCursorHighWater(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
	var hasCursorTable bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
	SELECT 1 FROM sqlite_master
	WHERE type = 'table' AND name = 'cursor_usage_events'
)`).Scan(&hasCursorTable); err != nil {
		return fmt.Errorf("checking Cursor usage table: %w", err)
	}
	if hasCursorTable {
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(COALESCE(cache_source_id, id)), 0) FROM cursor_usage_events`,
		).Scan(&snapshot.CursorHighWater); err != nil {
			return fmt.Errorf("reading Cursor usage high-water mark: %w", err)
		}
	}
	return nil
}

func (snapshot *usageQuerySnapshot) loadUsageEventFingerprints(ctx context.Context, tx *sql.Tx, ids []string) error {
	fingerprints, err := db.UsageEventFingerprintsWithQuerier(ctx, tx, ids, nil, false)
	if err != nil {
		return fmt.Errorf("fingerprinting usage events: %w", err)
	}
	for i := range snapshot.Versions {
		snapshot.Versions[i].UsageEventFingerprint = fingerprints[snapshot.Versions[i].SessionID]
	}
	return nil
}

func (store *Usage) captureUsageSessions(ctx context.Context, ids []string) (usageQuerySnapshot, error) {
	if store.usageSource != nil {
		return store.captureExternalUsage(ctx, UsageFilter{}, &ids, nil)
	}
	release, err := store.acquireUsageRead(ctx, int64(len(ids)))
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	defer release()
	// Rollups use committed fills' source versions, so metadata capture skips usage-event fingerprints.
	return store.captureUsageSnapshot(ctx, UsageFilter{}, func(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
		return loadUsageSnapshotSessions(ctx, tx, ids, UsageFilter{}, false, snapshot)
	})
}

func loadUsageSnapshotSessions(ctx context.Context, tx *sql.Tx, ids []string, filter UsageFilter, narrow bool, snapshot *usageQuerySnapshot) error {
	records, err := loadUsageQuerySessionRecords(ctx, tx, ids, filter, narrow)
	if err != nil {
		return err
	}
	snapshot.Sessions = slices.Grow(snapshot.Sessions, len(records))
	snapshot.Versions = slices.Grow(snapshot.Versions, len(records))
	for _, record := range records {
		snapshot.Sessions = append(snapshot.Sessions, record.session)
		snapshot.Versions = append(snapshot.Versions, record.version)
	}
	return nil
}

func (store *Usage) acquireUsageRead(ctx context.Context, count int64) (func(), error) {
	if count <= usageDeferredRefreshLimit {
		return func() {}, nil
	}
	return store.AcquireBulkRead(ctx)
}

func (store *Usage) captureBulkUsageSnapshot(ctx context.Context, filter UsageFilter, capture func(context.Context, *sql.Tx, *usageQuerySnapshot) error) (usageQuerySnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	defer release()
	return store.captureUsageSnapshot(ctx, filter, capture)
}

// CaptureCachedUsageSessions checks a conversation without joining a report's
// fill or waiting for a bulk read. Only archive errors and ctx ending
// prevent a direct read.
func (store *Usage) CaptureCachedUsageSessions(ctx context.Context, ids []string) (UsageSourceSnapshot, map[string]int64, []string, error) {
	snapshot, err := store.captureUsageSnapshot(ctx, UsageFilter{}, func(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
		if err := loadUsageSnapshotSessions(ctx, tx, ids, UsageFilter{}, false, snapshot); err != nil {
			return err
		}
		return snapshot.loadUsageEventFingerprints(ctx, tx, ids)
	})
	if err != nil {
		return snapshot, nil, nil, err
	}
	revisions, err := store.CachedUsageRevisions(ctx, snapshot, ids)
	if err != nil {
		return snapshot, nil, usageSourceVersionIDs(snapshot.Versions), ctx.Err()
	}
	var missing []string
	for _, session := range snapshot.Sessions {
		if _, ok := revisions[session.ID]; !ok {
			missing = append(missing, session.ID)
		}
	}
	return snapshot, revisions, missing, nil
}

// CachedUsageRevisions identifies installs that match the archive snapshot.
// Compare revisions across a fact read to detect concurrent replacements.
func (store *Usage) CachedUsageRevisions(ctx context.Context, snapshot UsageSourceSnapshot, ids []string) (map[string]int64, error) {
	// A conversation read must not create cache files beside a capture archive.
	cache, release, ok := store.UsageCache.AcquireExistingGeneration(snapshot.DatabaseID)
	if !ok {
		return nil, nil
	}
	defer release()
	conn, err := ConversationCacheConn(ctx, cache.DB)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return MatchingUsageRevisions(ctx, conn, snapshot, ids)
}

// ConversationCacheConn bounds the wait for a reader, not the queries on it.
func ConversationCacheConn(ctx context.Context, cache *sql.DB) (*sql.Conn, error) {
	waitCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := cache.Conn(waitCtx)
	if err != nil {
		return nil, fmt.Errorf("acquiring usage cache reader: %w", err)
	}
	return conn, nil
}

// MatchingUsageRevisions is CachedUsageRevisions on a connection the caller
// already holds.
func MatchingUsageRevisions(ctx context.Context, conn *sql.Conn, snapshot UsageSourceSnapshot, ids []string) (map[string]int64, error) {
	cached, err := readUsageCachedSessions(ctx, conn, ids)
	if err != nil {
		return nil, err
	}
	revisions := make(map[string]int64, len(cached))
	for _, version := range snapshot.Versions {
		if current, ok := cached[version.SessionID]; ok && current.source.Equal(version) {
			revisions[version.SessionID] = current.InstallRevision
		}
	}
	return revisions, nil
}

func (store *Usage) captureUsageSnapshot(ctx context.Context, filter UsageFilter, capture func(context.Context, *sql.Tx, *usageQuerySnapshot) error) (usageQuerySnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := store.Reader().Conn(ctx)
	if err != nil {
		return usageQuerySnapshot{}, fmt.Errorf("pinning usage archive connection: %w", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return usageQuerySnapshot{}, fmt.Errorf("starting usage archive snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var snapshot usageQuerySnapshot
	snapshot.location = filter.Location()
	if err := tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		db.ArchiveMetadataDatabaseIDKey,
	).Scan(&snapshot.DatabaseID); err != nil {
		return usageQuerySnapshot{}, fmt.Errorf("reading usage snapshot database id: %w", err)
	}
	snapshot.PricingRows, snapshot.PricingDigest, err = store.SnapshotPricing(ctx, tx, snapshot.DatabaseID)
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	snapshot.ChangeRevision, err = db.ArchiveJournalRevision(ctx, tx, db.ArchiveMetadataUsageChangeRevisionKey, "usage change")
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	snapshot.PricingIdentity = UsagePricingIdentityWithDigest(snapshot.PricingDigest)

	if err := capture(ctx, tx, &snapshot); err != nil {
		return usageQuerySnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return usageQuerySnapshot{}, fmt.Errorf("closing usage archive snapshot: %w", err)
	}
	return snapshot, nil
}

// usagePricingEntry is the pricing catalog the last usage snapshot loaded.
// Live syncing refreshes usage rollups after every watcher batch, and loading
// and digesting a catalog of thousands of rows each time allocated tens of
// megabytes per batch. The entry is reused while the archive generation, its
// trigger-maintained usage_pricing_revision, and the in-memory pricing inputs
// stay the same.
type usagePricingEntry struct {
	databaseID string
	revision   int64
	configGen  uint64
	// rows is shared by every snapshot that reuses the entry. Readers copy
	// it (export.NewPricingResolver) and never modify it.
	rows   []export.EffectivePricingRow
	digest string
}

// SnapshotPricing returns the pricing catalog and its digest as seen by tx.
func (store *Usage) SnapshotPricing(ctx context.Context, tx *sql.Tx, databaseID string) ([]export.EffectivePricingRow, string, error) {
	configGen := store.PricingConfigGen.Load()
	var revision int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?), 0)`,
		db.ArchiveMetadataUsagePricingRevisionKey,
	).Scan(&revision); err != nil {
		return nil, "", fmt.Errorf("reading usage snapshot pricing revision: %w", err)
	}
	if cached := store.usagePricing.Load(); cached != nil && cached.databaseID == databaseID &&
		cached.revision == revision && cached.configGen == configGen {
		return cached.rows, cached.digest, nil
	}
	rows, err := store.LoadPricingMapFrom(ctx, tx)
	if err != nil {
		return nil, "", fmt.Errorf("reading usage snapshot pricing: %w", err)
	}
	digest, err := export.EffectivePricingDigest(rows)
	if err != nil {
		return nil, "", err
	}
	// Clip so an append by any holder copies instead of writing into the
	// shared array.
	rows = slices.Clip(rows)
	store.usagePricing.Store(&usagePricingEntry{
		databaseID: databaseID, revision: revision, configGen: configGen,
		rows: rows, digest: digest,
	})
	return rows, digest, nil
}

func discoverUsageCandidates(ctx context.Context, tx *sql.Tx, filter UsageFilter, kind usageQueryKind) ([]string, error) {
	bounds := usageCandidateBoundsForFilter(filter)
	query, args := usageCandidateDiscoverySQL(bounds, kind)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("discovering usage candidates: %w", err)
	}
	defer rows.Close()
	var candidateIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scanning usage candidate: %w", err)
		}
		candidateIDs = append(candidateIDs, id)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing usage candidate rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating usage candidates: %w", err)
	}

	return candidateIDs, nil
}

// usageCandidateBoundsForFilter converts local calendar-day filters to their
// exact UTC instants before padding for the full range of RFC3339 offsets that
// may appear in stored timestamp text. The result is deliberately a superset;
// exact membership is applied against cached parsed timestamps later.
func usageCandidateBoundsForFilter(filter UsageFilter) usageBounds {
	location := filter.Location()
	var bounds usageBounds
	if filter.From != "" {
		if start, _, err := db.FrictionDayBounds(filter.From, location); err == nil {
			bounds.from = start.UTC().Add(-14 * time.Hour).Format(time.RFC3339)
		}
	}
	if filter.To != "" {
		if _, end, err := db.FrictionDayBounds(filter.To, location); err == nil {
			bounds.to = end.UTC().Add(14*time.Hour - time.Nanosecond).
				Format(time.RFC3339Nano)
		}
	}
	return bounds
}

// ReportingUsageCandidateSQL takes the export's already padded UTC bounds.
func ReportingUsageCandidateSQL(lower, upper string) (string, []any) {
	return usageCandidateDiscoverySQL(usageBounds{from: lower, to: upper}, usageQueryKindReporting)
}

func usageCandidateDiscoverySQL(
	bounds usageBounds, kind usageQueryKind,
) (string, []any) {
	if !bounds.bounded() {
		return `SELECT s.id FROM sessions s
			WHERE s.deleted_at IS NULL ORDER BY s.id`, nil
	}

	var branches []string
	var args []any
	appendBranch := func(prefix, column string) {
		where, branchArgs := appendUsageColumnBounds("1=1", column, bounds, nil)
		branches = append(branches, prefix+"\n AND "+where)
		args = append(args, branchArgs...)
	}
	appendFilteredBranch := func(source, filter string, filterArgs []any) {
		branch := `SELECT ranged.session_id
			FROM (SELECT DISTINCT session_id FROM ` + source + ` WHERE ` + filter + `) ranged
			JOIN sessions s ON s.id = ranged.session_id
			WHERE s.deleted_at IS NULL`
		// Reporting checks deletion when it loads each group. Keep the
		// timestamp scan independent of the session table.
		if kind == usageQueryKindReporting {
			branch = "SELECT session_id FROM " + source + " WHERE " + filter
		}
		branches = append(branches, branch)
		args = append(args, filterArgs...)
	}
	appendRangeBranch := func(source, eligibility, column string) {
		where, branchArgs := appendUsageColumnBounds("1=1", column, bounds, nil)
		appendFilteredBranch(source, eligibility+
			" AND "+column+" IS NOT NULL AND "+column+" != ''\n AND "+where, branchArgs)
	}
	appendRangeBranch("messages AS m INDEXED BY idx_messages_usage_timestamp",
		usageMessageSourceEligibility, "m.timestamp")
	appendBranch(`SELECT m.session_id
		FROM messages AS m INDEXED BY idx_messages_usage_timestamp
		JOIN sessions s ON s.id = m.session_id
		WHERE `+usageMessageSourceEligibility+`
		  AND s.deleted_at IS NULL AND m.timestamp IS NULL`, "s.started_at")
	appendBranch(`SELECT m.session_id
		FROM messages AS m INDEXED BY idx_messages_usage_timestamp
		JOIN sessions s ON s.id = m.session_id
		WHERE `+usageMessageSourceEligibility+`
		  AND s.deleted_at IS NULL AND m.timestamp = ''`, "s.started_at")
	// Parsed timestamps seek occurred_at_us; text that does not parse keeps
	// the text range on its own small index.
	if filter, filterArgs, ok := appendUsageEventMicroBounds(
		usageEventSourceEligibility+" AND ue.occurred_at_us IS NOT NULL", bounds, nil,
	); ok {
		appendFilteredBranch("usage_events AS ue INDEXED BY idx_usage_events_occurred_us",
			filter, filterArgs)
		appendRangeBranch("usage_events AS ue INDEXED BY idx_usage_events_occurred_unparsed",
			usageEventSourceEligibility+" AND ue.occurred_at_us IS NULL", "ue.occurred_at")
	} else {
		appendRangeBranch("usage_events AS ue", usageEventSourceEligibility, "ue.occurred_at")
	}
	// Reporting falls back to session start only for NULL event times.
	missingEventTime := "(ue.occurred_at IS NULL OR ue.occurred_at = '')"
	if kind == usageQueryKindReporting {
		missingEventTime = "ue.occurred_at IS NULL"
	}
	appendBranch(`SELECT ue.session_id
		FROM usage_events ue
		JOIN sessions s ON s.id = ue.session_id
		WHERE `+usageEventSourceEligibility+`
		  AND s.deleted_at IS NULL
		  AND `+missingEventTime, "s.started_at")

	if kind == usageQueryKindActivity {
		appendRangeBranch("messages AS m INDEXED BY idx_messages_activity_timestamp",
			"m.role = 'assistant' AND m.model != '<synthetic>'", "m.timestamp")
		appendBranch(`SELECT m.session_id
			FROM messages AS m INDEXED BY idx_messages_activity_timestamp
			JOIN sessions s ON s.id = m.session_id
			WHERE m.role = 'assistant' AND m.model != '<synthetic>'
			  AND s.deleted_at IS NULL AND m.timestamp IS NULL`, "s.started_at")
		appendBranch(`SELECT m.session_id
			FROM messages AS m INDEXED BY idx_messages_activity_timestamp
			JOIN sessions s ON s.id = m.session_id
			WHERE m.role = 'assistant' AND m.model != '<synthetic>'
			  AND s.deleted_at IS NULL AND m.timestamp = ''`, "s.started_at")
	}

	return `SELECT DISTINCT candidate.session_id
		FROM (` + strings.Join(branches, "\nUNION ALL\n") + `) candidate
		ORDER BY candidate.session_id`, args
}

func loadUsageQuerySessionRecords(
	ctx context.Context, tx *sql.Tx, candidateIDs []string, filter UsageFilter, narrow bool,
) ([]usageQuerySessionRecord, error) {
	if len(candidateIDs) == 0 {
		return nil, nil
	}
	const batchSize = 900
	records := make([]usageQuerySessionRecord, 0, len(candidateIDs))
	filterWhere, filterArgs := filter.appendUsageSessionFilterClauses("1=1", nil)
	var record usageQuerySessionRecord
	var passes, automated, hasTotalOutput, hasPeakContext int
	// Keep each expression beside its scan target. Window reads select only
	// the shared metadata needed for attribution and archive-side filters.
	columns := []struct {
		expression string
		target     any
		window     bool
	}{
		{"s.id", &record.session.ID, true},
		{"s.project", &record.session.Project, true},
		{"s.group_key", &record.session.GroupKey, true},
		{"COALESCE(s.session_name, '')", &record.session.SessionName, true},
		{"s.machine", &record.session.Machine, true},
		{"s.agent", &record.session.Agent, true},
		{"s.git_branch", &record.session.GitBranch, false},
		{"s.created_at", &record.session.CreatedAt, false},
		{"COALESCE(s.started_at, '')", &record.session.StartedAt, true},
		{"COALESCE(s.ended_at, '')", &record.session.EndedAt, false},
		{"COALESCE(NULLIF(COALESCE(s.display_name, s.session_name), ''), NULLIF(s.first_message, ''), NULLIF(s.project, ''), s.id)", &record.session.DisplayName, true},
		{"s.user_message_count", &record.session.UserMessageCount, false},
		{"s.total_output_tokens", &record.session.TotalOutputTokens, false},
		{"s.peak_context_tokens", &record.session.PeakContextTokens, false},
		{"s.has_total_output_tokens", &hasTotalOutput, false},
		{"s.has_peak_context_tokens", &hasPeakContext, false},
		{"s.is_automated", &automated, false},
		{"COALESCE(s.termination_status, '')", &record.session.TerminationStatus, false},
		{"CASE WHEN (" + filterWhere + ") THEN 1 ELSE 0 END", &passes, true},
		{"COALESCE(s.sync_marker, '')", &record.version.SyncMarker, false},
		{"s.transcript_revision", &record.version.TranscriptRevision, false},
	}
	var expressions []string
	var targets []any
	for _, column := range columns {
		if !narrow || column.window {
			expressions = append(expressions, column.expression)
			targets = append(targets, column.target)
		}
	}
	projection := strings.Join(expressions, ", ")
	for start := 0; start < len(candidateIDs); start += batchSize {
		if err := func() error {
			end := min(start+batchSize, len(candidateIDs))
			ids := candidateIDs[start:end]
			placeholders := make([]string, len(ids))
			idArgs := make([]any, len(ids))
			for i, id := range ids {
				placeholders[i] = "?"
				idArgs[i] = id
			}
			query := `SELECT ` + projection + `
		FROM sessions s
		WHERE s.deleted_at IS NULL AND s.id IN (` + strings.Join(placeholders, ",") + `) ORDER BY s.id`
			args := append(append([]any(nil), filterArgs...), idArgs...)
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("loading usage candidate metadata: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				record = usageQuerySessionRecord{}
				if err := rows.Scan(targets...); err != nil {
					return fmt.Errorf("scanning usage candidate metadata: %w", err)
				}
				record.session.IsAutomated = automated != 0
				record.session.HasTotalOutput = hasTotalOutput != 0
				record.session.HasPeakContext = hasPeakContext != 0
				record.session.PassesFilter = passes != 0
				if millis, _, _ := usagefacts.ParseTimestamp(record.session.StartedAt); millis != nil {
					record.session.StartedAtMillis = millis
					record.session.StartedAtNanos = usagefacts.ParseTimestampNanos(
						record.session.StartedAt)
				}
				record.version.SessionID = record.session.ID
				records = append(records, record)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("closing usage candidate metadata: %w", err)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating usage candidate metadata: %w", err)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].session.ID < records[j].session.ID
	})
	return records, nil
}

func usageQueryIntervals(filter UsageFilter) []usageQueryInterval {
	if filter.From == "" && filter.To == "" {
		return nil
	}
	location := filter.Location()
	parseDate := func(value string) (time.Time, bool) {
		parsed, err := time.Parse("2006-01-02", value)
		return parsed, err == nil
	}
	from, hasFrom := parseDate(filter.From)
	to, hasTo := parseDate(filter.To)
	if filter.From != "" && !hasFrom || filter.To != "" && !hasTo || hasFrom && hasTo && from.After(to) {
		return nil
	}
	if hasFrom && hasTo {
		var intervals []usageQueryInterval
		for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
			date := day.Format("2006-01-02")
			start, next, _ := db.FrictionDayBounds(date, location)
			intervals = append(intervals, usageQueryInterval{
				FromMillis: start.UnixMilli(), ToMillis: next.UnixMilli(),
				FromLocalDate: date, ToLocalDate: date,
			})
		}
		return intervals
	}
	if hasFrom {
		from, _, _ = db.FrictionDayBounds(filter.From, location)
		return []usageQueryInterval{{
			FromMillis: from.UTC().UnixMilli(), ToMillis: math.MaxInt64,
			FromLocalDate: filter.From,
		}}
	}
	_, next, _ := db.FrictionDayBounds(filter.To, location)
	return []usageQueryInterval{{
		FromMillis: math.MinInt64, ToMillis: next.UTC().UnixMilli(),
		FromLocalDate: "0000-01-01", ToLocalDate: filter.To,
	}}
}
