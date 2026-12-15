package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// HourlyUsageEntry holds aggregated token usage and cost for one local hour.
type HourlyUsageEntry struct {
	Start               string           `json:"start"`
	End                 string           `json:"end"`
	Date                string           `json:"date"`
	InputTokens         int              `json:"inputTokens"`
	OutputTokens        int              `json:"outputTokens"`
	CacheCreationTokens int              `json:"cacheCreationTokens"`
	CacheReadTokens     int              `json:"cacheReadTokens"`
	TotalCost           money.Money      `json:"totalCost"`
	AgentBreakdowns     []AgentBreakdown `json:"agentBreakdowns"`
}

// HourlyUsageResult is the response of GetHourlyUsage.
type HourlyUsageResult struct {
	SchemaVersion int                  `json:"schema_version,omitempty,omitzero"`
	Pricing       *export.PricingBlock `json:"pricing,omitempty"`
	Hourly        []HourlyUsageEntry   `json:"hourly"`
	Totals        UsageTotals          `json:"totals"`
}

func localHourBounds(ts time.Time, loc *time.Location) (start, end time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	local := ts.In(loc)
	zoneStart, zoneEnd := local.ZoneBounds()
	offset := time.Duration(local.Minute())*time.Minute + time.Duration(local.Second())*time.Second + time.Duration(local.Nanosecond())
	start = local.Add(-offset)
	if !zoneStart.IsZero() && start.Before(zoneStart) {
		start = zoneStart.In(loc)
	}
	remaining := time.Hour - time.Duration(start.Minute())*time.Minute - time.Duration(start.Second())*time.Second - time.Duration(start.Nanosecond())
	end = start.Add(remaining)
	if !zoneEnd.IsZero() && end.After(zoneEnd) {
		end = zoneEnd.In(loc)
	}
	return start, end
}

// LocalHourWindow returns the inclusive start and exclusive end of the local
// clock hour containing ts in loc, plus the local calendar date YYYY-MM-DD,
// clipped at UTC-offset transitions so 30-minute and 60-minute DST shifts
// produce contiguous, non-overlapping windows.
func LocalHourWindow(ts time.Time, loc *time.Location) (start, end time.Time, date string) {
	start, end = localHourBounds(ts, loc)
	return start, end, start.Format(time.DateOnly)
}

type hourlyUsageKey struct {
	hourStartUnix int64
	agent         string
}

type hourlyWindowMeta struct{ start, end, date string }

type hourlySessionCost struct {
	hourlyEstimated map[usageCostAllocationKey]map[hourlyUsageKey]money.Money
	authoritative   *money.Money
}

// HourlyUsageBuilder accumulates deduplicated, priced usage rows into DST-safe
// hourly buckets with two-stage authoritative session cost allocation.
// SQLite, PostgreSQL, and ClickHouse share it for identical semantics.
type HourlyUsageBuilder struct {
	loc              *time.Location
	useAuthoritative bool
	hours            map[int64]hourlyWindowMeta
	byHour           map[int64]map[string]usageDailyFactsBucket
	sessionCosts     map[string]hourlySessionCost
	totalSavings     money.Money
}

// NewHourlyUsageBuilder starts an hourly aggregation for loc.
func NewHourlyUsageBuilder(loc *time.Location, useAuthoritative bool) *HourlyUsageBuilder {
	if loc == nil {
		loc = time.UTC
	}
	return &HourlyUsageBuilder{
		loc:              loc,
		useAuthoritative: useAuthoritative,
		hours:            make(map[int64]hourlyWindowMeta),
		byHour:           make(map[int64]map[string]usageDailyFactsBucket),
		sessionCosts:     make(map[string]hourlySessionCost),
	}
}

func (b *HourlyUsageBuilder) addBucketCost(key hourlyUsageKey, cost money.Money) error {
	agents := b.byHour[key.hourStartUnix]
	bucket, ok := agents[key.agent]
	if !ok {
		return errors.New("hourly usage cost has no token bucket")
	}
	var err error
	if bucket.cost, err = money.Add(bucket.cost, cost); err != nil {
		return fmt.Errorf("summing hourly usage cost: %w", err)
	}
	agents[key.agent] = bucket
	return nil
}

