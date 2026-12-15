package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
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

// LocalHourWindow returns the inclusive start and exclusive end of the local
// clock hour containing ts in loc, plus the local calendar date YYYY-MM-DD.
// Boundaries are clipped at UTC-offset transitions so 30-minute DST shifts
// (such as Australia/Lord_Howe), whole-hour DST transitions, and non-integer
// fixed offsets all produce contiguous, non-overlapping local windows.
func localHourBounds(ts time.Time, loc *time.Location) (start, end time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	local := ts.In(loc)
	zoneStart, zoneEnd := local.ZoneBounds()
	offset := time.Duration(local.Minute())*time.Minute +
		time.Duration(local.Second())*time.Second +
		time.Duration(local.Nanosecond())
	start = local.Add(-offset)
	if !zoneStart.IsZero() && start.Before(zoneStart) {
		start = zoneStart.In(loc)
	}
	remaining := time.Hour -
		time.Duration(start.Minute())*time.Minute -
		time.Duration(start.Second())*time.Second -
		time.Duration(start.Nanosecond())
	end = start.Add(remaining)
	if !zoneEnd.IsZero() && end.After(zoneEnd) {
		end = zoneEnd.In(loc)
	}
	return start, end
}

func LocalHourWindow(ts time.Time, loc *time.Location) (start, end time.Time, date string) {
	start, end = localHourBounds(ts, loc)
	return start, end, start.Format(time.DateOnly)
}

type hourlyUsageKey struct {
	hourStartUnix int64
	agent         string
}

type hourlyWindowMeta struct {
	start string
	end   string
	date  string
}

type hourlySessionCost struct {
	dailyEstimated  map[usageCostAllocationKey]money.Money
	hourlyEstimated map[usageCostAllocationKey]map[hourlyUsageKey]money.Money
	authoritative   *money.Money
}

// HourlyUsageBuilder accumulates deduplicated, priced usage rows into DST-safe
// hourly buckets with authoritative session cost allocation and range totals.
// SQLite, PostgreSQL, and ClickHouse share it so hourly aggregation semantics
// stay identical across backends.
type HourlyUsageBuilder struct {
	loc              *time.Location
	useAuthoritative bool
	hours            map[int64]hourlyWindowMeta
	accum            map[hourlyUsageKey]*usageDailyFactsBucket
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
		accum:            make(map[hourlyUsageKey]*usageDailyFactsBucket),
		sessionCosts:     make(map[string]hourlySessionCost),
	}
}

// Add records one priced usage contribution at ts. Callers that handle
// authoritative session totals pass the session's latest authoritative cost
// (or call SetAuthoritativeSessionCost separately). Passing an empty sessionID
// when a session has no authoritative cost accumulates directly into the hourly
// bucket without per-session allocation maps.
func (b *HourlyUsageBuilder) Add(
	sessionID, project, agent, machine, model, providerID string, ts time.Time,
	inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens int,
	cost, savings money.Money,
	authoritative *money.Money,
) error {
	start, end := localHourBounds(ts, b.loc)
	hourKey := start.Unix()
	meta, ok := b.hours[hourKey]
	if !ok {
		meta = hourlyWindowMeta{
			start: start.Format(time.RFC3339),
			end:   end.Format(time.RFC3339),
			date:  start.Format(time.DateOnly),
		}
		b.hours[hourKey] = meta
	}
	key := hourlyUsageKey{hourStartUnix: hourKey, agent: agent}
	bucket := b.accum[key]
	if bucket == nil {
		bucket = &usageDailyFactsBucket{}
		b.accum[key] = bucket
	}
	bucket.input += inputTokens
	bucket.output += outputTokens
	bucket.cacheWrite += cacheCreationTokens
	bucket.cacheRead += cacheReadTokens

	var err error
	if !b.useAuthoritative || sessionID == "" {
		bucket.cost, err = money.Add(bucket.cost, cost)
		if err != nil {
			return fmt.Errorf("summing hourly usage cost: %w", err)
		}
	} else {
		dailyKey := usageCostAllocationKey{
			date:       meta.date,
			project:    project,
			agent:      agent,
			machine:    machine,
			model:      model,
			providerID: providerID,
		}
		sc := b.sessionCosts[sessionID]
		if sc.dailyEstimated == nil {
			sc.dailyEstimated = make(map[usageCostAllocationKey]money.Money)
			sc.hourlyEstimated = make(map[usageCostAllocationKey]map[hourlyUsageKey]money.Money)
		}
		sc.dailyEstimated[dailyKey], err = money.Add(sc.dailyEstimated[dailyKey], cost)
		if err != nil {
			return fmt.Errorf("summing hourly usage daily session cost: %w", err)
		}
		byHour := sc.hourlyEstimated[dailyKey]
		if byHour == nil {
			byHour = make(map[hourlyUsageKey]money.Money)
			sc.hourlyEstimated[dailyKey] = byHour
		}
		byHour[key], err = money.Add(byHour[key], cost)
		if err != nil {
			return fmt.Errorf("summing hourly usage session cost: %w", err)
		}
		if authoritative != nil {
			sc.authoritative = new(*authoritative)
		}
		b.sessionCosts[sessionID] = sc
	}

	b.totalSavings, err = money.Add(b.totalSavings, savings)
	if err != nil {
		return fmt.Errorf("summing hourly usage cache savings: %w", err)
	}
	return nil
}

