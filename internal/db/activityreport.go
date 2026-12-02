package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
	"golang.org/x/sync/errgroup"
)

// activityReportRangeBoundsUTC returns the exact [start, end) UTC bounds
// of the resolved range `q` as zone-less strings. It generalizes the old
// per-day window helper so the candidate-session predicate selects exactly
// the sessions whose window intersects the range, with no padding slop.
//
// The layout omits the zone suffix deliberately. SQLite compares timestamp
// TEXT lexicographically; a Z-suffixed bound sorts a sub-second value
// (".123Z") before a whole-second bound ("Z") because '.' < 'Z', dropping
// sessions in the first sub-second of the range. A zone-less bound is a
// strict prefix of every stored RFC3339Nano-UTC value at that second, so
// whole-second and fractional values both compare correctly.
// PostgreSQL uses ActivityReportInstantBoundsUTC for parsed instants with a zone suffix.
func activityReportRangeBoundsUTC(q activity.Query) (string, string) {
	const boundLayout = "2006-01-02T15:04:05"
	return q.RangeStart.UTC().Format(boundLayout),
		q.RangeEnd.UTC().Format(boundLayout)
}

// GetActivityReport assembles a concurrency- and usage-oriented report
// for the resolved range `q`. Sessions and activity are fetched from the
// filtered candidate set. Usage loads candidate rows plus only the
// cross-session Claude peers needed for complete-snapshot selection, keeping
// the resulting streams consistent without materializing the whole window.
//
// The filter `f` is honored as-is: callers that want one-shot or
// automated sessions included must pass them through with the
// corresponding exclusions disabled. Subagent and fork sessions are
// always counted so the cost totals match GetDailyUsage, which never
// filters by relationship_type. Fork sessions hold only their own
// rewound-branch messages (the parsers partition entries across
// branches), so counting them adds no duplicate activity; any usage
// rows that do recur across sessions collapse in the aggregator's
// dedup, the same guarantee GetDailyUsage relies on.
func (db *DB) GetActivityReport(
	ctx context.Context, f AnalyticsFilter, q activity.Query,
) (activity.Report, error) {
	artifacts, err := db.BuildActivityReportArtifacts(ctx, f, q, nil)
	if err != nil {
		return activity.Report{}, err
	}
	return activity.ReportWithSessions(artifacts), nil
}

type activityReportBackend struct {
	*DB
	filter                 AnalyticsFilter
	lowerBound, upperBound string
	read                   *[]string
	counted                *activityReportCounted
	usage                  activityUsageWindow
	keptUsage              *activityKeptUsage
	usageResult            *activityKeptUsage
}

func (b activityReportBackend) ActivityReportEvidence(ctx context.Context, q activity.Query) ([]activity.SessionMeta, error) {
	start, end := activityReportRangeBoundsUTC(q)
	sessions, _, err := b.activityReportSessionsFromWhere(ctx, b.getReader(), AnalyticsFilter{Timezone: b.filter.Timezone, IncludeSubagents: true, IncludeForks: true}, start, end, true)
	if err == nil && b.read != nil && !q.Partial {
		for _, session := range sessions {
			*b.read = append(*b.read, session.SessionID)
		}
	}
	return sessions, err
}