// Add records one priced usage contribution at ts. Passing an empty sessionID
// when a session has no authoritative cost folds directly into the hourly
// bucket without allocating per-session cost maps.
func (b *HourlyUsageBuilder) Add(
	sessionID, project, agent, machine, model, providerID string, ts time.Time,
	inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens int,
	cost, savings money.Money, authoritative *money.Money,
) error {
	start, end := localHourBounds(ts, b.loc)
	hourKey := start.Unix()
	meta, ok := b.hours[hourKey]
	if !ok {
		meta = hourlyWindowMeta{start.Format(time.RFC3339), end.Format(time.RFC3339), start.Format(time.DateOnly)}
		b.hours[hourKey] = meta
	}
	agents := b.byHour[hourKey]
	if agents == nil {
		agents = make(map[string]usageDailyFactsBucket)
		b.byHour[hourKey] = agents
	}
	bucket := agents[agent]
	bucket.input += inputTokens
	bucket.output += outputTokens
	bucket.cacheWrite += cacheCreationTokens
	bucket.cacheRead += cacheReadTokens

	var err error
	if !b.useAuthoritative || sessionID == "" {
		if bucket.cost, err = money.Add(bucket.cost, cost); err != nil {
			return fmt.Errorf("summing hourly usage cost: %w", err)
		}
	} else {
		key := hourlyUsageKey{hourKey, agent}
		dk := usageCostAllocationKey{date: meta.date, project: project, agent: agent, machine: machine, model: model, providerID: providerID}
		sc := b.sessionCosts[sessionID]
		if sc.hourlyEstimated == nil {
			sc.hourlyEstimated = make(map[usageCostAllocationKey]map[hourlyUsageKey]money.Money)
		}
		byHour := sc.hourlyEstimated[dk]
		if byHour == nil {
			byHour = make(map[hourlyUsageKey]money.Money)
			sc.hourlyEstimated[dk] = byHour
		}
		if byHour[key], err = money.Add(byHour[key], cost); err != nil {
			return fmt.Errorf("summing hourly usage session cost: %w", err)
		}
		if authoritative != nil {
			sc.authoritative = new(*authoritative)
		}
		b.sessionCosts[sessionID] = sc
	}
	agents[agent] = bucket
	if b.totalSavings, err = money.Add(b.totalSavings, savings); err != nil {
		return fmt.Errorf("summing hourly usage cache savings: %w", err)
	}
	return nil
}