// SetAuthoritativeSessionCost overrides the authoritative session cost for
// sessionID when authoritative costs are active.
func (b *HourlyUsageBuilder) SetAuthoritativeSessionCost(sessionID string, cost money.Money) {
	if !b.useAuthoritative {
		return
	}
	sc, ok := b.sessionCosts[sessionID]
	if !ok {
		return
	}
	sc.authoritative = new(cost)
	b.sessionCosts[sessionID] = sc
}

// Build allocates authoritative session costs, folds per-hour agent breakdowns,
// and emits chronologically sorted hourly entries with range totals.
func (b *HourlyUsageBuilder) Build(
	ctx context.Context, resolver *export.PricingResolver,
) (HourlyUsageResult, error) {
	sessionIDs := make([]string, 0, len(b.sessionCosts))
	for sessionID := range b.sessionCosts {
		sessionIDs = append(sessionIDs, sessionID)
	}
	slices.Sort(sessionIDs)
	for _, sessionID := range sessionIDs {
		sc := b.sessionCosts[sessionID]
		if sc.authoritative != nil {
			// Allocate across daily groups first (matching GetDailyUsage), then
			// divide each daily group's allocation across its hours so hourly
			// sums match daily totals down to the exact microdollar.
			dailyKeys := sortedUsageCostAllocationKeys(sc.dailyEstimated)
			dailyWeights := make([]money.Money, len(dailyKeys))
			for i, dk := range dailyKeys {
				dailyWeights[i] = sc.dailyEstimated[dk]
			}
			dailyCosts, err := export.AllocateCostByWeightContext(ctx, *sc.authoritative, dailyWeights)
			if err != nil {
				return HourlyUsageResult{}, err
			}
			if resolver != nil {
				resolver.RecordUnattributedReported()
			}
			for i, dk := range dailyKeys {
				hourMap := sc.hourlyEstimated[dk]
				hourKeys := make([]hourlyUsageKey, 0, len(hourMap))
				for hk := range hourMap {
					hourKeys = append(hourKeys, hk)
				}
				slices.SortFunc(hourKeys, func(a, b hourlyUsageKey) int {
					return cmp.Or(
						cmp.Compare(a.hourStartUnix, b.hourStartUnix),
						cmp.Compare(a.agent, b.agent),
					)
				})
				hourWeights := make([]money.Money, len(hourKeys))
				for j, hk := range hourKeys {
					hourWeights[j] = hourMap[hk]
				}
				hourCosts, err := export.AllocateCostByWeightContext(ctx, dailyCosts[i], hourWeights)
				if err != nil {
					return HourlyUsageResult{}, err
				}
				for j, hk := range hourKeys {
					bucket := b.accum[hk]
					if bucket == nil {
						return HourlyUsageResult{}, errors.New("hourly usage cost has no token bucket")
					}
					bucket.cost, err = money.Add(bucket.cost, hourCosts[j])
					if err != nil {
						return HourlyUsageResult{}, fmt.Errorf("summing allocated hourly usage cost: %w", err)
					}
				}
			}
			continue
		}
		for _, hourMap := range sc.hourlyEstimated {
			for key, cost := range hourMap {
				bucket := b.accum[key]
				if bucket == nil {
					return HourlyUsageResult{}, errors.New("hourly usage cost has no token bucket")
				}
				var err error
				bucket.cost, err = money.Add(bucket.cost, cost)
				if err != nil {
					return HourlyUsageResult{}, fmt.Errorf("summing hourly usage cost: %w", err)
				}
			}
		}
	}

	byHour := make(map[int64]map[string]usageDailyFactsBucket, len(b.hours))
	var totals UsageTotals
	for key, bucket := range b.accum {
		agents := byHour[key.hourStartUnix]
		if agents == nil {
			agents = make(map[string]usageDailyFactsBucket)
			byHour[key.hourStartUnix] = agents
		}
		var err error
		agents[key.agent], err = addUsageDailyFactsBucket(agents[key.agent], *bucket)
		if err != nil {
			return HourlyUsageResult{}, err
		}
	}

	hourKeys := make([]int64, 0, len(byHour))
	for hourKey := range byHour {
		hourKeys = append(hourKeys, hourKey)
	}
	slices.Sort(hourKeys)

	hourly := make([]HourlyUsageEntry, 0, len(hourKeys))
	for _, hourKey := range hourKeys {
		meta := b.hours[hourKey]
		breakdowns := usageDailyAgentBreakdowns(byHour[hourKey])
		entry := HourlyUsageEntry{
			Start:           meta.start,
			End:             meta.end,
			Date:            meta.date,
			AgentBreakdowns: breakdowns,
		}
		for _, ab := range breakdowns {
			entry.InputTokens += ab.InputTokens
			entry.OutputTokens += ab.OutputTokens
			entry.CacheCreationTokens += ab.CacheCreationTokens
			entry.CacheReadTokens += ab.CacheReadTokens
			var err error
			entry.TotalCost, err = money.Add(entry.TotalCost, ab.Cost)
			if err != nil {
				return HourlyUsageResult{}, fmt.Errorf("summing hourly entry cost: %w", err)
			}
			totals.CopilotAICredits += AICreditsFromCost(ab.Agent, ab.Cost)
		}
		var err error
		totals.TotalCost, err = money.Add(totals.TotalCost, entry.TotalCost)
		if err != nil {
			return HourlyUsageResult{}, fmt.Errorf("summing hourly total cost: %w", err)
		}
		totals.InputTokens += entry.InputTokens
		totals.OutputTokens += entry.OutputTokens
		totals.CacheCreationTokens += entry.CacheCreationTokens
		totals.CacheReadTokens += entry.CacheReadTokens
		hourly = append(hourly, entry)
	}
	totals.CacheSavings = b.totalSavings

	result := HourlyUsageResult{
		SchemaVersion: export.UsageDailySchemaVersion,
		Hourly:        hourly,
		Totals:        totals,
	}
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
func (db *DB) GetHourlyUsage(
	ctx context.Context, filter UsageFilter,
) (HourlyUsageResult, error) {
	return db.getHourlyUsageUncached(ctx, filter)
}

func (db *DB) getHourlyUsageUncached(
	ctx context.Context, filter UsageFilter,
) (HourlyUsageResult, error) {
	defer db.holdUsageRollup()()
	kind := usageQueryKindToken
	if filter.ActiveSince == "" && filter.Termination == "" {
		kind = usageQueryKindDayTotals
	}
	cursor := usageCursorIncluded(filter)
	memo, _ := ctx.Value(usageWindowMemoKey{}).(*usageWindowMemo)
	var key string
	if memo != nil {
		key = usageWindowKey(filter, kind, cursor)
		if version, ok := ctx.Value(usageWindowVersionKey{}).(string); ok {
			key += "|" + version
		}
	}
	var lastErr error
	for attempt := 1; attempt <= usageFillMaxAttempts+1; attempt++ {
		if attempt > 1 {
			memo.drop(key)
		}
		var prepared usagePreparedWindow
		var err error
		if attempt == 1 {
			prepared, err = db.sharedUsageWindow(ctx, key, filter, kind, cursor)
		} else {
			useJournal := attempt <= 3 && kind.readsJournaledTotals()
			prepared, err = db.prepareUsageWindow(ctx, filter, kind, cursor, useJournal, filter.Progress)
		}
		if err != nil {
			if errors.Is(err, errUsageCacheSourceChanged) {
				lastErr = err
				continue
			}
			return HourlyUsageResult{}, err
		}
		if attempt >= 3 {
			prepared.allowForwardInstalls = true
		}
		snapshot := prepared.snapshot
		resolver := export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest)
		cache, release, err := db.usageCache.acquireGeneration(ctx, snapshot.DatabaseID)
		if err != nil {
			if errors.Is(err, errUsageCacheSourceChanged) {
				lastErr = err
				continue
			}
			return HourlyUsageResult{}, err
		}
		facts, sessions, updatedSnapshot, usedForward, queryErr := cache.readHourlyUsageFacts(
			ctx, prepared, filter, resolver,
		)
		if queryErr == nil {
			if prepared.claimZone != nil && !usedForward {
				queryErr = cache.claimUsageZone(
					ctx, usageTimezoneIdentityFor(filter.Location(), nil),
					*prepared.claimZone, updatedSnapshot.ChangeRevision,
					updatedSnapshot.PricingIdentity, prepared.installs,
				)
				if queryErr != nil {
					release()
					return HourlyUsageResult{}, queryErr
				}
			}
			if ctx.Value(usageWarmCheckpointKey{}) == nil {
				cache.recordUsageTimezoneRequest(ctx, usageTimezoneIdentityFor(updatedSnapshot.location, updatedSnapshot.Intervals))
			}
			release()
			return aggregateHourlyUsageFacts(ctx, facts, sessions, updatedSnapshot, filter, resolver)
		}
		release()
		if !usageCacheReadShouldRecapture(queryErr) {
			return HourlyUsageResult{}, queryErr
		}
		lastErr = queryErr
	}
	return HourlyUsageResult{}, lastErr
}