func (b activityReportBackend) ActivityReportLaunchers(ctx context.Context, sessions []activity.SessionMeta, selected map[string]bool, q activity.Query) (activity.Launchers, error) {
	where, args := b.filter.buildWhereWithDate("", false, "s.id")
	result, err := activity.ResolveLaunchers(ctx, sessions, selected, func(ctx context.Context, ids []string) ([]activity.Launcher, error) {
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		queryArgs := append(slices.Clone(args), string(encoded))
		rows, err := b.getReader().QueryContext(ctx, `SELECT s.id, COALESCE(NULLIF(s.display_name, ''), NULLIF(s.session_name, ''), ''), s.deleted_at IS NOT NULL, s.is_automated, s.relationship_type = 'subagent', `+activityLaunchedSQL()+`, CASE WHEN s.relationship_type = 'subagent' THEN COALESCE(s.parent_session_id, '') ELSE '' END, CASE WHEN s.deleted_at IS NULL AND (`+where+`) THEN 1 ELSE 0 END FROM sessions s WHERE s.id IN (SELECT value FROM json_each(?))`, queryArgs...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var result []activity.Launcher
		for rows.Next() {
			var row activity.Launcher
			if err := rows.Scan(&row.ID, &row.ExplicitTitle, &row.IsDeleted, &row.IsAutomated, &row.IsSubagent, &row.IsLaunched, &row.ParentSessionID, &row.MatchesFilter); err != nil {
				return nil, err
			}
			result = append(result, row)
		}
		return result, rows.Err()
	})
	if err == nil && b.read != nil && !q.Partial {
		*b.read = append(*b.read, result.Examined...)
	}
	return result, err
}

// activityReportCounted holds the counted messages of the build's sessions,
// from the memo or its pairing scan, so message counts read no messages.
type activityReportCounted struct {
	sessions map[string]activityMemoCounted
	complete bool
}

// ActivityReportCandidateSource is the candidate stream the report's runs
// stand for. Reports sweep the runs; see ActivityReportRunSource.
func (b activityReportBackend) ActivityReportCandidateSource(
	ids []string, q activity.Query,
) activity.CandidateSource {
	return b.activityReportCandidateSource(ids, q)
}

func (b activityReportBackend) ActivityReportRunSource(ids []string, q activity.Query) activity.RunSource {
	return func(ctx context.Context, yield func(activity.Run) error) error {
		runs, counted, err := b.activityReportRuns(ctx, ids, q)
		if err != nil {
			return err
		}
		b.counted.sessions, b.counted.complete = counted, true
		// The consumer checks for cancellation before each run.
		for _, run := range runs {
			if err := yield(run); err != nil {
				return err
			}
		}
		return nil
	}
}

func (b activityReportBackend) ActivityReportSecondRead() (func(), bool) {
	return b.tryAcquireBulkRead()
}

func (b activityReportBackend) ActivityReportUsage(
	ctx context.Context, ids []string, q activity.Query,
) ([]activity.UsageRow, *export.PricingBlock, error) {
	if b.keptUsage != nil {
		return b.keptUsage.rows, b.keptUsage.pricing, nil
	}
	rows, pricing, read, next, err := b.activityReportCachedUsage(
		ctx, b.usage, ids, b.lowerBound, b.upperBound, q, b.read != nil, b.usageResult != nil)
	if err == nil && b.usageResult != nil {
		b.usageResult.rows, b.usageResult.pricing, b.usageResult.from, b.usageResult.next = rows, pricing, q.EffectiveEnd, next
	}
	if b.read != nil {
		*b.read = append(*b.read, read...)
	}
	return rows, pricing, err
}

func (b activityReportBackend) ActivityReportMessageCounts(
	ctx context.Context, ids []string, q activity.Query, artifacts *activity.CandidateArtifacts,
) error {
	if !b.counted.complete {
		return errors.New("activity message counts requested before pairing finished")
	}
	counts := activity.NewMessageAccumulator(q, artifacts)
	add := newActivityMessageCounter(q, counts)
	for _, id := range ids {
		session := b.counted.sessions[id]
		counts.AddSorted(id, "user", session.users)
		counts.AddSorted(id, "assistant", session.assistants)
		for _, message := range session.other {
			add(id, message)
		}
	}
	return ctx.Err()
}

func (db *DB) BuildActivityReportArtifacts(
	ctx context.Context,
	f AnalyticsFilter,
	q activity.Query,
	onProgress activity.ProgressFunc,
) (activity.CandidateArtifacts, error) {
	f.IncludeSubagents = true
	f.IncludeForks = true
	held, err := db.acquireBulkRead(ctx)
	if err != nil {
		return activity.CandidateArtifacts{}, err
	}
	release := held
	defer func() { release() }()
	activity.ReportProgress(onProgress, activity.Progress{Phase: activity.ProgressLoadingSessions})

	var selection, version string
	var revision int64
	if !db.readOnly && !TerminationUsesTime(f.Termination) {
		version, revision, err = db.activityKeptVersion(ctx)
		if err != nil {
			return activity.CandidateArtifacts{}, err
		}
		if q.Partial {
			selection = activityUsageSelection(f, q)
		} else {
			selection = kept.Selection(f, q)
		}
	}
	if selection != "" && !q.Partial {
		report, hit, err := db.keptActivityReport(ctx, selection, version, revision, f, q)
		if err != nil {
			return activity.CandidateArtifacts{}, err
		}
		if hit {
			activity.ReportProgress(onProgress, report.Done)
			return report.Artifacts, nil
		}
	}
	rangeStartUTC, rangeEndUTC := activityReportRangeBoundsUTC(q)
	lowerBound := PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14)
	upperBound := PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14)

	sessions, ids, err := db.activityReportSessions(
		ctx, f, rangeStartUTC, rangeEndUTC)
	if err != nil {
		return activity.CandidateArtifacts{}, err
	}
	activity.ReportProgress(onProgress, activity.Progress{
		Phase: activity.ProgressLoadingUsage, SessionsTotal: len(sessions),
	})
	// A report without candidate sessions reads no usage, so it leaves the
	// cache alone.
	var usage activityUsageWindow
	var cachedUsage *activityKeptUsage
	if q.Partial && selection != "" && len(ids) > 0 {
		if entries, ok := db.activityKept.Get(selection, version); ok {
			entry := entries[0]
			if entry.usage != nil && !q.EffectiveEnd.Before(entry.usage.from) && !q.EffectiveEnd.After(entry.usage.next) {
				var valid bool
				valid, err = db.keptActivityChangesValid(ctx, entry.revision, entry.read, ids, f, q)
				if err != nil {
					return activity.CandidateArtifacts{}, err
				}
				if valid {
					if revision > entry.revision {
						entry.revision = revision
						db.activityKept.Put(selection, version, []activityKept{entry})
					}
					cachedUsage = entry.usage
				}
			}
		}
	}
	if len(ids) > 0 && cachedUsage == nil {
		// Filling the usage cache takes its own archive reads. Waiting for
		// them while holding one could exhaust the bulk-read slots.
		release()
		release = func() {}
		usage, err = db.prepareActivityUsageWindow(ctx, lowerBound, upperBound)
		if err != nil {
			return activity.CandidateArtifacts{}, err
		}
		if held, err = db.acquireBulkRead(ctx); err != nil {
			return activity.CandidateArtifacts{}, err
		}
		release = held
	}

	var read []string
	var readSet *[]string
	if selection != "" {
		read = slices.Clone(ids)
		readSet = &read
	}
	var usageResult *activityKeptUsage
	if q.Partial && selection != "" && len(ids) > 0 && cachedUsage == nil {
		usageResult = &activityKeptUsage{}
	}
	backend := activityReportBackend{
		keptUsage: cachedUsage, usageResult: usageResult,
		read:       readSet,
		DB:         db,
		filter:     f,
		lowerBound: lowerBound, upperBound: upperBound,
		counted: &activityReportCounted{},
		usage:   usage,
	}
	artifacts, done, err := activity.BuildReportArtifacts(
		ctx, backend, sessions, ids, q, onProgress, "aggregating activity report")
	if err == nil && selection != "" && (!q.Partial || usageResult != nil) {
		slices.Sort(read)
		read = slices.Compact(read)
		boundedRead := make([]string, len(read))
		copy(boundedRead, read)
		read = boundedRead
		entry := activityKept{revision: revision, read: read}
		if q.Partial {
			entry.usage = usageResult
		} else {
			entry.report = kept.Report{Artifacts: artifacts, Done: done}
			entry.labels = activity.ProjectLabels(sessions)
		}
		entry.size = activityKeptSize(entry)
		db.activityKept.Put(selection, version, []activityKept{entry})
	}
	return artifacts, err
}

func activityMessageCountBounds(q activity.Query) (lower, upper string) {
	return PaddedUTCBound(q.RangeStart.Format(time.RFC3339Nano), -14),
		PaddedUTCBound(q.EffectiveEnd.Format(time.RFC3339Nano), 14)
}

// newActivityMessageCounter returns a function that counts one message into
// counts when its stored timestamp lies in q's padded range.
func newActivityMessageCounter(
	q activity.Query, counts *activity.MessageAccumulator,
) func(string, activityCountedMessage) {
	lower, upper := activityMessageCountBounds(q)
	return func(sessionID string, m activityCountedMessage) {
		if m.timestamp < lower || m.timestamp >= upper {
			return
		}
		role := "assistant"
		if m.user {
			role = "user"
		}
		if parsed, err := parseTimestamp(m.timestamp); err == nil {
			counts.Add(sessionID, role, parsed)
		}
	}
}

// GetSessionUsageRows returns the backend-priced usage rows for the supplied
// sessions, with the same cross-session deduplication as activity reports.
type sqliteSessionUsageOrderedRow struct {
	scan    usageScanRow
	ts      time.Time
	validTS bool
	ordinal int64
}