func (b *HourlyUsageBuilder) allocateSession(ctx context.Context, sc hourlySessionCost, resolver *export.PricingResolver) error {
	if sc.authoritative == nil {
		for _, hourMap := range sc.hourlyEstimated {
			for key, cost := range hourMap {
				if err := b.addBucketCost(key, cost); err != nil {
					return err
				}
			}
		}
		return nil
	}
	// Allocate across daily groups first (matching GetDailyUsage), then divide
	// each daily allocation across its hours so hourly sums match daily totals.
	dailyEstimated := make(map[usageCostAllocationKey]money.Money, len(sc.hourlyEstimated))
	for dk, hourMap := range sc.hourlyEstimated {
		var sum money.Money
		for _, cost := range hourMap {
			var err error
			if sum, err = money.Add(sum, cost); err != nil {
				return fmt.Errorf("summing hourly usage daily session cost: %w", err)
			}
		}
		dailyEstimated[dk] = sum
	}
	dailyKeys := sortedUsageCostAllocationKeys(dailyEstimated)
	dailyWeights := make([]money.Money, len(dailyKeys))
	for i, dk := range dailyKeys {
		dailyWeights[i] = dailyEstimated[dk]
	}
	dailyCosts, err := export.AllocateCostByWeightContext(ctx, *sc.authoritative, dailyWeights)
	if err != nil {
		return err
	}
	if resolver != nil {
		resolver.RecordUnattributedReported()
	}
	for i, dk := range dailyKeys {
		hourMap := sc.hourlyEstimated[dk]
		hourKeys := slices.SortedFunc(maps.Keys(hourMap), func(a, b hourlyUsageKey) int {
			return cmp.Or(cmp.Compare(a.hourStartUnix, b.hourStartUnix), cmp.Compare(a.agent, b.agent))
		})
		hourWeights := make([]money.Money, len(hourKeys))
		for j, hk := range hourKeys {
			hourWeights[j] = hourMap[hk]
		}
		hourCosts, err := export.AllocateCostByWeightContext(ctx, dailyCosts[i], hourWeights)
		if err != nil {
			return err
		}
		for j, hk := range hourKeys {
			if err := b.addBucketCost(hk, hourCosts[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Build allocates authoritative session costs, folds per-hour agent breakdowns,
// and emits chronologically sorted hourly entries with range totals.
func (b *HourlyUsageBuilder) Build(ctx context.Context, resolver *export.PricingResolver) (HourlyUsageResult, error) {
	for _, sessionID := range slices.Sorted(maps.Keys(b.sessionCosts)) {
		if err := b.allocateSession(ctx, b.sessionCosts[sessionID], resolver); err != nil {
			return HourlyUsageResult{}, err
		}
	}
	hourKeys := slices.Sorted(maps.Keys(b.byHour))
	hourly := make([]HourlyUsageEntry, 0, len(hourKeys))
	totals := UsageTotals{CacheSavings: b.totalSavings}
	for _, hourKey := range hourKeys {
		meta := b.hours[hourKey]
		entry := HourlyUsageEntry{Start: meta.start, End: meta.end, Date: meta.date, AgentBreakdowns: usageDailyAgentBreakdowns(b.byHour[hourKey])}
		for _, ab := range entry.AgentBreakdowns {
			entry.InputTokens += ab.InputTokens
			entry.OutputTokens += ab.OutputTokens
			entry.CacheCreationTokens += ab.CacheCreationTokens
			entry.CacheReadTokens += ab.CacheReadTokens
			var err error
			if entry.TotalCost, err = money.Add(entry.TotalCost, ab.Cost); err != nil {
				return HourlyUsageResult{}, fmt.Errorf("summing hourly entry cost: %w", err)
			}
			totals.CopilotAICredits += AICreditsFromCost(ab.Agent, ab.Cost)
		}
		var err error
		if totals.TotalCost, err = money.Add(totals.TotalCost, entry.TotalCost); err != nil {
			return HourlyUsageResult{}, fmt.Errorf("summing hourly total cost: %w", err)
		}
		totals.InputTokens += entry.InputTokens
		totals.OutputTokens += entry.OutputTokens
		totals.CacheCreationTokens += entry.CacheCreationTokens
		totals.CacheReadTokens += entry.CacheReadTokens
		hourly = append(hourly, entry)
	}
	result := HourlyUsageResult{SchemaVersion: export.UsageDailySchemaVersion, Hourly: hourly, Totals: totals}
	if resolver != nil {
		block, err := resolver.BuildBlock()
		if err != nil {
			return HourlyUsageResult{}, fmt.Errorf("building hourly usage pricing block: %w", err)
		}
		result.Pricing = &block
	}
	return result, nil
}

// GetHourlyUsage serves exact hourly usage from the usage cache without
// scanning the archive's messages table on warm reads.
func (db *DB) GetHourlyUsage(ctx context.Context, filter UsageFilter) (HourlyUsageResult, error) {
	return db.getHourlyUsageUncached(ctx, filter)
}

func (db *DB) getHourlyUsageUncached(ctx context.Context, filter UsageFilter) (HourlyUsageResult, error) {
	kind := usageQueryKindToken
	if filter.ActiveSince == "" && filter.Termination == "" {
		kind = usageQueryKindDayTotals
	}
	var facts []usageRollupFact
	var sessions map[string]*usageQuerySession
	snapshot, resolver, err := db.runUsageCacheWindow(ctx, filter, kind, true, "",
		func(cache *usageCache, prepared usagePreparedWindow, resolver *export.PricingResolver) (usageQuerySnapshot, bool, error) {
			return cache.readHourlyUsageFacts(ctx, prepared, filter, resolver, &facts, &sessions)
		},
	)
	if err != nil {
		return HourlyUsageResult{}, err
	}
	return aggregateHourlyUsageFacts(ctx, facts, sessions, snapshot, filter, resolver)
}

func (cache *usageCache) readHourlyUsageFacts(
	ctx context.Context, prepared usagePreparedWindow, filter UsageFilter,
	resolver *export.PricingResolver,
	outFacts *[]usageRollupFact, outSessions *map[string]*usageQuerySession,
) (usageQuerySnapshot, bool, error) {
	*outFacts = nil
	*outSessions = make(map[string]*usageQuerySession)
	return cache.withVerifiedUsageRead(ctx, prepared, filter, resolver,
		func(conn *sql.Conn, timezoneID int64, snapshot *usageQuerySnapshot) error {
			from, to := usageRollupDateBounds(*snapshot)
			useCachedMeta := prepared.journaled && prepared.kind == usageQueryKindDayTotals
			var sessions map[string]*usageQuerySession
			if !useCachedMeta {
				sessions = usageRollupSessionMap(*snapshot)
			}
			sessions, candidateIDs, expectedFactRevs, err := readHourlyWindowSessions(ctx, conn, timezoneID, from, to, filter, sessions)
			if err != nil {
				return err
			}
			minPadMs, maxPadMs, hasPadBounds := hourlyPaddedMillisBounds(from, to, snapshot.location)
			var facts []usageRollupFact
			if len(candidateIDs) > 0 {
				if facts, err = readHourlySessionFacts(ctx, conn, candidateIDs, expectedFactRevs, sessions, snapshot.location, minPadMs, maxPadMs, hasPadBounds); err != nil {
					return err
				}
			}
			if snapshot.CursorHighWater > 0 && usageCursorIncluded(filter) {
				cursorFacts, err := readHourlyCursorFacts(ctx, conn, *snapshot, minPadMs, maxPadMs, hasPadBounds)
				if err != nil {
					return err
				}
				facts = append(facts, cursorFacts...)
			}
			*outFacts, *outSessions = facts, sessions
			return nil
		},
	)
}

func hourlyPaddedMillisBounds(from, to string, loc *time.Location) (minMs, maxMs int64, ok bool) {
	if from == "" && to == "" {
		return 0, 0, false
	}
	if loc == nil {
		loc = time.UTC
	}
	const pad = 24 * time.Hour
	if t, err := time.ParseInLocation(time.DateOnly, from, loc); from != "" && err == nil {
		minMs, ok = t.Add(-pad).UnixMilli(), true
	}
	if t, err := time.ParseInLocation(time.DateOnly, to, loc); to != "" && err == nil {
		maxMs, ok = t.AddDate(0, 0, 1).Add(pad).UnixMilli(), true
	}
	return minMs, maxMs, ok
}

func hourlyDatePred(b *QueryBuilder, from, to string) string {
	cond := "1=1"
	if from != "" {
		cond += ` AND local_date>=` + b.Add(from)
	}
	if to != "" {
		cond += ` AND local_date<=` + b.Add(to)
	}
	return cond
}

// readHourlyWindowSessions discovers candidate sessions in [from, to]. When
// presetSessions is nil (journaled day-totals path), session metadata and
// PassesFilter are read from usage_rollup_installs; otherwise presetSessions
// supplies archive-evaluated metadata and filter results.
func readHourlyWindowSessions(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	from, to string, filter UsageFilter, presetSessions map[string]*usageQuerySession,
) (map[string]*usageQuerySession, []string, map[string]int64, error) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	fromCache := presetSessions == nil
	var passing string
	if fromCache {
		if passing = strings.Join(BuildUsageSessionFilter(filter, b, ""), " AND "); passing == "" {
			passing = "1=1"
		}
	}
	selectCols := `s.session_id, s.fact_install_revision`
	if fromCache {
		selectCols = `s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at, s.git_branch, s.fact_install_revision, (` + passing + `)`
	}
	var query string
	if from != "" || to != "" {
		dailyCond, excCond := hourlyDatePred(b, from, to), hourlyDatePred(b, from, to)
		tzArg := b.Add(timezoneID)
		where := `s.timezone_id = ` + tzArg
		if fromCache {
			if wp := strings.Join(BuildUsageSessionFilter(filter, b, ""), " AND "); wp != "" {
				where += ` AND (w.is_exc = 1 OR (` + wp + `))`
			}
		}
		query = `SELECT ` + selectCols + `
			FROM (
				SELECT rollup_install_id, 0 AS is_exc FROM usage_daily_rollups WHERE ` + dailyCond + `
				UNION ALL
				SELECT rollup_install_id, 1 AS is_exc FROM usage_rollup_exceptions WHERE ` + excCond + `
			) w
			JOIN (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s ON s.id = w.rollup_install_id
			WHERE ` + where + ` GROUP BY s.id`
	} else {
		query = `SELECT ` + selectCols + ` FROM (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s WHERE s.timezone_id = ` + b.Add(timezoneID)
	}
	rows, err := conn.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	sessions := presetSessions
	if fromCache {
		sessions = make(map[string]*usageQuerySession)
	}
	expectedFactRevs := make(map[string]int64)
	var candidateIDs []string
	for rows.Next() {
		var id string
		var factRev int64
		if fromCache {
			s := &usageQuerySession{}
			if err := rows.Scan(&s.ID, &s.Project, &s.Agent, &s.Machine, &s.StartedAt, &s.GitBranch, &factRev, &s.PassesFilter); err != nil {
				return nil, nil, nil, err
			}
			if s.ID == usageRollupCursorSessionID {
				continue
			}
			if millis, _, _ := usagefacts.ParseTimestamp(s.StartedAt); millis != nil {
				s.StartedAtMillis = millis
				s.StartedAtNanos = usagefacts.ParseTimestampNanos(s.StartedAt)
			}
			sessions[s.ID], id = s, s.ID
		} else {
			if err := rows.Scan(&id, &factRev); err != nil {
				return nil, nil, nil, err
			}
			if id == usageRollupCursorSessionID {
				continue
			}
			if _, ok := sessions[id]; !ok {
				continue
			}
		}
		expectedFactRevs[id] = factRev
		candidateIDs = append(candidateIDs, id)
	}
	return sessions, candidateIDs, expectedFactRevs, rows.Err()
}

func verifyHourlyCandidateFactRevisions(
	ctx context.Context, conn *sql.Conn, encodedIDs string, expectedFactRevs map[string]int64,
) error {
	rows, err := conn.QueryContext(ctx, `SELECT ids.value, cs.install_revision
		FROM json_each(?) ids
		LEFT JOIN usage_cached_sessions cs ON cs.session_id = ids.value`, encodedIDs)
	if err != nil {
		return fmt.Errorf("verifying hourly usage fact revisions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sessionID string
		var rev sql.NullInt64
		if err := rows.Scan(&sessionID, &rev); err != nil {
			return fmt.Errorf("scanning hourly usage fact revision: %w", err)
		}
		if expected, ok := expectedFactRevs[sessionID]; !ok || !rev.Valid || rev.Int64 != expected {
			return fmt.Errorf("%w: cached facts changed for session %s", errUsageCacheSourceChanged, sessionID)
		}
	}
	return rows.Err()
}

func readHourlySessionFacts(
	ctx context.Context, conn *sql.Conn,
	candidateIDs []string, expectedFactRevs map[string]int64,
	sessions map[string]*usageQuerySession,
	loc *time.Location, minPadMs, maxPadMs int64, hasPadBounds bool,
) ([]usageRollupFact, error) {
	encoded, err := json.Marshal(candidateIDs)
	if err != nil {
		return nil, fmt.Errorf("encoding hourly usage session IDs: %w", err)
	}
	if err := verifyHourlyCandidateFactRevisions(ctx, conn, string(encoded), expectedFactRevs); err != nil {
		return nil, err
	}
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	idsArg := b.Add(string(encoded))
	where := `f.token_eligible = 1`
	if hasPadBounds {
		var timeConds []string
		if minPadMs != 0 {
			timeConds = append(timeConds, `f.timestamp_ms >= `+b.Add(minPadMs))
		}
		if maxPadMs != 0 {
			timeConds = append(timeConds, `f.timestamp_ms < `+b.Add(maxPadMs))
		}
		if len(timeConds) > 0 {
			where += ` AND (f.uses_session_start = 1 OR f.timestamp_ms IS NULL OR (` + strings.Join(timeConds, " AND ") + `))`
		}
	}
	rows, err := conn.QueryContext(ctx, `SELECT `+usageFactSelectCols+`
		FROM json_each(`+idsArg+`) ids
		CROSS JOIN usage_cached_sessions cs ON cs.session_id = ids.value
		CROSS JOIN usage_facts f ON f.cached_session_id = cs.id
		WHERE `+where+` ORDER BY f.cached_session_id, f.fact_index`, b.Args()...)
	if err != nil {
		return nil, fmt.Errorf("querying hourly usage facts: %w", err)
	}
	defer rows.Close()
	var facts []usageRollupFact
	for rows.Next() {
		item, err := scanUsageRollupFactRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning hourly usage fact: %w", err)
		}
		session := sessions[item.SourceSessionID]
		if session == nil {
			continue
		}
		bindUsageRollupFactSession(&item, *session)
		item.LocalDate = usageRollupLocalDate(item, loc)
		facts = append(facts, item)
	}
	return facts, rows.Err()
}

func buildHourlyCursorFactsSQL(snapshot usageQuerySnapshot, minPadMs, maxPadMs int64, hasPadBounds bool) (string, []any) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	hwPred := func() string {
		if snapshot.exactAccountRevision {
			return ""
		}
		return `source_id <= ` + b.Add(snapshot.CursorHighWater)
	}
	if !hasPadBounds || (minPadMs == 0 && maxPadMs == 0) {
		where := hwPred()
		if where == "" {
			where = `1=1`
		}
		return `SELECT ` + cursorFactSelectCols + ` FROM cursor_usage_facts WHERE ` + where + ` ORDER BY source_id`, b.Args()
	}
	// Separate the timestamp-ranged and NULL branches via UNION ALL so SQLite
	// seeks cursor_usage_facts_timestamp on both instead of scanning all rows.
	var rangeConds []string
	if minPadMs != 0 {
		rangeConds = append(rangeConds, `timestamp_ms >= `+b.Add(minPadMs))
	}
	if maxPadMs != 0 {
		rangeConds = append(rangeConds, `timestamp_ms < `+b.Add(maxPadMs))
	}
	if hw := hwPred(); hw != "" {
		rangeConds = append(rangeConds, hw)
	}
	nullWhere := `timestamp_ms IS NULL`
	if hw := hwPred(); hw != "" {
		nullWhere += ` AND ` + hw
	}
	return `SELECT ` + cursorFactSelectCols + ` FROM cursor_usage_facts WHERE ` + strings.Join(rangeConds, " AND ") + `
		UNION ALL
		SELECT ` + cursorFactSelectCols + ` FROM cursor_usage_facts WHERE ` + nullWhere, b.Args()
}

func readHourlyCursorFacts(
	ctx context.Context, conn *sql.Conn, snapshot usageQuerySnapshot,
	minPadMs, maxPadMs int64, hasPadBounds bool,
) ([]usageRollupFact, error) {
	query, args := buildHourlyCursorFactsSQL(snapshot, minPadMs, maxPadMs, hasPadBounds)
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying hourly cursor usage facts: %w", err)
	}
	defer rows.Close()
	var facts []usageRollupFact
	for rows.Next() {
		fact, err := scanCursorUsageFactRow(rows, snapshot.location)
		if err != nil {
			return nil, fmt.Errorf("scanning hourly cursor usage fact: %w", err)
		}
		facts = append(facts, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(facts, func(a, b usageRollupFact) int { return cmp.Compare(a.FactIndex, b.FactIndex) })
	return facts, nil
}

func aggregateHourlyUsageFacts(
	ctx context.Context, facts []usageRollupFact,
	sessions map[string]*usageQuerySession, snapshot usageQuerySnapshot,
	filter UsageFilter, resolver *export.PricingResolver,
) (HourlyUsageResult, error) {
	useAuthoritative := !filter.HasModelFilter()
	builder := NewHourlyUsageBuilder(snapshot.location, useAuthoritative)
	// Restrict to the requested local dates before deduplication so cross-midnight
	// snapshots match GetDailyUsage while still attributing before owner filters.
	if from, to := usageRollupDateBounds(snapshot); from != "" || to != "" {
		inWindow := facts[:0]
		for _, fact := range facts {
			if (from == "" || (fact.LocalDate != "" && fact.LocalDate >= from)) &&
				(to == "" || (fact.LocalDate != "" && fact.LocalDate <= to)) {
				inWindow = append(inWindow, fact)
			}
		}
		facts = inWindow
	}
	if len(facts) == 0 {
		return builder.Build(ctx, resolver)
	}
	plain, general, _ := rankUsageRollupSnapshots(facts)
	plain = filterUsageRollupOwners(plain, sessions, filter)
	general = deduplicateUsageRollupGeneral(filterUsageRollupOwners(general, sessions, filter), sessions, nil, snapshot.MissingTimestampsLast)
	survivors := plain
	if len(plain) == 0 {
		survivors = general
	} else if len(general) > 0 {
		survivors = slices.Concat(plain, general)
	}

	rateMemo := newUsageRateMemo(resolver)
	// Resolve winning authoritative session costs upfront so ordinary sessions
	// fold directly into hourly buckets without per-session allocation maps.
	type authoritativeCandidate struct {
		fact usageRollupFact
		cost money.Money
	}
	var authoritative map[string]authoritativeCandidate
	if useAuthoritative {
		orderAuth := usageFactTimestampOrder(snapshot.MissingTimestampsLast, compareUsageAuthoritativeOrder)
		for _, fact := range survivors {
			if !usageFactHasAuthoritativeCost(fact) {
				continue
			}
			if _, ok := hourlyUsageFactTime(fact); !ok {
				continue
			}
			if authoritative == nil {
				authoritative = make(map[string]authoritativeCandidate)
			}
			cost := money.Money{Microdollars: *fact.Fact.ReportedCostMicrodollars}
			if candidate, exists := authoritative[fact.AttributionSessionID]; !exists || orderAuth(candidate.fact, fact) < 0 {
				authoritative[fact.AttributionSessionID] = authoritativeCandidate{fact: fact, cost: cost}
			}
		}
	}
	for _, fact := range survivors {
		ts, ok := hourlyUsageFactTime(fact)
		if !ok {
			continue
		}
		priced, err := priceUsageFactWithMemo(usagePriceInput{
			Fact: fact.Fact, Timestamp: fact.Fact.RawTimestamp, ReportedModel: fact.Model, ProviderID: fact.Fact.ProviderID,
		}, resolver, rateMemo)
		if err != nil {
			return HourlyUsageResult{}, err
		}
		if err := recordHourlyFactPricing(resolver, fact, priced, rateMemo); err != nil {
			return HourlyUsageResult{}, err
		}
		var trackSessionID, project, machine string
		var auth *money.Money
		if candidate, isAuth := authoritative[fact.AttributionSessionID]; isAuth {
			trackSessionID = fact.AttributionSessionID
			auth = new(candidate.cost)
			if session := sessions[fact.AttributionSessionID]; session != nil {
				project, machine = session.Project, session.Machine
			}
		}
		if err := builder.Add(
			trackSessionID, project, fact.Agent, machine, fact.Model, fact.Fact.ProviderID, ts,
			int(fact.Fact.InputTokens), int(fact.Fact.OutputTokens),
			int(fact.Fact.CacheCreationTokens), int(fact.Fact.CacheReadTokens),
			priced.Cost, priced.Savings, auth,
		); err != nil {
			return HourlyUsageResult{}, err
		}
	}
	return builder.Build(ctx, resolver)
}

func hourlyUsageFactTime(fact usageRollupFact) (time.Time, bool) {
	if fact.EffectiveMillis != nil {
		ts := time.UnixMilli(*fact.EffectiveMillis)
		if fact.EffectiveNanos != nil {
			ts = ts.Add(time.Duration(*fact.EffectiveNanos))
		}
		return ts, true
	}
	if ts, err := time.Parse(time.RFC3339Nano, fact.DedupTimestamp); fact.DedupTimestamp != "" && err == nil {
		return ts, true
	}
	return time.Time{}, false
}

func recordHourlyFactPricing(resolver *export.PricingResolver, fact usageRollupFact, priced usagePriceResult, memo *usageRateMemo) error {
	if resolver == nil {
		return nil
	}
	rate, _ := memo.resolve(fact.Fact.ProviderID, fact.Model, fact.Fact.RawTimestamp)
	if priced.Reported > 0 {
		resolver.RecordResolvedCounts(fact.Model, priced.PricedModel, rate.Catalog, priced.Reported, 0, 0, nil)
	}
	requestCount := priced.ComputedRequest
	if priced.BandThreshold == nil {
		requestCount = priced.BaseRequest
	}
	if priced.ComputedAggregate == 0 && requestCount == 0 {
		return nil
	}
	if rate.BilledErr != nil {
		return fmt.Errorf("resolving billed pricing for model %q: %w", fact.Model, rate.BilledErr)
	}
	resolver.RecordResolvedCounts(fact.Model, priced.PricedModel, rate.Billed, 0, requestCount, priced.ComputedAggregate, priced.BandThreshold)
	return nil
}