func (cache *usageCache) readHourlyUsageFacts(
	ctx context.Context, prepared usagePreparedWindow, filter UsageFilter,
	resolver *export.PricingResolver,
) ([]usageRollupFact, map[string]*usageQuerySession, usageQuerySnapshot, bool, error) {
	snapshot := prepared.snapshot
	conn, err := cache.db.Conn(ctx)
	if err != nil {
		return nil, nil, usageQuerySnapshot{}, false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return nil, nil, usageQuerySnapshot{}, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	if err := verifyUsageResetEpoch(ctx, conn, snapshot.resetEpoch); err != nil {
		return nil, nil, usageQuerySnapshot{}, false, err
	}
	if !prepared.journaled && len(snapshot.Sessions) == 0 && snapshot.CursorHighWater == 0 {
		return nil, make(map[string]*usageQuerySession), snapshot, false, nil
	}
	identity := usageTimezoneIdentityFor(snapshot.location, snapshot.Intervals)
	timezoneID, usedForward, err := verifyPreparedUsageRollupWithOptions(
		ctx, conn, identity.Key, prepared, &snapshot, filter, resolver,
	)
	if err != nil {
		return nil, nil, usageQuerySnapshot{}, false, err
	}
	if prepared.snapshot.catchingUp && usageCursorIncluded(filter) {
		snapshot.CursorHighWater, _, err = readInstalledUsageCursor(ctx, conn, timezoneID)
		if err != nil {
			return nil, nil, usageQuerySnapshot{}, false, err
		}
	}
	from, to := usageRollupDateBounds(snapshot)
	var sessions map[string]*usageQuerySession
	var candidateIDs []string
	var expectedFactRevs map[string]int64
	if prepared.journaled && prepared.kind == usageQueryKindDayTotals {
		sessions, candidateIDs, expectedFactRevs, err = readHourlyCandidateSessions(ctx, conn, timezoneID, from, to, filter)
	} else {
		sessions = usageRollupSessionMap(snapshot)
		candidateIDs, expectedFactRevs, err = readHourlyWindowSessionIDs(ctx, conn, timezoneID, from, to, sessions)
	}
	if err != nil {
		return nil, nil, usageQuerySnapshot{}, false, err
	}
	minPadMs, maxPadMs, hasPadBounds := hourlyPaddedMillisBounds(from, to, snapshot.location)
	var facts []usageRollupFact
	if len(candidateIDs) > 0 {
		facts, err = readHourlySessionFacts(ctx, conn, candidateIDs, expectedFactRevs, sessions, snapshot.location, minPadMs, maxPadMs, hasPadBounds)
		if err != nil {
			return nil, nil, usageQuerySnapshot{}, false, err
		}
	}
	if snapshot.CursorHighWater > 0 && usageCursorIncluded(filter) {
		cursorFacts, err := readHourlyCursorFacts(ctx, conn, snapshot, minPadMs, maxPadMs, hasPadBounds)
		if err != nil {
			return nil, nil, usageQuerySnapshot{}, false, err
		}
		facts = append(facts, cursorFacts...)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, nil, usageQuerySnapshot{}, false, err
	}
	committed = true
	return facts, sessions, snapshot, usedForward, nil
}

func hourlyPaddedMillisBounds(from, to string, loc *time.Location) (minMs, maxMs int64, ok bool) {
	if from == "" && to == "" {
		return 0, 0, false
	}
	if loc == nil {
		loc = time.UTC
	}
	const pad = 24 * time.Hour
	if from != "" {
		t, err := time.ParseInLocation(time.DateOnly, from, loc)
		if err == nil {
			minMs = t.Add(-pad).UnixMilli()
			ok = true
		}
	}
	if to != "" {
		t, err := time.ParseInLocation(time.DateOnly, to, loc)
		if err == nil {
			maxMs = t.AddDate(0, 0, 1).Add(pad).UnixMilli()
			ok = true
		}
	}
	return minMs, maxMs, ok
}

func readHourlyCandidateSessions(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	from, to string, filter UsageFilter,
) (map[string]*usageQuerySession, []string, map[string]int64, error) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	passing := strings.Join(BuildUsageSessionFilter(filter, b, ""), " AND ")
	if passing == "" {
		passing = "1=1"
	}
	var query string
	if from != "" || to != "" {
		dailyCond, excCond := "1=1", "1=1"
		if from != "" {
			dailyCond += ` AND local_date>=` + b.Add(from)
		}
		if to != "" {
			dailyCond += ` AND local_date<=` + b.Add(to)
		}
		if from != "" {
			excCond += ` AND local_date>=` + b.Add(from)
		}
		if to != "" {
			excCond += ` AND local_date<=` + b.Add(to)
		}
		tzArg := b.Add(timezoneID)
		wherePassing := strings.Join(BuildUsageSessionFilter(filter, b, ""), " AND ")
		if wherePassing == "" {
			wherePassing = "1=1"
		}
		// Ordinary sessions that fail the session filter cannot contribute to
		// results or cross-session attribution, so skip loading their facts.
		// Exception owners always load so snapshot attribution matches GetDailyUsage.
		query = `SELECT s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at, s.git_branch, s.fact_install_revision, (` + passing + `)
			FROM (
				SELECT rollup_install_id, 0 AS is_exc FROM usage_daily_rollups WHERE ` + dailyCond + `
				UNION ALL
				SELECT rollup_install_id, 1 AS is_exc FROM usage_rollup_exceptions WHERE ` + excCond + `
			) w
			JOIN (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s ON s.id = w.rollup_install_id
			WHERE s.timezone_id = ` + tzArg + ` AND (w.is_exc = 1 OR (` + wherePassing + `))
			GROUP BY s.id`
	} else {
		tzArg := b.Add(timezoneID)
		query = `SELECT s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at, s.git_branch, s.fact_install_revision, (` + passing + `)
			FROM (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s
			WHERE s.timezone_id = ` + tzArg
	}
	rows, err := conn.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	sessions := make(map[string]*usageQuerySession)
	expectedFactRevs := make(map[string]int64)
	var candidateIDs []string
	for rows.Next() {
		session := &usageQuerySession{}
		var factRev int64
		if err := rows.Scan(
			&session.ID, &session.Project, &session.Agent,
			&session.Machine, &session.StartedAt, &session.GitBranch,
			&factRev, &session.PassesFilter,
		); err != nil {
			return nil, nil, nil, err
		}
		if session.ID == usageRollupCursorSessionID {
			continue
		}
		if millis, _, _ := usagefacts.ParseTimestamp(session.StartedAt); millis != nil {
			session.StartedAtMillis = millis
			session.StartedAtNanos = usagefacts.ParseTimestampNanos(session.StartedAt)
		}
		sessions[session.ID] = session
		expectedFactRevs[session.ID] = factRev
		candidateIDs = append(candidateIDs, session.ID)
	}
	return sessions, candidateIDs, expectedFactRevs, rows.Err()
}