func (db *DB) GetSessionUsageRows(
	ctx context.Context, ids []string,
) (*activity.SessionUsageRows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	pricing, err := db.loadPricingMap(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)
	sessionOrder := make(map[string]int, len(ids))
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sessionOrder[id] = i
	}
	var rowsAcc []sqliteSessionUsageOrderedRow
	err = queryChunked(ids, func(chunk []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ph, args := InPlaceholders(chunk)
		query := usageRowSelect() + ` AND u.session_id IN ` + ph
		rows, queryErr := db.getReader().QueryContext(ctx, query, args...)
		if queryErr != nil {
			return fmt.Errorf("querying session usage rows: %w", queryErr)
		}
		defer rows.Close()
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			r, scanErr := scanUsageRow(rows)
			if scanErr != nil {
				return fmt.Errorf("scanning session usage rows: %w", scanErr)
			}
			ordinal := int64(-1)
			if r.messageOrdinal.Valid {
				ordinal = r.messageOrdinal.Int64
			}
			parsedTS, tsErr := parseTimestamp(r.ts)
			rowsAcc = append(rowsAcc, sqliteSessionUsageOrderedRow{
				scan:    r,
				ts:      parsedTS,
				validTS: tsErr == nil,
				ordinal: ordinal,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	err = stableSortContext(ctx, rowsAcc, func(a, b sqliteSessionUsageOrderedRow) bool {
		return sqliteSessionUsageRowLess(a, b, sessionOrder)
	})
	if err != nil {
		return nil, err
	}
	snapshotRows := make([]activity.UsageRow, len(rowsAcc))
	for i, o := range rowsAcc {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok := sqliteSessionUsageRowTokens(o.scan)
		snapshotRows[i] = activity.UsageRow{
			Model:               o.scan.model,
			SessionID:           o.scan.sessionID,
			Timestamp:           o.scan.ts,
			MessageOrdinal:      o.ordinal,
			UsageSource:         o.scan.usageSource,
			InputTokens:         inputTok,
			OutputTokens:        outputTok,
			CacheCreationTokens: cacheCrTok,
			CacheReadTokens:     cacheRdTok,
			WebSearchRequests:   scanRowWebSearchRequests(o.scan),
			Agent:               o.scan.agent,
			ProviderID:          o.scan.providerID,
			ClaudeMessageID:     o.scan.claudeMessageID,
			ClaudeRequestID:     o.scan.claudeRequestID,
			SourceUUID:          o.scan.sourceUUID,
			UsageDedupKey:       o.scan.usageDedupKey,
		}
		snapshotRows[i].Contributes = activity.UsageDataContributes(
			o.scan.cost.Valid, inputTok, outputTok, reasoningTok,
			cacheCrTok, cacheRdTok,
			scanRowWebSearchRequests(o.scan))
	}
	return activity.SelectSessionUsageRows(ctx, snapshotRows, func(i int, webSearches int) (activity.UsagePrice, error) {
		o := rowsAcc[i]
		r := o.scan
		costRow := r
		var sessionCost *money.Money
		if hasCopilotReportedCost(r.costSource, r.cost) {
			v := money.Money{Microdollars: r.cost.Int64}
			sessionCost = &v
			costRow.cost = sql.NullInt64{}
			rateResolver.RecordUnattributedReported()
		}
		costRow.cost = ReportedCostForPricing(costRow.cost, costRow.costStatus,
			catalogPricesAt(rateResolver, costRow.model, costRow.pricingTS))
		cost, priced, contributes, priceErr := sessionRowCostWithWebSearchRequests(
			costRow, webSearches, rateResolver)
		if priceErr != nil {
			return activity.UsagePrice{}, priceErr
		}
		costSource := export.CostSourceComputed
		if costRow.cost.Valid {
			costSource = export.CostSourceReported
		}
		recorded, _ := RecordedRowCost(r.cost, r.costStatus, costRow.cost)
		return activity.UsagePrice{
			Cost: cost, CostSource: costSource, SessionCost: sessionCost,
			RecordedCost: recorded, Priced: priced, Contributes: contributes,
		}, nil
	})
}

func stableSortContext[T any](
	ctx context.Context, values []T, less func(a, b T) bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(values) < 2 {
		return nil
	}
	scratch := make([]T, len(values))
	source, target := values, scratch
	for width := 1; width < len(values); width *= 2 {
		for left := 0; left < len(values); left += 2 * width {
			if err := ctx.Err(); err != nil {
				return err
			}
			middle := min(left+width, len(values))
			right := min(left+2*width, len(values))
			i, j := left, middle
			for k := left; k < right; k++ {
				if k&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if j >= right || i < middle && !less(source[j], source[i]) {
					target[k] = source[i]
					i++
				} else {
					target[k] = source[j]
					j++
				}
			}
		}
		source, target = target, source
		if width > len(values)/2 {
			break
		}
	}
	if &source[0] != &values[0] {
		for i := range values {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			values[i] = source[i]
		}
	}
	return ctx.Err()
}

// NullInt64Pointer converts a nullable message ordinal into the pointer
// shape SessionUsageBreakdownEntry and activity.UsageRow use.
func NullInt64Pointer(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	out := int(v.Int64)
	return &out
}

// UsageRowMessageOrdinal renders a nullable message ordinal in
// activity.UsageRow's COALESCE(message_ordinal, -1) convention.
func UsageRowMessageOrdinal(v sql.NullInt64) int64 {
	if !v.Valid {
		return -1
	}
	return v.Int64
}

func sqliteSessionUsageRowTokens(
	r usageScanRow,
) (inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok int) {
	if r.usageSource == "message" {
		return clampedUsageTokenCountersWithReasoning(r.tokenUsage())
	}
	inputTok, outputTok, cacheCrTok, cacheRdTok = UsageEventRowTokens(
		r.usageSource,
		r.inputTokens, r.outputTokens,
		r.cacheCreationInputTokens, r.cacheReadInputTokens,
	)
	return inputTok, outputTok, cacheCrTok, cacheRdTok, r.reasoningTokens
}

func sqliteSessionUsageRowLess(
	a, b sqliteSessionUsageOrderedRow,
	sessionOrder map[string]int,
) bool {
	if a.validTS && b.validTS {
		if !a.ts.Equal(b.ts) {
			return a.ts.Before(b.ts)
		}
	} else if a.validTS != b.validTS {
		return a.validTS
	}
	if ai, ok := sessionOrder[a.scan.sessionID]; ok {
		if bi, ok := sessionOrder[b.scan.sessionID]; ok && ai != bi {
			return ai < bi
		}
	}
	if a.scan.sessionID != b.scan.sessionID {
		return a.scan.sessionID < b.scan.sessionID
	}
	if a.ordinal != b.ordinal {
		return a.ordinal < b.ordinal
	}
	if a.scan.usageSource != b.scan.usageSource {
		return a.scan.usageSource < b.scan.usageSource
	}
	if a.scan.usageDedupKey != b.scan.usageDedupKey {
		return a.scan.usageDedupKey < b.scan.usageDedupKey
	}
	return !a.validTS && a.scan.ts < b.scan.ts
}

// activityReportSessions returns the candidate sessions whose window
// overlaps the exact range [rangeStartUTC, rangeEndUTC), plus their
// IDs. The ID set defines the scope for the activity and usage fetches.
// NULLIF guards the empty-string timestamp fallbacks SQLite stores so a
// session with an empty ended_at but a valid started_at still falls back
// correctly, matching the activity-expression convention elsewhere.
//
// The effective-end fallback for a session with no ended_at uses its
// latest message timestamp before started_at, so a still-open or
// partially-parsed session that began before the range but has messages
// inside it is not dropped. COALESCE short-circuits, so the correlated
// MAX subquery runs only for the rare sessions missing an ended_at.
// A terminal tool event can outlive ended_at metadata, so it independently
// keeps the session eligible when it reaches the report range.
func (db *DB) activityReportSessions(
	ctx context.Context, f AnalyticsFilter, rangeStartUTC, rangeEndUTC string,
) ([]activity.SessionMeta, []string, error) {
	return db.activityReportSessionsFrom(
		ctx, db.getReader(), f, rangeStartUTC, rangeEndUTC,
	)
}

func (db *DB) activityReportSessionsFrom(
	ctx context.Context,
	q sessionExportQuerier,
	f AnalyticsFilter,
	rangeStartUTC, rangeEndUTC string,
) ([]activity.SessionMeta, []string, error) {
	return db.activityReportSessionsFromWhere(ctx, q, f, rangeStartUTC, rangeEndUTC, false)
}

func activityLaunchedSQL() string {
	return `EXISTS (SELECT 1 FROM session_external_parents ep WHERE ep.session_id = s.id AND ep.parent_session_id = s.parent_session_id AND s.relationship_type = 'subagent' AND COALESCE(s.parser_parent_session_id, '') = '' AND NOT ` + spawnEdgeExistsSQL("s") + `)`
}

func (db *DB) activityReportSessionsFromWhere(ctx context.Context, q sessionExportQuerier, f AnalyticsFilter, rangeStartUTC, rangeEndUTC string, onlySubagents bool) ([]activity.SessionMeta, []string, error) {
	where, args := activityReportSessionSelectionWhere(f, rangeStartUTC, rangeEndUTC)
	launched := activityLaunchedSQL()
	if onlySubagents {
		where += " AND " + launched
	}

	// Each Title candidate is NULLIF'd independently (not a nested
	// COALESCE-then-NULLIF) so an empty display_name cannot mask a real
	// session_name.
	query := `SELECT
		s.id,
		COALESCE(NULLIF(s.display_name, ''), NULLIF(s.session_name, ''), ''),
		s.project,
		s.agent,
		s.machine,
		COALESCE(s.started_at, ''),
		COALESCE(s.ended_at, ''),
		s.is_automated,
		s.relationship_type = 'subagent',
		` + launched + `,
		CASE WHEN s.relationship_type = 'subagent' THEN COALESCE(s.parent_session_id, '') ELSE '' END
	FROM sessions s
	WHERE ` + where

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"querying activity report sessions: %w", err)
	}
	defer rows.Close()

	var sessions []activity.SessionMeta
	var ids []string
	for rows.Next() {
		var s activity.SessionMeta
		var explicitTitle string
		if err := rows.Scan(
			&s.SessionID, &explicitTitle, &s.Project, &s.Agent,
			&s.Machine, &s.StartedAt, &s.EndedAt, &s.IsAutomated, &s.IsSubagent, &s.IsLaunched, &s.ParentSessionID,
		); err != nil {
			return nil, nil, fmt.Errorf(
				"scanning activity report session: %w", err)
		}
		s = s.WithExplicitTitle(explicitTitle)
		sessions = append(sessions, s)
		ids = append(ids, s.SessionID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf(
			"iterating activity report sessions: %w", err)
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].SessionID < sessions[j].SessionID
	})
	ids = ids[:0]
	for _, session := range sessions {
		ids = append(ids, session.SessionID)
	}
	return sessions, ids, nil
}

