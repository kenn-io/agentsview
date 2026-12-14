package db

import (
	"context"
	"database/sql"
	"strings"

	"go.kenn.io/agentsview/internal/usagefacts"
)

const usageDayTotalsSessionID = "\x00usage-day-totals"

// readUsageDayTotals reads ordinary totals and prepares the exceptional session
// metadata for the shared rollup query's exception fold.
func readUsageDayTotals(ctx context.Context, conn *sql.Conn, timezoneID int64, snapshot *usageQuerySnapshot, filter UsageFilter) (usageFactsResult, error) {
	from, to := usageRollupDateBounds(*snapshot)
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	where := `s.timezone_id=` + b.Add(timezoneID)
	if from != "" {
		where += ` AND s.local_date>=` + b.Add(from)
	}
	if to != "" {
		where += ` AND s.local_date<=` + b.Add(to)
	}
	where = AppendUsagePredicates(where, BuildUsageSessionFilter(filter, b, ""), "")
	where = AppendUsagePredicates(where, BuildUsageSourceFilter(filter, b, "s.reported_model"), "")
	// usage_day_totals is keyed by branch, so grouping by it costs one more
	// key column. Other reads fold branches together in SQL.
	branchColumn, branchGroup := "''", ""
	if filter.BranchBreakdowns {
		branchColumn, branchGroup = "s.git_branch", " s.git_branch,"
	}
	rows, err := conn.QueryContext(ctx, `SELECT s.local_date, s.project, s.agent, s.machine, `+branchColumn+`,
        s.reported_model, s.provider_id, s.priced_model, s.pricing_timestamp,
        SUM(s.input_tokens), SUM(s.output_tokens),
        SUM(s.cache_creation_tokens), SUM(s.cache_read_tokens),
        SUM(s.estimated_cost_microdollars), SUM(s.savings_microdollars),
        SUM(s.computed_request_count), SUM(s.computed_aggregate_count), SUM(s.reported_count), SUM(s.base_request_count), s.band_threshold
        FROM usage_day_totals s WHERE `+where+`
        GROUP BY s.local_date, s.project, s.agent, s.machine,`+branchGroup+` s.reported_model, s.provider_id, s.rate_hash, s.band_threshold`, b.Args()...)
	if err != nil {
		return usageFactsResult{}, err
	}
	defer rows.Close()
	result := usageFactsResult{MatchingSessions: make(map[string]UsageSessionInfo)}
	for rows.Next() {
		var group usageFactsGroup
		var band int
		group.SessionID = usageDayTotalsSessionID
		if err := rows.Scan(&group.Date, &group.Project, &group.Agent, &group.Machine, &group.GitBranch,
			&group.Model, &group.ProviderID, &group.PricedModel, &group.PricingTimestamp,
			&group.InputTokens, &group.OutputTokens, &group.CacheCreationTokens, &group.CacheReadTokens,
			&group.CostMicrodollars, &group.SavingsMicrodollars, &group.ComputedRequestCount, &group.ComputedAggregateCount,
			&group.ReportedCount, &group.BaseRequestCount, &band); err != nil {
			return usageFactsResult{}, err
		}
		if band >= 0 {
			group.BandThreshold = new(band)
		}
		result.Groups = append(result.Groups, group)
	}
	if err := rows.Err(); err != nil {
		return usageFactsResult{}, err
	}

	authoritativeIDs, err := readUsageOwners(ctx, conn, timezoneID, snapshot, filter)
	if err != nil {
		return usageFactsResult{}, err
	}
	if len(authoritativeIDs) > 0 {
		authoritative, err := readUsageAuthoritativeRollups(ctx, conn, timezoneID, *snapshot, filter, authoritativeIDs)
		if err != nil {
			return usageFactsResult{}, err
		}
		result.Groups = append(result.Groups, authoritative.Groups...)
		result.MatchingSessions = authoritative.MatchingSessions
	}
	if !filter.SkipSessionCounts || filter.PairwiseSides {
		if err := readUsageSessionCounts(ctx, conn, timezoneID, *snapshot, filter, len(authoritativeIDs) > 0, &result); err != nil {
			return usageFactsResult{}, err
		}
	}
	return result, nil
}