func readHourlyWindowSessionIDs(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	from, to string, sessions map[string]*usageQuerySession,
) ([]string, map[string]int64, error) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	var query string
	if from == "" && to == "" {
		tzArg := b.Add(timezoneID)
		query = `SELECT session_id, fact_install_revision FROM usage_rollup_installs WHERE timezone_id = ` + tzArg
	} else {
		dailyCond, excCond := "1=1", "1=1"
		if from != "" {
			dailyCond += ` AND local_date>=` + b.Add(from)
		}
		if to != "" {
			dailyCond += ` AND local_date<=` + b.Add(to)
		}
		if from != "" {
			excCond += ` AND local_date>=` + b.Add(from)
		}
		if to != "" {
			excCond += ` AND local_date<=` + b.Add(to)
		}
		tzArg := b.Add(timezoneID)
		query = `SELECT i.session_id, i.fact_install_revision
			FROM (
				SELECT rollup_install_id FROM usage_daily_rollups WHERE ` + dailyCond + `
				UNION
				SELECT rollup_install_id FROM usage_rollup_exceptions WHERE ` + excCond + `
			) w
			JOIN usage_rollup_installs i ON i.id = w.rollup_install_id
			WHERE i.timezone_id = ` + tzArg
	}
	rows, err := conn.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids []string
	expectedFactRevs := make(map[string]int64)
	for rows.Next() {
		var id string
		var factRev int64
		if err := rows.Scan(&id, &factRev); err != nil {
			return nil, nil, err
		}
		if id == usageRollupCursorSessionID {
			continue
		}
		if _, ok := sessions[id]; ok {
			ids = append(ids, id)
			expectedFactRevs[id] = factRev
		}
	}
	return ids, expectedFactRevs, rows.Err()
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
		expected, ok := expectedFactRevs[sessionID]
		if !ok || !rev.Valid || rev.Int64 != expected {
			return fmt.Errorf("%w: cached facts changed for session %s",
				errUsageCacheSourceChanged, sessionID)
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
	rows, err := conn.QueryContext(ctx, `SELECT f.cached_session_id, f.fact_index,
		cs.session_id, f.source, f.message_ordinal, f.timestamp_ms, f.timestamp_ns,
		f.raw_timestamp, f.uses_session_start, f.model, f.provider_id,
		f.input_tokens, f.output_tokens, f.reasoning_tokens,
		f.cache_creation_tokens, f.cache_creation_1h_tokens,
		f.cache_read_tokens, f.web_search_requests,
		f.reported_cost_microdollars, f.cost_source, f.cost_status,
		f.request_scoped, f.claude_message_id, f.claude_request_id,
		f.source_uuid, f.usage_dedup_key, f.ranking_output_tokens
		FROM json_each(`+idsArg+`) ids
		CROSS JOIN usage_cached_sessions cs ON cs.session_id = ids.value
		CROSS JOIN usage_facts f ON f.cached_session_id = cs.id
		WHERE `+where+`
		ORDER BY f.cached_session_id, f.fact_index`, b.Args()...)
	if err != nil {
		return nil, fmt.Errorf("querying hourly usage facts: %w", err)
	}
	defer rows.Close()
	var facts []usageRollupFact
	for rows.Next() {
		var item usageRollupFact
		var ordinal, millis, nanos, reported sql.NullInt64
		var usesStart, requestScoped int
		if err := rows.Scan(
			&item.CachedSessionID, &item.FactIndex, &item.SourceSessionID,
			&item.Fact.Source, &ordinal, &millis, &nanos, &item.Fact.RawTimestamp,
			&usesStart, &item.Fact.Model, &item.Fact.ProviderID,
			&item.Fact.InputTokens, &item.Fact.OutputTokens, &item.Fact.ReasoningTokens,
			&item.Fact.CacheCreationTokens, &item.Fact.CacheCreation1hTokens,
			&item.Fact.CacheReadTokens, &item.Fact.WebSearchRequests,
			&reported, &item.Fact.CostSource, &item.Fact.CostStatus,
			&requestScoped, &item.Fact.ClaudeMessageID, &item.Fact.ClaudeRequestID,
			&item.Fact.SourceUUID, &item.Fact.UsageDedupKey,
			&item.Fact.RankingOutputTokens,
		); err != nil {
			return nil, fmt.Errorf("scanning hourly usage fact: %w", err)
		}
		session := sessions[item.SourceSessionID]
		if session == nil {
			continue
		}
		if ordinal.Valid {
			item.Fact.MessageOrdinal = new(int(ordinal.Int64))
		}
		if millis.Valid {
			item.Fact.TimestampMillis = new(millis.Int64)
		}
		if nanos.Valid {
			item.Fact.TimestampNanos = new(nanos.Int64)
		}
		if reported.Valid {
			item.Fact.ReportedCostMicrodollars = new(reported.Int64)
		}
		item.Fact.UsesSessionStart = usesStart != 0
		item.Fact.RequestScoped = requestScoped != 0
		item.Fact.TokenEligible = true
		item.AttributionSessionID = item.SourceSessionID
		item.Agent, item.Model = session.Agent, item.Fact.Model
		item.EffectiveMillis, item.EffectiveNanos = item.Fact.TimestampMillis, item.Fact.TimestampNanos
		item.DedupTimestamp = item.Fact.RawTimestamp
		if item.Fact.UsesSessionStart {
			item.EffectiveMillis, item.EffectiveNanos = session.StartedAtMillis, session.StartedAtNanos
			item.DedupTimestamp = session.StartedAt
		}
		item.LocalDate = usageRollupLocalDate(item, loc)
		facts = append(facts, item)
	}
	return facts, rows.Err()
}