func activityReportSessionSelectionWhere(
	f AnalyticsFilter,
	rangeStartUTC, rangeEndUTC string,
) (string, []any) {
	where, args := f.buildWhereWithDate("", false, "s.id")
	args = append(args, rangeStartUTC, rangeStartUTC, rangeEndUTC)
	return where + " AND " + activityReportSessionWindowPredicate(), args
}

func activityReportSessionWindowPredicate() string {
	return `(
		(
			COALESCE(NULLIF(s.ended_at, ''),
				(SELECT MAX(m.timestamp) FROM messages m
					WHERE m.session_id = s.id AND m.timestamp != ''),
				NULLIF(s.started_at, ''), s.created_at) >= ?
			OR EXISTS (
				SELECT 1 FROM tool_result_events tre
				WHERE tre.session_id = s.id
					AND tre.source = 'tool_execution'
					AND tre.status IN ('completed', 'errored')
					AND tre.timestamp IS NOT NULL
					AND tre.timestamp != ''
					AND agentsview_timestamp_unix_micro(tre.timestamp) IS NOT NULL
					AND tre.timestamp >= ?
			)
		)
		AND COALESCE(NULLIF(s.started_at, ''), s.created_at) < ?
	)`
}

func (db *DB) activityReportActivityFrom(
	ctx context.Context, q sessionExportQuerier, ids []string,
) ([]activity.ActivityEvent, error) {
	var out []activity.ActivityEvent
	if len(ids) == 0 {
		return out, nil
	}
	err := queryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		query := `SELECT session_id, ordinal, role,
			timestamp, model, source_type = 'usage_reply_boundary'
		FROM messages
		WHERE session_id IN ` + ph + `
			AND timestamp IS NOT NULL
			AND timestamp != ''
		ORDER BY session_id, ordinal`

		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf(
				"querying activity report activity: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var e activity.ActivityEvent
			if err := rows.Scan(
				&e.SessionID, &e.Ordinal, &e.Role,
				&e.Timestamp, &e.Model, &e.UsageBoundary,
			); err != nil {
				return fmt.Errorf(
					"scanning activity report activity: %w", err)
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		if a.Ordinal != b.Ordinal {
			return a.Ordinal < b.Ordinal
		}
		if a.Timestamp != b.Timestamp {
			return a.Timestamp < b.Timestamp
		}
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		return a.Model < b.Model
	})
	return out, nil
}

// activityReportCandidates returns adjacent timestamped-message pairs whose
// start can contribute to the report. The timestamp bound applies only to the
// start row; the correlated successor lookup preserves true ordinal adjacency
// and intentionally has no right timestamp bound.
func (db *DB) activityReportCandidates(
	ctx context.Context, ids []string, q activity.Query,
) ([]activity.IntervalCandidate, error) {
	var out []activity.IntervalCandidate
	err := db.activityReportCandidateSource(ids, q)(
		ctx, func(candidate activity.IntervalCandidate) error {
			out = append(out, candidate)
			return nil
		},
	)
	return out, err
}

// activityReportMessagesSQL reads the timestamped messages of the candidate
// sessions in transcript order. Pairing them in Go parses each timestamp once;
// correlated successor and prior-model lookups in SQL parsed it many times per
// pair through a Go callback. The last column marks messages that message
// counts include.
const activityReportMessagesSQL = `SELECT session_id, ordinal, role, timestamp, model,
	is_system = 0 AND source_subtype <> 'tool_result'
FROM messages INDEXED BY idx_messages_velocity
WHERE session_id IN (SELECT value FROM json_each(?))
	AND timestamp IS NOT NULL AND timestamp != ''
ORDER BY session_id, ordinal`

// activityCountedMessage is a user or assistant message that Activity message
// counts include, kept with its stored timestamp.
type activityCountedMessage struct {
	timestamp string
	user      bool
}