// readUsageSessionCounts counts ordinary sessions and retains owner identities
// for distinct counting after the exception fold.
func readUsageSessionCounts(ctx context.Context, conn *sql.Conn, timezoneID int64, snapshot usageQuerySnapshot, filter UsageFilter, hasAuthoritative bool, result *usageFactsResult) error {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	where, owner := usageOrdinaryWindowWhere(b, timezoneID, snapshot, filter, !filter.PairwiseSides, hasAuthoritative)
	selectOwner, model, count := `s.session_id`, `r.reported_model`, `0`
	if !filter.PairwiseSides {
		selectOwner, model, count = `CASE WHEN (`+owner+`) THEN s.session_id ELSE '' END`, `''`, `COUNT(DISTINCT s.session_id)`
	}
	rows, err := conn.QueryContext(ctx, `SELECT `+selectOwner+` AS owner_id, s.project, s.baked_agent, `+model+` AS model, `+count+`
            FROM usage_daily_rollups r
            JOIN (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s ON s.id=r.rollup_install_id
            WHERE `+where+`
            GROUP BY owner_id, s.project, s.baked_agent, model`, b.Args()...)
	if err != nil {
		return err
	}
	defer rows.Close()
	result.SessionCounts = NewUsageSessionCounts(nil)
	for rows.Next() {
		var id, project, agent, model string
		var count int
		if err := rows.Scan(&id, &project, &agent, &model, &count); err != nil {
			return err
		}
		if id != "" {
			result.MatchingSessions[id] = UsageSessionInfo{Project: project, Agent: agent}
			if filter.PairwiseSides {
				result.SideMemberships = append(result.SideMemberships, usageSideMembership{id, model, project})
			}
			continue
		}
		result.SessionCounts.Total += count
		result.SessionCounts.ByProject[project] += count
		result.SessionCounts.ByAgent[agent] += count
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return nil
}

func readUsageOwners(ctx context.Context, conn *sql.Conn, timezoneID int64, snapshot *usageQuerySnapshot, filter UsageFilter) ([]int64, error) {
	from, to := usageRollupDateBounds(*snapshot)
	// Include every exception owner before ranking; filtering earlier can change
	// snapshot attribution. Authoritative sessions keep per-session allocation
	// and are queried first through the partial index usage_rollup_installs_authoritative
	// so ordinary archives with no authoritative sessions never scan usage_daily_rollups.
	snapshot.Sessions = nil
	seen := make(map[int64]struct{})
	var authoritativeIDs []int64

	authBuilder := NewQueryBuilder(SQLiteQueryDialect(), 0)
	authWhere := `s.timezone_id=` + authBuilder.Add(timezoneID) + ` AND s.has_authoritative=1`
	authWhere = AppendUsagePredicates(authWhere, BuildUsageSessionFilter(filter, authBuilder, ""), "")
	authDates := `r.rollup_install_id=s.id`
	if from != "" {
		authDates += ` AND r.local_date>=` + authBuilder.Add(from)
	}
	if to != "" {
		authDates += ` AND r.local_date<=` + authBuilder.Add(to)
	}
	authWhere += ` AND EXISTS (SELECT 1 FROM usage_daily_rollups r WHERE ` + authDates + `)`
	authRows, err := conn.QueryContext(ctx, `SELECT s.id, s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at, s.git_branch
        FROM (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s WHERE `+authWhere, authBuilder.Args()...)
	if err != nil {
		return nil, err
	}
	defer authRows.Close()
	for authRows.Next() {
		var installID int64
		var session usageQuerySession
		session.PassesFilter = true
		if err := authRows.Scan(&installID, &session.ID, &session.Project, &session.Agent, &session.Machine, &session.StartedAt, &session.GitBranch); err != nil {
			return nil, err
		}
		if millis, _, _ := usagefacts.ParseTimestamp(session.StartedAt); millis != nil {
			session.StartedAtMillis = millis
			session.StartedAtNanos = usagefacts.ParseTimestampNanos(session.StartedAt)
		}
		seen[installID] = struct{}{}
		authoritativeIDs = append(authoritativeIDs, installID)
		snapshot.Sessions = append(snapshot.Sessions, session)
	}
	if err := authRows.Err(); err != nil {
		return nil, err
	}
	if err := authRows.Close(); err != nil {
		return nil, err
	}

	excBuilder := NewQueryBuilder(SQLiteQueryDialect(), 0)
	passing := strings.Join(BuildUsageSessionFilter(filter, excBuilder, ""), " AND ")
	if passing == "" {
		passing = "1=1"
	}
	excWhere := `s.timezone_id=` + excBuilder.Add(timezoneID)
	excDates := "1=1"
	if from != "" {
		excDates += ` AND local_date>=` + excBuilder.Add(from)
	}
	if to != "" {
		excDates += ` AND local_date<=` + excBuilder.Add(to)
	}
	excWhere += ` AND s.id IN (SELECT e.rollup_install_id FROM usage_rollup_exceptions e WHERE ` + excDates + `)`
	excRows, err := conn.QueryContext(ctx, `SELECT s.id, s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at, s.git_branch, (`+passing+`)
        FROM (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s WHERE `+excWhere, excBuilder.Args()...)
	if err != nil {
		return nil, err
	}
	defer excRows.Close()
	for excRows.Next() {
		var installID int64
		var session usageQuerySession
		if err := excRows.Scan(&installID, &session.ID, &session.Project, &session.Agent, &session.Machine, &session.StartedAt, &session.GitBranch, &session.PassesFilter); err != nil {
			return nil, err
		}
		if _, exists := seen[installID]; exists {
			continue
		}
		if millis, _, _ := usagefacts.ParseTimestamp(session.StartedAt); millis != nil {
			session.StartedAtMillis = millis
			session.StartedAtNanos = usagefacts.ParseTimestampNanos(session.StartedAt)
		}
		seen[installID] = struct{}{}
		snapshot.Sessions = append(snapshot.Sessions, session)
	}
	if err := excRows.Err(); err != nil {
		return nil, err
	}
	if err := excRows.Close(); err != nil {
		return nil, err
	}
	return authoritativeIDs, nil
}

func readUsageAuthoritativeRollups(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	snapshot usageQuerySnapshot, filter UsageFilter, installIDs []int64,
) (usageFactsResult, error) {
	from, to := usageRollupDateBounds(snapshot)
	sessions := usageRollupSessionMap(snapshot)
	result := usageFactsResult{
		Groups:           make([]usageFactsGroup, 0, len(installIDs)),
		MatchingSessions: make(map[string]UsageSessionInfo, len(installIDs)),
	}
	chunkSize := max(1, maxSQLVars-3)
	for start := 0; start < len(installIDs); start += chunkSize {
		end := min(start+chunkSize, len(installIDs))
		chunk := installIDs[start:end]
		b := NewQueryBuilder(SQLiteQueryDialect(), 0)
		idArgs := make([]string, len(chunk))
		for i, id := range chunk {
			idArgs[i] = b.Add(id)
		}
		where := `i.id IN (` + strings.Join(idArgs, ",") + `) AND i.timezone_id=` + b.Add(timezoneID)
		if from != "" {
			where += ` AND r.local_date>=` + b.Add(from)
		}
		if to != "" {
			where += ` AND r.local_date<=` + b.Add(to)
		}
		if err := func() error {
			rows, err := conn.QueryContext(ctx, `SELECT i.session_id, r.local_date,
				r.reported_model, r.provider_id, r.priced_model, r.matched_pattern, r.rate_ok,
				r.pricing_timestamp,
				r.input_tokens, r.output_tokens, r.reasoning_tokens,
				r.cache_creation_tokens, r.cache_read_tokens,
				r.estimated_cost_microdollars, r.savings_microdollars,
				r.authoritative_cost_microdollars, r.computed_request_count,
				r.computed_aggregate_count, r.reported_count, r.base_request_count,
				r.band_threshold, r.discarded_snapshot_output_tokens
				FROM usage_rollup_installs i
				CROSS JOIN usage_daily_rollups r ON r.rollup_install_id = i.id
				WHERE `+where+`
				ORDER BY r.local_date, i.session_id, r.reported_model,
					r.provider_id, r.band_threshold`, b.Args()...)
			if err != nil {
				return err
			}
			defer rows.Close()
			if err := scanUsageDailyRollupRows(rows, sessions, filter, &result); err != nil {
				return err
			}
			return rows.Close()
		}(); err != nil {
			return usageFactsResult{}, err
		}
	}
	return result, nil
}

func usageOwnerPredicate(alias string, b *QueryBuilder, from, to, authoritativeScope string, includeAuthoritative bool) string {
	dates := "1=1"
	if from != "" {
		dates += ` AND local_date>=` + b.Add(from)
	}
	if to != "" {
		dates += ` AND local_date<=` + b.Add(to)
	}
	exceptions := alias + `.id IN (SELECT e.rollup_install_id FROM usage_rollup_exceptions e WHERE ` + dates + `)`
	if !includeAuthoritative {
		return exceptions
	}
	authoritative := alias + `.has_authoritative=1`
	if authoritativeScope != "" {
		authoritative += ` AND (` + authoritativeScope + `)`
	}
	return `(` + authoritative + `) OR ` + exceptions
}

// usageOrdinaryWindowWhere shares the daily-row window and owner classification.
// Bind the owner expression first because counts select it before their WHERE.
func usageOrdinaryWindowWhere(b *QueryBuilder, timezoneID int64, snapshot usageQuerySnapshot, filter UsageFilter, includeOwner, hasAuthoritative bool) (string, string) {
	from, to := usageRollupDateBounds(snapshot)
	owner := ""
	if includeOwner {
		owner = usageOwnerPredicate("s", b, from, to, "", hasAuthoritative)
	}
	where := `s.timezone_id=` + b.Add(timezoneID)
	if from != "" {
		where += ` AND r.local_date>=` + b.Add(from)
	}
	if to != "" {
		where += ` AND r.local_date<=` + b.Add(to)
	}
	where = AppendUsagePredicates(where, BuildUsageSessionFilter(filter, b, ""), "")
	where = AppendUsagePredicates(where, BuildUsageSourceFilter(filter, b, "r.reported_model"), "")
	return where, owner
}