func buildHourlyCursorFactsSQL(
	snapshot usageQuerySnapshot, minPadMs, maxPadMs int64, hasPadBounds bool,
) (string, []any) {
	const cols = `source_id, agent, timestamp_ms,
		raw_timestamp, model, input_tokens, output_tokens,
		cache_creation_tokens, cache_read_tokens, charged_microdollars,
		is_headless, dedup_key`
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	if !hasPadBounds || (minPadMs == 0 && maxPadMs == 0) {
		where := `1=1`
		if !snapshot.exactAccountRevision {
			where = `source_id <= ` + b.Add(snapshot.CursorHighWater)
		}
		return `SELECT ` + cols + ` FROM cursor_usage_facts WHERE ` + where + ` ORDER BY source_id`, b.Args()
	}
	// Separate the timestamp-ranged branch and NULL-timestamp branch via
	// UNION ALL so SQLite seeks cursor_usage_facts_timestamp on both instead
	// of scanning all account history.
	var rangeConds []string
	if minPadMs != 0 {
		rangeConds = append(rangeConds, `timestamp_ms >= `+b.Add(minPadMs))
	}
	if maxPadMs != 0 {
		rangeConds = append(rangeConds, `timestamp_ms < `+b.Add(maxPadMs))
	}
	if !snapshot.exactAccountRevision {
		rangeConds = append(rangeConds, `source_id <= `+b.Add(snapshot.CursorHighWater))
	}
	nullWhere := `timestamp_ms IS NULL`
	if !snapshot.exactAccountRevision {
		nullWhere += ` AND source_id <= ` + b.Add(snapshot.CursorHighWater)
	}
	query := `SELECT ` + cols + ` FROM cursor_usage_facts WHERE ` + strings.Join(rangeConds, " AND ") + `
		UNION ALL
		SELECT ` + cols + ` FROM cursor_usage_facts WHERE ` + nullWhere
	return query, b.Args()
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
		var fact usageRollupFact
		var sourceID int64
		var millis sql.NullInt64
		var charged int64
		var isHeadless int
		if err := rows.Scan(
			&sourceID, &fact.Agent, &millis, &fact.Fact.RawTimestamp,
			&fact.Model, &fact.Fact.InputTokens, &fact.Fact.OutputTokens,
			&fact.Fact.CacheCreationTokens, &fact.Fact.CacheReadTokens,
			&charged, &isHeadless, &fact.Fact.UsageDedupKey,
		); err != nil {
			return nil, fmt.Errorf("scanning hourly cursor usage fact: %w", err)
		}
		fact.IsHeadless = isHeadless != 0
		fact.FactIndex = int(sourceID)
		fact.Fact.Source = fact.Agent
		fact.Fact.Model = fact.Model
		fact.Fact.CostSource = fact.Agent + "-reported"
		fact.Fact.TokenEligible = true
		fact.Fact.ReportedCostMicrodollars = &charged
		if millis.Valid {
			fact.Fact.TimestampMillis = new(millis.Int64)
			fact.EffectiveMillis = fact.Fact.TimestampMillis
		}
		fact.DedupTimestamp = fact.Fact.RawTimestamp
		fact.LocalDate = usageRollupLocalDate(fact, snapshot.location)
		facts = append(facts, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(facts, func(a, b usageRollupFact) int {
		return cmp.Compare(a.FactIndex, b.FactIndex)
	})
	return facts, nil
}

func aggregateHourlyUsageFacts(
	ctx context.Context, facts []usageRollupFact,
	sessions map[string]*usageQuerySession, snapshot usageQuerySnapshot,
	filter UsageFilter, resolver *export.PricingResolver,
) (HourlyUsageResult, error) {
	useAuthoritative := !filter.HasModelFilter()
	builder := NewHourlyUsageBuilder(snapshot.location, useAuthoritative)
	from, to := usageRollupDateBounds(snapshot)
	// Restrict facts to the requested local dates before snapshot and general
	// deduplication so cross-midnight snapshots match GetDailyUsage's window
	// semantics while still ranking and attributing before session/model filters.
	if from != "" || to != "" {
		inWindow := facts[:0]
		for _, fact := range facts {
			if from != "" && (fact.LocalDate == "" || fact.LocalDate < from) {
				continue
			}
			if to != "" && (fact.LocalDate == "" || fact.LocalDate > to) {
				continue
			}
			inWindow = append(inWindow, fact)
		}
		facts = inWindow
	}
	if len(facts) == 0 {
		return builder.Build(ctx, resolver)
	}
	plain, general, _ := rankUsageRollupSnapshots(facts)
	plain = filterUsageRollupOwners(plain, sessions, filter)
	general = filterUsageRollupOwners(general, sessions, filter)
	general = deduplicateUsageRollupGeneral(general, sessions, nil, snapshot.MissingTimestampsLast)
	var survivors []usageRollupFact
	switch {
	case len(general) == 0:
		survivors = plain
	case len(plain) == 0:
		survivors = general
	default:
		survivors = slices.Concat(plain, general)
	}

	rateMemo := newUsageRateMemo(resolver)

	// Identify sessions carrying authoritative costs upfront so ordinary
	// sessions fold directly into hourly buckets without per-session maps.
	var authSessions map[string]struct{}
	if useAuthoritative {
		for _, fact := range survivors {
			if usageFactHasAuthoritativeCost(fact) {
				if authSessions == nil {
					authSessions = make(map[string]struct{})
				}
				authSessions[fact.AttributionSessionID] = struct{}{}
			}
		}
	}

	type authoritativeCandidate struct {
		fact usageRollupFact
		cost money.Money
	}
	authoritative := make(map[string]authoritativeCandidate)
	orderAuth := usageFactTimestampOrder(snapshot.MissingTimestampsLast, compareUsageAuthoritativeOrder)

	for _, fact := range survivors {
		ts, ok := hourlyUsageFactTime(fact)
		if !ok {
			continue
		}
		priced, err := priceUsageFactWithMemo(usagePriceInput{
			Fact:          fact.Fact,
			Timestamp:     fact.Fact.RawTimestamp,
			ReportedModel: fact.Model,
			ProviderID:    fact.Fact.ProviderID,
		}, resolver, rateMemo)
		if err != nil {
			return HourlyUsageResult{}, err
		}
		if err := recordHourlyFactPricing(resolver, fact, priced, rateMemo); err != nil {
			return HourlyUsageResult{}, err
		}
		var trackSessionID, project, machine string
		if _, isAuth := authSessions[fact.AttributionSessionID]; isAuth {
			trackSessionID = fact.AttributionSessionID
			if session := sessions[fact.AttributionSessionID]; session != nil {
				project, machine = session.Project, session.Machine
			}
		}
		if err := builder.Add(
			trackSessionID, project, fact.Agent, machine,
			fact.Model, fact.Fact.ProviderID, ts,
			int(fact.Fact.InputTokens), int(fact.Fact.OutputTokens),
			int(fact.Fact.CacheCreationTokens), int(fact.Fact.CacheReadTokens),
			priced.Cost, priced.Savings, nil,
		); err != nil {
			return HourlyUsageResult{}, err
		}
		if useAuthoritative && priced.AuthoritativeCost != nil {
			candidate, exists := authoritative[fact.AttributionSessionID]
			if !exists || orderAuth(candidate.fact, fact) < 0 {
				authoritative[fact.AttributionSessionID] = authoritativeCandidate{
					fact: fact,
					cost: *priced.AuthoritativeCost,
				}
			}
		}
	}
	for sessionID, candidate := range authoritative {
		builder.SetAuthoritativeSessionCost(sessionID, candidate.cost)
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
	if fact.DedupTimestamp != "" {
		if ts, err := time.Parse(time.RFC3339Nano, fact.DedupTimestamp); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

func recordHourlyFactPricing(
	resolver *export.PricingResolver, fact usageRollupFact,
	priced usagePriceResult, memo *usageRateMemo,
) error {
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