const activityReportTerminalCandidatesSQL = `WITH
	session_ids AS (
		SELECT value AS session_id FROM json_each(?)
	),
	terminal_events AS MATERIALIZED (
		SELECT tre.session_id, tre.tool_call_message_ordinal AS ordinal,
			tre.call_index, tre.event_index, tre.timestamp,
			agentsview_timestamp_unix_micro(tre.timestamp) AS ts_us
		FROM session_ids ids
		CROSS JOIN tool_result_events tre ON tre.session_id = ids.session_id
		WHERE tre.source = 'tool_execution'
			AND tre.status IN ('completed', 'errored')
			AND tre.timestamp IS NOT NULL
			AND tre.timestamp != ''
			AND agentsview_timestamp_unix_micro(tre.timestamp) IS NOT NULL
			AND agentsview_timestamp_unix_micro(tre.timestamp) >= ?
	),
	terminal_sessions AS (
		SELECT DISTINCT session_id FROM terminal_events
	),
	ordered_terminal AS (
		SELECT te.*,
			LEAD(te.ordinal) OVER terminal_order AS next_terminal_ordinal,
			LEAD(te.timestamp) OVER terminal_order AS next_terminal_timestamp,
			LEAD(te.ts_us) OVER terminal_order AS next_terminal_us
		FROM terminal_events te
		WINDOW terminal_order AS (
			PARTITION BY te.session_id
			ORDER BY te.ts_us,
				te.call_index, te.event_index
		)
	),
	terminal_with_message AS (
		SELECT ot.*, next_message.ordinal AS next_message_ordinal,
			next_message.timestamp AS next_message_timestamp,
			next_message.role AS next_message_role,
			next_message.model AS next_message_model,
			-- CASE, unlike OR, keeps SQLite from calling the timestamp
			-- function on a NULL.
			CASE
				WHEN ot.next_terminal_us IS NULL THEN 0
				WHEN next_message.timestamp IS NULL THEN 1
				ELSE ot.next_terminal_us <
					agentsview_timestamp_unix_micro(next_message.timestamp)
			END AS tool_closes
		FROM ordered_terminal ot
		LEFT JOIN messages next_message ON next_message.id = (
			SELECT next.id
			FROM messages next INDEXED BY idx_messages_velocity
			WHERE next.session_id = ot.session_id
				AND next.ordinal > ot.ordinal
				AND next.timestamp IS NOT NULL
				AND next.timestamp != ''
				AND agentsview_timestamp_unix_micro(next.timestamp) > ot.ts_us
			ORDER BY next.ordinal
			LIMIT 1
		)
	),
	last_messages AS (
		SELECT m.session_id, m.ordinal, m.timestamp,
			agentsview_timestamp_unix_micro(m.timestamp) AS ts_us
		FROM terminal_sessions ts
		JOIN messages m ON m.id = (
			SELECT latest.id
			FROM messages latest INDEXED BY idx_messages_velocity
			WHERE latest.session_id = ts.session_id
				AND latest.timestamp IS NOT NULL
				AND latest.timestamp != ''
				AND agentsview_timestamp_unix_micro(latest.timestamp) IS NOT NULL
			ORDER BY latest.ordinal DESC
			LIMIT 1
		)
	),
	first_tail_events AS (
		SELECT lm.session_id, lm.ordinal, lm.timestamp, lm.ts_us,
			te.call_index, te.event_index, te.timestamp AS terminal_timestamp,
			ROW_NUMBER() OVER (
				PARTITION BY lm.session_id
				ORDER BY te.ts_us, te.call_index, te.event_index
			) AS row_num
		FROM last_messages lm
		JOIN terminal_events te ON te.session_id = lm.session_id
		WHERE te.ts_us > lm.ts_us
	),
	candidates AS (
		SELECT twm.session_id, twm.ordinal AS start_ordinal,
			CASE WHEN twm.tool_closes THEN twm.next_terminal_ordinal ELSE twm.next_message_ordinal END AS end_ordinal,
			twm.timestamp AS start_timestamp, twm.ts_us AS start_us,
			CASE WHEN twm.tool_closes THEN twm.next_terminal_timestamp ELSE twm.next_message_timestamp END AS end_timestamp,
			CASE WHEN twm.tool_closes THEN 'tool' ELSE twm.next_message_role END AS closing_role,
			CASE WHEN twm.tool_closes THEN '' ELSE twm.next_message_model END AS closing_model,
			twm.call_index, twm.event_index
		FROM terminal_with_message twm

		UNION ALL

		SELECT fte.session_id, fte.ordinal, fte.ordinal,
			fte.timestamp, fte.ts_us, fte.terminal_timestamp, 'tool', '',
			fte.call_index, fte.event_index
		FROM first_tail_events fte
		WHERE fte.row_num = 1
	)
SELECT candidate.session_id, candidate.start_ordinal, candidate.end_ordinal,
	candidate.start_timestamp, candidate.end_timestamp,
	candidate.closing_role, candidate.closing_model,
	COALESCE((
		SELECT prior.model
		FROM messages prior INDEXED BY idx_messages_assistant_model
		WHERE prior.session_id = candidate.session_id
			AND prior.ordinal <= candidate.start_ordinal
			AND prior.role = 'assistant'
			AND prior.model != ''
		ORDER BY prior.ordinal DESC
		LIMIT 1
	), 'unknown')
FROM candidates candidate
WHERE candidate.end_timestamp IS NOT NULL
	AND candidate.start_us < ?
ORDER BY candidate.start_us, candidate.session_id, candidate.start_ordinal,
	candidate.call_index, candidate.event_index`

// activityReportCandidateSQL pairs the sessions' messages. When counted is set,
// it also receives each counted message whose time lies in the pairing window.
func (db *DB) activityReportCandidateSQL(
	ids []string, q activity.Query, counted func(string, activityCountedMessage),
) activity.CandidateSource {
	return func(ctx context.Context, yield func(activity.IntervalCandidate) error) error {
		terminal, pairs, err := db.readActivityCandidates(ctx, ids, q, counted)
		if err != nil {
			return err
		}
		sort.Slice(pairs, func(i, j int) bool {
			return activity.CandidateLess(pairs[i], pairs[j])
		})
		messageSource := func(ctx context.Context, yield func(activity.IntervalCandidate) error) error {
			for _, candidate := range pairs {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := yield(candidate); err != nil {
					return err
				}
			}
			return nil
		}
		return activity.MergeCandidateSlice(terminal, messageSource)(ctx, yield)
	}
}

// readActivityCandidates reads the sessions' terminal tool candidates, in
// candidate stream order, and pairs their messages, appending each
// session's pairs together. The two reads need no result of each other, so
// when a bulk-read slot is free the terminal read takes it and runs beside
// the message read. When counted is set, it receives each counted message
// whose time lies in the pairing window, from the message read only.
func (db *DB) readActivityCandidates(
	ctx context.Context, ids []string, q activity.Query, counted func(string, activityCountedMessage),
) (terminal, pairs []activity.IntervalCandidate, err error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, nil, fmt.Errorf("encoding activity report session IDs: %w", err)
	}
	encodedIDs := string(encoded)
	gapCap := time.Duration(q.GapCapSeconds) * time.Second
	lowerTime := q.RangeStart.Add(-gapCap).UTC()
	upperTime := q.EffectiveEnd.UTC()
	lower := lowerTime.UnixMicro()
	upper := upperTime.UnixMicro()
	readTerminal := func(ctx context.Context) (err error) {
		terminal, err = db.readActivityTerminalCandidates(ctx, encodedIDs, lower, upper)
		return err
	}
	readMessages := func(ctx context.Context) (err error) {
		pairs, err = db.readActivityMessagePairs(ctx, encodedIDs, lowerTime, upperTime, counted)
		return err
	}
	release, ok := db.tryAcquireBulkRead()
	if !ok {
		if err := readTerminal(ctx); err != nil {
			return nil, nil, err
		}
		if err := readMessages(ctx); err != nil {
			return nil, nil, err
		}
		return terminal, pairs, nil
	}
	g, readCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		defer release()
		return readTerminal(readCtx)
	})
	g.Go(func() error { return readMessages(readCtx) })
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	return terminal, pairs, nil
}

// readActivityTerminalCandidates reads the sessions' terminal tool
// candidates in candidate stream order.
func (db *DB) readActivityTerminalCandidates(
	ctx context.Context, encodedIDs string, lower, upper int64,
) ([]activity.IntervalCandidate, error) {
	rows, err := db.getReader().QueryContext(ctx, activityReportTerminalCandidatesSQL, encodedIDs, lower, upper)
	if err != nil {
		return nil, fmt.Errorf("querying activity report terminal candidates: %w", err)
	}
	defer rows.Close()
	var terminal []activity.IntervalCandidate
	for rows.Next() {
		var candidate activity.IntervalCandidate
		var start, end string
		if err := rows.Scan(
			&candidate.SessionID, &candidate.StartOrdinal,
			&candidate.EndOrdinal, &start, &end,
			&candidate.ClosingRole, &candidate.ClosingModel,
			&candidate.PriorModel,
		); err != nil {
			return nil, fmt.Errorf("scanning activity report candidate: %w", err)
		}
		candidate.Start, err = time.Parse(time.RFC3339Nano, start)
		if err != nil {
			return nil, fmt.Errorf("parsing activity candidate start: %w", err)
		}
		candidate.End, err = time.Parse(time.RFC3339Nano, end)
		if err != nil {
			return nil, fmt.Errorf("parsing activity candidate end: %w", err)
		}
		candidate.Start = candidate.Start.UTC()
		candidate.End = candidate.End.UTC()
		terminal = append(terminal, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return terminal, rows.Close()
}

// readActivityMessagePairs pairs the sessions' messages, one session at a
// time, so each session's pairs sit together in the result.
func (db *DB) readActivityMessagePairs(
	ctx context.Context, encodedIDs string, lowerTime, upperTime time.Time,
	counted func(string, activityCountedMessage),
) ([]activity.IntervalCandidate, error) {
	lower, upper := lowerTime.UnixMicro(), upperTime.UnixMicro()
	paddedLower := PaddedUTCBound(lowerTime.Format(time.RFC3339), -14)
	paddedUpper := PaddedUTCBound(upperTime.Format(time.RFC3339), 14)
	rows, err := db.getReader().QueryContext(ctx, activityReportMessagesSQL, encodedIDs)
	if err != nil {
		return nil, fmt.Errorf("querying activity report messages: %w", err)
	}
	defer rows.Close()
	var pairs []activity.IntervalCandidate
	var sessionID string
	var session []activity.TranscriptMessage
	// Scan targets live outside the loop: Scan takes their addresses,
	// so per-row variables would each escape to the heap.
	var id, timestamp string
	var m activity.TranscriptMessage
	var countable bool
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := rows.Scan(
			&id, &m.Ordinal, &m.Role, &timestamp, &m.Model, &countable,
		); err != nil {
			return nil, fmt.Errorf("scanning activity report message: %w", err)
		}
		if id != sessionID {
			pairs = activity.AppendTranscriptPairs(pairs, sessionID, session)
			sessionID, session = id, session[:0]
		}
		at, ok := ParseStoredTimestamp(timestamp)
		if !ok {
			continue
		}
		m.At = at.UTC()
		if counted != nil && countable &&
			(m.Role == "user" || m.Role == "assistant") &&
			!m.At.Before(lowerTime) && m.At.Before(upperTime) {
			counted(id, activityCountedMessage{timestamp, m.Role == "user"})
		}
		us := m.At.UnixMicro()
		m.Starts = us >= lower && us < upper &&
			timestamp >= paddedLower && timestamp < paddedUpper
		session = append(session, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return activity.AppendTranscriptPairs(pairs, sessionID, session), rows.Close()
}

// ActivityReportCandidateSource exposes the backend's mechanical pairing
// stream for cross-backend contract tests. Activity semantics remain in the
// shared aggregator.
func (db *DB) ActivityReportCandidateSource(
	ids []string, q activity.Query,
) activity.CandidateSource {
	return db.activityReportCandidateSource(ids, q)
}

// activityReportUsage selects complete snapshots across the padded range,
// then keeps rows attributed to the candidate sessions. Rows are ordered on
// parsed instants so mixed RFC3339 representations remain chronological.
// Reports read the same rows from the usage cache through
// activityReportCachedUsage; this raw-row path is the tests' oracle.
func (db *DB) activityReportUsage(
	ctx context.Context, ids []string, lowerBound, upperBound string, q activity.Query,
	collectRead bool,
) ([]activity.UsageRow, *export.PricingBlock, []string, error) {
	return db.activityReportUsageFrom(
		ctx, db.getReader(), ids, lowerBound, upperBound, q, collectRead,
	)
}

func (db *DB) activityReportUsageFrom(
	ctx context.Context,
	source sessionExportQuerier,
	ids []string,
	lowerBound, upperBound string,
	q activity.Query,
	collectRead bool,
) ([]activity.UsageRow, *export.PricingBlock, []string, error) {
	candidates, _, rateResolver, err := db.loadActivityReportUsageCandidatesFrom(
		ctx, source, ids, lowerBound, upperBound, false,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	sortActivityReportUsageCandidates(candidates)
	selection := make([]activity.UsageSelectionRow, len(candidates))
	var read []string
	if collectRead {
		read = make([]string, 0, len(candidates))
	}
	for i := range candidates {
		c := &candidates[i]
		r := &c.scan
		if collectRead {
			read = append(read, r.sessionID)
		}
		_, output, _, _, _ := dailyUsageRowTokens(*r)
		selection[i] = activity.UsageSelectionRow{SessionID: r.sessionID, MessageOrdinal: c.ordinal, Timestamp: c.ts, TimestampValid: c.validTS, OutputTokens: output, WebSearchRequests: usageRowWebSearchRequests(r.usageSource, r.tokenJSON), Agent: r.agent, ClaudeMessageID: r.claudeMessageID, ClaudeRequestID: r.claudeRequestID, SourceUUID: r.sourceUUID, UsageDedupKey: r.usageDedupKey}
	}
	mask, attribution, webSearchRequests, err := activity.SelectUsageSurvivorsForSessions(ctx, q.RangeStart, q.RangeEnd, q.EffectiveEnd, selection, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	rows, pricing, err := materializeActivityReportUsageCandidates(
		candidates, mask, attribution, webSearchRequests, rateResolver,
	)
	return rows, pricing, read, err
}

// activityReportUsageCandidate retains the scanned source fields until the
// survivor set is known. Pricing provenance is recorded only for survivors in
// the ordinary activity report, while reporting export can materialize every
// raw candidate and perform its one combined survivor pass later.
type activityReportUsageCandidate struct {
	scan    dailyUsageScanRow
	ts      time.Time
	validTS bool
	ordinal int64
}

func hasCopilotReportedCost(source string, cost sql.NullInt64) bool {
	return source == CopilotReportedCostSource && cost.Valid
}

func activityReportClaudePeerPredicate(candidateSessions string) string {
	return `m.claude_message_id != ''
		AND (m.claude_message_id, m.claude_request_id) IN (
			SELECT m.claude_message_id, m.claude_request_id
			FROM messages m
			JOIN sessions s ON s.id = m.session_id
			WHERE ` + usageMessageEligibility + `
				AND m.session_id IN ` + candidateSessions + `
				AND m.claude_message_id != ''
				AND COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') >= ?
				AND COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') <= ?
		)`
}

// usageRow builds the unpriced row on demand; keeping it on every candidate
// doubled the candidate set's memory.
func (c *activityReportUsageCandidate) usageRow() activity.UsageRow {
	r := &c.scan
	return activity.UsageRow{
		SessionID:       r.sessionID,
		SourceSessionID: r.sessionID,
		Model:           r.model,
		Timestamp:       r.ts,
		Project:         r.project,
		Machine:         r.machine,
		MessageOrdinal:  c.ordinal,
		UsageSource:     r.usageSource,
		Agent:           r.agent,
		ProviderID:      r.providerID,
		ClaudeMessageID: r.claudeMessageID,
		ClaudeRequestID: r.claudeRequestID,
		SourceUUID:      r.sourceUUID,
		UsageDedupKey:   r.usageDedupKey,
	}
}

func (db *DB) loadActivityReportUsageCandidatesFrom(
	ctx context.Context,
	source sessionExportQuerier,
	ids []string,
	lowerBound, upperBound string,
	restrictToIDs bool,
) ([]activityReportUsageCandidate, []export.EffectivePricingRow, *export.PricingResolver, error) {
	pricing, err := db.loadPricingMapFrom(ctx, source)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)
	candidates, err := db.queryActivityReportUsageCandidatesFrom(ctx, source, ids, lowerBound, upperBound, restrictToIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	return candidates, pricing, rateResolver, nil
}

func (db *DB) queryActivityReportUsageCandidatesFrom(
	ctx context.Context,
	source sessionExportQuerier,
	ids []string,
	lowerBound, upperBound string,
	restrictToIDs bool,
) ([]activityReportUsageCandidate, error) {
	if len(ids) == 0 {
		return []activityReportUsageCandidate{}, nil
	}

	// One bound JSON array names the candidate sessions, so the statement
	// shape and bind count do not depend on how many sessions the report
	// selected. Reporting export stops at the candidate rows because it
	// combines multiple candidate sets before selecting usage. Ordinary
	// reports also load the cross-session Claude peers whose snapshot keys
	// match a candidate row inside the bounds; those keys are derived in the
	// query instead of being round-tripped through Go.
	encodedIDs, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf(
			"encoding activity report session IDs: %w", err)
	}
	const candidateSessions = "(SELECT value FROM json_each(?))"
	rowsSQL := dailyUsageRowsSQLWithWhere(
		usageMessageEligibility+" AND m.session_id IN "+candidateSessions,
		usageEventEligibility+" AND ue.session_id IN "+candidateSessions,
	)
	args := []any{string(encodedIDs), string(encodedIDs)}
	if !restrictToIDs {
		// Keep candidate and peer reads separate so each can use its index.
		// Exclude candidate sessions here: UNION ALL must not load them twice.
		peerWhere := usageMessageEligibility + `
			AND m.session_id NOT IN ` + candidateSessions + `
			AND ` + activityReportClaudePeerPredicate(candidateSessions)
		rowsSQL += "\nUNION ALL\n" + fmt.Sprintf(
			dailyUsageMessageRowsSQLTemplate,
			"m.usage_output_tokens", "NULL AS usage_web_search_requests", "messages", peerWhere,
		)
		args = append(args, string(encodedIDs), string(encodedIDs), lowerBound, upperBound)
	}
	query := dailyUsageRowSelectFromRowsWithMachine(rowsSQL, true)
	// Reporting passes two empty bounds to load a selected session's full history.
	if !restrictToIDs || lowerBound != "" || upperBound != "" {
		args = append(args, lowerBound, upperBound)
		query += ` AND u.ts >= ? AND u.ts <= ?`
	}

	rows, err := source.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying activity report usage: %w", err)
	}
	defer rows.Close()

	candidates := []activityReportUsageCandidate{}
	for rows.Next() {
		r, scanErr := scanDailyUsageRowWithMachine(rows, true)
		if scanErr != nil {
			return nil, fmt.Errorf(
				"scanning activity report usage: %w", scanErr)
		}
		ord := int64(-1)
		if r.messageOrdinal.Valid {
			ord = r.messageOrdinal.Int64
		}
		parsedTS, tsErr := parseTimestamp(r.ts)
		candidates = append(candidates, activityReportUsageCandidate{
			ordinal: ord,
			scan:    r,
			ts:      parsedTS,
			validTS: tsErr == nil,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating activity report usage: %w", err)
	}
	return candidates, nil
}

// sortActivityReportUsageCandidates sorts stably. Candidates are large, and
// merge sort moves each one many times, so it sorts indexes and then moves
// every candidate once.
func sortActivityReportUsageCandidates(
	candidates []activityReportUsageCandidate,
) {
	order := make([]int, len(candidates))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int {
		if c := compareActivityReportUsageCandidates(&candidates[i], &candidates[j]); c != 0 {
			return c
		}
		return cmp.Compare(i, j)
	})
	// order[k] names the candidate that belongs at k. Follow each cycle,
	// marking finished positions with order[k] = k.
	for start := range order {
		if order[start] == start {
			continue
		}
		held := candidates[start]
		k := start
		for order[k] != start {
			next := order[k]
			candidates[k] = candidates[next]
			order[k] = k
			k = next
		}
		candidates[k] = held
		order[k] = k
	}
}

func compareActivityReportUsageCandidates(a, b *activityReportUsageCandidate) int {
	switch {
	case a.validTS && b.validTS:
		if c := a.ts.Compare(b.ts); c != 0 {
			return c
		}
	case a.validTS != b.validTS:
		if a.validTS {
			return -1
		}
		return 1
	default:
		if c := cmp.Compare(a.scan.ts, b.scan.ts); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(a.scan.sessionID, b.scan.sessionID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.ordinal, b.ordinal); c != 0 {
		return c
	}
	return compareDailyUsageSemantic(a.scan, b.scan)
}

func materializeActivityReportUsageCandidates(
	candidates []activityReportUsageCandidate,
	mask []bool,
	attribution []string,
	webSearchRequests []int,
	rateResolver *export.PricingResolver,
) ([]activity.UsageRow, *export.PricingBlock, error) {
	survivors := len(candidates)
	if mask != nil {
		survivors = 0
		for _, keep := range mask {
			if keep {
				survivors++
			}
		}
	}
	out := make([]activity.UsageRow, 0, survivors)
	for i := range candidates {
		if mask != nil && !mask[i] {
			continue
		}
		candidate := &candidates[i]
		inputTok, outputTok, cacheCrTok, cacheRdTok, _ := dailyUsageRowTokens(candidate.scan)
		costRow := candidate.scan
		var sessionCost *money.Money
		if hasCopilotReportedCost(candidate.scan.costSource, candidate.scan.cost) {
			v := money.Money{Microdollars: candidate.scan.cost.Int64}
			sessionCost = &v
			costRow.cost = sql.NullInt64{}
			rateResolver.RecordUnattributedReported()
		}
		costRow.cost = ReportedCostForPricing(costRow.cost, costRow.costStatus,
			catalogPricesAt(rateResolver, costRow.model, costRow.pricingTS))
		webSearches := usageRowWebSearchRequests(
			candidate.scan.usageSource, candidate.scan.tokenJSON)
		if webSearchRequests != nil {
			webSearches = webSearchRequests[i]
		}
		cost, priced, contributes, priceErr := sqliteActivityReportRowStatusWithWebSearchRequests(
			costRow, webSearches, rateResolver)
		if priceErr != nil {
			return nil, nil, priceErr
		}
		costSource := export.CostSourceComputed
		if costRow.cost.Valid {
			costSource = export.CostSourceReported
		}
		row := candidate.usageRow()
		if attribution != nil {
			row.SessionID = attribution[i]
		}
		row.InputTokens = inputTok
		row.OutputTokens = outputTok
		row.CacheCreationTokens = cacheCrTok
		row.CacheReadTokens = cacheRdTok
		row.WebSearchRequests = webSearches
		row.Cost = cost
		row.CostSource = costSource
		row.SessionCost = sessionCost
		row.Priced = priced
		row.Contributes = contributes
		out = append(out, row)
	}
	block, err := rateResolver.BuildBlock()
	if err != nil {
		return nil, nil, fmt.Errorf("building pricing block: %w", err)
	}
	return out, &block, nil
}

func compareDailyUsageSemantic(a, b dailyUsageScanRow) int {
	for _, compared := range []int{
		cmp.Compare(a.usageSource, b.usageSource),
		cmp.Compare(a.model, b.model),
		cmp.Compare(a.tokenJSON, b.tokenJSON),
		cmp.Compare(a.inputTokens, b.inputTokens),
		cmp.Compare(a.outputTokens, b.outputTokens),
		cmp.Compare(
			a.cacheCreationInputTokens,
			b.cacheCreationInputTokens,
		),
		cmp.Compare(a.cacheReadInputTokens, b.cacheReadInputTokens),
		cmp.Compare(a.reasoningTokens, b.reasoningTokens),
		compareNullInt64(a.cost, b.cost),
		cmp.Compare(a.costSource, b.costSource),
		cmp.Compare(a.claudeMessageID, b.claudeMessageID),
		cmp.Compare(a.claudeRequestID, b.claudeRequestID),
		cmp.Compare(a.sourceUUID, b.sourceUUID),
		cmp.Compare(a.usageDedupKey, b.usageDedupKey),
		cmp.Compare(a.project, b.project),
		cmp.Compare(a.agent, b.agent),
		cmp.Compare(a.machine, b.machine),
		compareNullInt64(a.messageOrdinal, b.messageOrdinal),
	} {
		if compared != 0 {
			return compared
		}
	}
	return 0
}

func compareNullInt64(a, b sql.NullInt64) int {
	if a.Valid != b.Valid {
		if !a.Valid {
			return -1
		}
		return 1
	}
	return cmp.Compare(a.Int64, b.Int64)
}

func sqliteActivityReportRowStatus(
	r dailyUsageScanRow, pricing *export.PricingResolver,
) (cost money.Money, priced, contributes bool, err error) {
	return sqliteActivityReportRowStatusWithWebSearchRequests(
		r, dailyUsageRowWebSearchRequests(r), pricing)
}

func sqliteActivityReportRowStatusWithWebSearchRequests(
	r dailyUsageScanRow, webSearches int, pricing *export.PricingResolver,
) (cost money.Money, priced, contributes bool, err error) {
	var tokens activityReportRowTokens
	tokens.reasoning = r.reasoningTokens
	if r.usageSource == "message" {
		parsed := usagefacts.ParseTokenUsage(r.tokenJSON)
		tokens.input, tokens.output, tokens.cacheCreation, tokens.cacheRead, tokens.reasoning = clampedUsageTokenCountersWithReasoning(parsed)
		tokens.cacheCreation1h = clampedCacheCreation1hTokens(parsed)
	} else {
		tokens.input, tokens.output, tokens.cacheCreation, tokens.cacheRead = UsageEventRowTokens(
			r.usageSource,
			r.inputTokens, r.outputTokens,
			r.cacheCreationInputTokens, r.cacheReadInputTokens)
	}
	return activityReportRowCost(
		r.model, r.pricingTS, r.providerID, r.cost,
		UsageRowIsRequestScoped(r.usageSource, r.messageOrdinal),
		tokens, webSearches, pricing)
}

// activityReportRowTokens holds one usage row's normalized token counters.
type activityReportRowTokens struct {
	input, output, reasoning, cacheCreation, cacheCreation1h, cacheRead int
}

// activityReportRowCost prices one Activity usage row from its normalized
// tokens, recording the lookup it used.
func activityReportRowCost(
	model, pricingTS, providerID string, reported sql.NullInt64,
	requestScoped bool, tokens activityReportRowTokens, webSearches int,
	pricing *export.PricingResolver,
) (cost money.Money, priced, contributes bool, err error) {
	pricedModel, lookup := pricing.ResolveAt(
		model, usageLookupModel(model, pricingTS),
		usagePricingTimestamp(pricingTS),
	)
	inTok, outTok, reasoningTok := tokens.input, tokens.output, tokens.reasoning
	crTok, cr1hTok, rdTok := tokens.cacheCreation, tokens.cacheCreation1h, tokens.cacheRead
	if reported.Valid {
		pricing.RecordResolvedReported(model, pricedModel, lookup)
		return money.Money{Microdollars: reported.Int64}, true, true, nil
	}
	if inTok == 0 && outTok == 0 && reasoningTok == 0 &&
		crTok == 0 && rdTok == 0 && webSearches == 0 {
		return money.Money{}, true, false, nil
	}
	if !lookup.OK {
		pricing.RecordResolvedComputed(model, pricedModel, lookup)
		fee, feeErr := export.WebSearchFee(webSearches)
		if feeErr != nil {
			return money.Money{}, false, false, feeErr
		}
		return fee, false, true, nil
	}
	pricedModel, lookup, err = pricing.ResolveBilledAt(
		providerID, model, usageLookupModel(model, pricingTS),
		usagePricingTimestamp(pricingTS))
	if err != nil {
		return money.Money{}, false, false, err
	}
	cost, err = lookup.Rates.CostForTokensScoped(
		requestScoped,
		inTok, outTok, reasoningTok, crTok, cr1hTok, rdTok)
	if err != nil {
		return money.Money{}, false, false,
			fmt.Errorf("pricing activity usage for model %q: %w", model, err)
	}
	cost, err = export.AddWebSearchFee(cost, webSearches)
	if err != nil {
		return money.Money{}, false, false,
			fmt.Errorf("pricing activity usage for model %q: %w", model, err)
	}
	RecordComputedUsagePricing(
		pricing,
		model,
		pricedModel,
		lookup,
		requestScoped,
		inTok,
		crTok,
		rdTok,
	)
	return cost, true, true, nil
}
