package usagedb

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/usagefacts"
)

type usageFactsGroup struct {
	SessionID, Date, Project, Agent, Machine     string
	GitBranch                                    string
	ProviderID                                   string
	Model, PricedModel, MatchedPattern           string
	PricingTimestamp                             string
	RateOK                                       bool
	InputTokens, OutputTokens, ReasoningTokens   int64
	CacheCreationTokens, CacheReadTokens         int64
	CostMicrodollars, SavingsMicrodollars        int64
	AuthoritativeCostMicrodollars                *int64
	ComputedRequestCount, ComputedAggregateCount int
	ReportedCount, BaseRequestCount              int
	BandThreshold                                *int
	DiscardedSnapshotOutputTokens                int64
}

type usageFactsResult struct {
	Groups           []usageFactsGroup
	MatchingSessions map[string]UsageSessionInfo
	SessionCounts    UsageSessionCounts
	TopSessions      []TopSessionEntry
	SideMemberships  []usageSideMembership
	PairwiseEvidence *UsagePairwiseSides
}

type usageSideMembership struct{ SessionID, Model, Project string }

type usageCacheMissingSessionError struct{ SessionID string }

func (err *usageCacheMissingSessionError) Error() string {
	return "required usage cache session is missing: " + err.SessionID
}

func usageCacheReadShouldRecapture(err error) bool {
	if errors.Is(err, errUsageCacheSourceChanged) {
		return true
	}
	_, hasMissing := errors.AsType[*usageCacheMissingSessionError](err)
	return hasMissing
}

func usageCursorIncluded(filter UsageFilter) bool {
	_, _, ok := cursorUsageRowsSQLForBounds(
		filter, usageBoundsForFilter(filter))
	return ok
}

// UsageRollupQuery reads compact daily rows and resolves only facts whose
// deduplication can depend on the requested window or live session filters.
func (cache *UsageCache) UsageRollupQuery(
	ctx context.Context, prepared UsagePreparedWindow, filter UsageFilter,
	resolver *export.PricingResolver, topSessionsLimit int,
) (usageFactsResult, error) {
	_, result, _, err := cache.usageRollupQueryWithSnapshot(
		ctx, prepared, filter, resolver, topSessionsLimit,
	)
	return result, err
}

func (cache *UsageCache) withVerifiedUsageRead(
	ctx context.Context, prepared UsagePreparedWindow, filter UsageFilter,
	resolver *export.PricingResolver,
	read func(conn *sql.Conn, timezoneID int64, snapshot *usageQuerySnapshot) error,
) (usageQuerySnapshot, bool, error) {
	snapshot := prepared.Snapshot
	conn, err := cache.DB.Conn(ctx)
	if err != nil {
		return usageQuerySnapshot{}, false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return usageQuerySnapshot{}, false, err
	}
	committed := false
	defer func() {
		if !committed {
			// Roll back even after cancellation so the pooled connection is clean.
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	if err := verifyUsageResetEpoch(ctx, conn, snapshot.resetEpoch); err != nil {
		return usageQuerySnapshot{}, false, err
	}
	if !prepared.journaled && len(snapshot.Sessions) == 0 && snapshot.CursorHighWater == 0 {
		return snapshot, false, nil
	}
	identity := UsageTimezoneIdentityFor(snapshot.location, snapshot.Intervals)
	timezoneID, usedForward, err := verifyPreparedUsageRollupWithOptions(
		ctx, conn, identity.Key, prepared, &snapshot, filter, resolver,
	)
	if err != nil {
		return usageQuerySnapshot{}, false, err
	}
	if prepared.Snapshot.catchingUp && usageCursorIncluded(filter) {
		snapshot.CursorHighWater, _, err = readInstalledUsageCursor(ctx, conn, timezoneID)
		if err != nil {
			return usageQuerySnapshot{}, false, err
		}
	}
	if err := read(conn, timezoneID, &snapshot); err != nil {
		return usageQuerySnapshot{}, false, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return usageQuerySnapshot{}, false, err
	}
	committed = true
	return snapshot, usedForward, nil
}

func (cache *UsageCache) usageRollupQueryWithSnapshot(
	ctx context.Context, prepared UsagePreparedWindow, filter UsageFilter,
	resolver *export.PricingResolver, topSessionsLimit int,
) (usageQuerySnapshot, usageFactsResult, bool, error) {
	result := usageFactsResult{MatchingSessions: make(map[string]UsageSessionInfo)}
	snapshot, usedForward, err := cache.withVerifiedUsageRead(ctx, prepared, filter, resolver,
		func(conn *sql.Conn, timezoneID int64, snapshot *usageQuerySnapshot) error {
			var err error
			if prepared.journaled && prepared.kind == usageQueryKindDayTotals {
				result, err = readUsageDayTotals(ctx, conn, timezoneID, snapshot, filter)
			} else if prepared.journaled && prepared.kind == usageQueryKindTopSessions {
				result, err = readUsageTopSessionOwners(ctx, conn, timezoneID, snapshot, filter)
			} else {
				result, err = readUsageDailyRollups(ctx, conn, timezoneID, *snapshot, filter, nil, "")
			}
			if err != nil {
				return err
			}
			if filter.PairwiseSides {
				result.PairwiseEvidence = NewUsagePairwiseSides()
			}
			exceptions, err := readUsageRollupExceptions(ctx, conn, timezoneID, *snapshot, filter)
			if err != nil {
				return err
			}
			accounts, err := readUsageAccountTotals(ctx, conn, timezoneID, *snapshot, filter)
			if err != nil {
				return err
			}
			exceptionGroups, err := aggregateUsageRollupExceptions(exceptions, accounts, *snapshot, filter, resolver, &result)
			if err != nil {
				return err
			}
			result.Groups = append(result.Groups, exceptionGroups...)
			slices.SortFunc(result.Groups, compareUsageFactsGroup)
			for _, group := range exceptionGroups {
				if group.SessionID != "" {
					result.MatchingSessions[group.SessionID] = UsageSessionInfo{Project: group.Project, Agent: group.Agent}
				}
			}
			if prepared.journaled && prepared.kind == usageQueryKindTopSessions {
				result.TopSessions, err = readUsageTopSessions(ctx, conn, timezoneID, *snapshot, result, filter, topSessionsLimit)
			}
			return err
		},
	)
	if err != nil {
		return usageQuerySnapshot{}, usageFactsResult{}, false, err
	}
	return snapshot, result, usedForward, nil
}

func verifyUsageRollupQuery(
	ctx context.Context, conn *sql.Conn, timezoneKey string,
	snapshot usageQuerySnapshot, installs map[string]usageRollupInstall,
) (int64, error) {
	timezoneID, _, err := verifyUsageRollupQueryWithOptions(
		ctx, conn, timezoneKey, &snapshot, installs, UsageFilter{}, nil, false,
	)
	return timezoneID, err
}

func verifyUsageRollupQueryWithOptions(
	ctx context.Context, conn *sql.Conn, timezoneKey string,
	snapshot *usageQuerySnapshot, installs map[string]usageRollupInstall,
	filter UsageFilter, resolver *export.PricingResolver, allowForward bool,
) (int64, bool, error) {
	var timezoneID int64
	if err := conn.QueryRowContext(ctx, `SELECT id FROM usage_rollup_timezones
		WHERE timezone_key = ?`, timezoneKey).Scan(&timezoneID); err != nil {
		return 0, false, err
	}
	sessionIDs := make([]string, 0, len(snapshot.Sessions)+1)
	for _, session := range snapshot.Sessions {
		sessionIDs = append(sessionIDs, session.ID)
	}
	if snapshot.CursorHighWater > 0 {
		sessionIDs = append(sessionIDs, usageRollupCursorSessionID)
	}
	installIDs := make([]string, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if required, ok := installs[sessionID]; ok {
			installIDs = append(installIDs, strconv.FormatInt(required.ID, 10))
		}
	}
	current := make(map[int64]usageRollupInstall, len(installIDs))
	// Each statement binds at most MaxSQLVars IDs plus the timezone, within the repo's bind limit.
	// SQLite's INTEGER column affinity matches the text binds to the id column.
	err := db.QueryChunked(installIDs, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		args = append(args, timezoneID)
		rows, err := conn.QueryContext(ctx, `SELECT id, install_revision, pricing_hash
			FROM usage_rollup_installs
			WHERE id IN `+placeholders+` AND timezone_id = ?`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var install usageRollupInstall
			if err := rows.Scan(
				&install.ID, &install.InstallRevision, &install.PricingHash); err != nil {
				return err
			}
			current[install.ID] = install
		}
		return rows.Err()
	})
	if err != nil {
		return 0, false, err
	}
	var changedIDs []string
	for _, sessionID := range sessionIDs {
		if err := verifyUsageRollupInstall(sessionID, installs, current); err != nil {
			if !allowForward || sessionID == usageRollupCursorSessionID || resolver == nil {
				return 0, false, err
			}
			changedIDs = append(changedIDs, sessionID)
		}
	}
	if len(changedIDs) == 0 {
		return timezoneID, false, nil
	}
	if err := verifyForwardUsageRollupSessions(
		ctx, conn, timezoneID, snapshot, installs, changedIDs, filter, resolver,
	); err != nil {
		return 0, false, err
	}
	return timezoneID, true, nil
}

// verifyForwardUsageRollupSessions validates sessions whose rollup row moved
// between preparation and the read's pinned SQLite snapshot. A moved install is
// accepted only when it is strictly at or ahead of the snapshot's archive
// revision under the exact same pricing catalog and rates, no session in the
// timezone has a pending dedup invalidation, and session metadata stays
// consistent with the filter.
func verifyForwardUsageRollupSessions(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	snapshot *usageQuerySnapshot, installs map[string]usageRollupInstall,
	changedIDs []string, filter UsageFilter, resolver *export.PricingResolver,
) error {
	lost, err := usageSessionsWithoutRollup(ctx, conn, timezoneID, 1)
	if err != nil {
		return err
	}
	if len(lost) > 0 {
		return &usageCacheMissingSessionError{SessionID: lost[0]}
	}
	type forwardInstall struct {
		sourceChangeRevision int64
		sourcePricing        string
		pricingInputs        string
		pricingHash          string
		baked                usageBakedSession
		passesFilter         bool
	}
	canRefreshFilter := filter.ActiveSince == "" && filter.Termination == ""
	filterArgCount := 0
	if canRefreshFilter {
		b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
		BuildUsageSessionFilter(filter, b, "")
		filterArgCount = len(b.Args())
	}
	chunkSize := max(1, db.MaxSQLVars-filterArgCount-1)
	found := make(map[string]forwardInstall, len(changedIDs))
	err = db.QueryChunkedSize(changedIDs, chunkSize, func(chunk []string) error {
		b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
		passingExpr := "0"
		if canRefreshFilter {
			passingExpr = strings.Join(BuildUsageSessionFilter(filter, b, ""), " AND ")
			if passingExpr == "" {
				passingExpr = "1=1"
			}
		}
		tzArg := b.Add(timezoneID)
		idArgs := make([]string, len(chunk))
		for i, id := range chunk {
			idArgs[i] = b.Add(id)
		}
		query := `SELECT s.session_id, s.source_change_revision, s.source_pricing,
			s.pricing_inputs, s.pricing_hash,
			s.baked_agent, s.baked_started_at, s.project, s.machine, s.git_branch,
			s.is_automated, s.user_message_count, s.group_key, s.group_label, (` + passingExpr + `)
			FROM (SELECT *, baked_agent AS agent FROM usage_rollup_installs) s
			WHERE s.timezone_id = ` + tzArg + ` AND s.session_id IN (` + strings.Join(idArgs, ",") + `)`
		rows, err := conn.QueryContext(ctx, query, b.Args()...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sessionID string
			var item forwardInstall
			var isAutomated int
			if err := rows.Scan(
				&sessionID, &item.sourceChangeRevision, &item.sourcePricing,
				&item.pricingInputs, &item.pricingHash,
				&item.baked.Agent, &item.baked.StartedAt, &item.baked.Project,
				&item.baked.Machine, &item.baked.GitBranch, &isAutomated,
				&item.baked.UserMessageCount, &item.baked.GroupKey,
				&item.baked.GroupLabel, &item.passesFilter,
			); err != nil {
				return err
			}
			item.baked.IsAutomated = isAutomated != 0
			found[sessionID] = item
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	pricing := NewUsagePricingIdentities(resolver)
	sessionIndex := make(map[string]int, len(snapshot.Sessions))
	for i, session := range snapshot.Sessions {
		sessionIndex[session.ID] = i
	}
	cloned := false
	for _, sessionID := range changedIDs {
		item, ok := found[sessionID]
		if !ok {
			return &usageCacheMissingSessionError{SessionID: sessionID}
		}
		required := installs[sessionID]
		if item.sourceChangeRevision < snapshot.ChangeRevision ||
			item.sourceChangeRevision < required.SourceChangeRevision ||
			item.sourcePricing != snapshot.PricingIdentity {
			return fmt.Errorf("%w: usage rollup session %s changed before read",
				errUsageCacheSourceChanged, sessionID)
		}
		expectedHash, err := pricing.ForEncoded(item.pricingInputs)
		if err != nil {
			return err
		}
		if item.pricingHash != expectedHash {
			return fmt.Errorf("%w: usage rollup session %s changed before read",
				errUsageCacheSourceChanged, sessionID)
		}
		idx, hasSession := sessionIndex[sessionID]
		if !hasSession {
			continue
		}
		if canRefreshFilter {
			if !cloned {
				snapshot.Sessions = slices.Clone(snapshot.Sessions)
				cloned = true
			}
			session := &snapshot.Sessions[idx]
			session.Agent = item.baked.Agent
			session.StartedAt = item.baked.StartedAt
			session.Project = item.baked.Project
			session.Machine = item.baked.Machine
			session.GitBranch = item.baked.GitBranch
			session.IsAutomated = item.baked.IsAutomated
			session.UserMessageCount = item.baked.UserMessageCount
			session.GroupKey = item.baked.GroupKey
			session.PassesFilter = item.passesFilter
			session.StartedAtMillis = nil
			session.StartedAtNanos = nil
			if millis, _, _ := usagefacts.ParseTimestamp(session.StartedAt); millis != nil {
				session.StartedAtMillis = millis
				session.StartedAtNanos = usagefacts.ParseTimestampNanos(session.StartedAt)
			}
			continue
		}
		want := bakedUsageSession(snapshot.Sessions[idx])
		got := item.baked
		if filter.MinUserMessages == 0 && !filter.ExcludeOneShot {
			want.UserMessageCount = got.UserMessageCount
		}
		if want != got {
			return fmt.Errorf("%w: usage rollup session %s changed before read",
				errUsageCacheSourceChanged, sessionID)
		}
	}
	return nil
}

func verifyUsageRollupInstall(
	sessionID string, installs map[string]usageRollupInstall,
	current map[int64]usageRollupInstall,
) error {
	required, ok := installs[sessionID]
	if !ok {
		return &usageCacheMissingSessionError{SessionID: sessionID}
	}
	install, ok := current[required.ID]
	if !ok {
		return &usageCacheMissingSessionError{SessionID: sessionID}
	}
	// The write sequence identifies the exact rows whose source and baked
	// metadata Ensure checked. A different sequence can belong to a build from
	// an older archive snapshot, even when its number is higher.
	if install.InstallRevision != required.InstallRevision ||
		install.PricingHash != required.PricingHash {
		return fmt.Errorf("%w: usage rollup session %s changed before read",
			errUsageCacheSourceChanged, sessionID)
	}
	return nil
}

func readUsageDailyRollups(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	snapshot usageQuerySnapshot, filter UsageFilter,
	installIDs []int64, restriction string, ownerArgs ...any,
) (usageFactsResult, error) {
	from, to := usageRollupDateBounds(snapshot)
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	fromSQL := `FROM usage_daily_rollups r JOIN usage_rollup_installs i ON i.id = r.rollup_install_id`
	if len(installIDs) > 0 {
		raw, err := json.Marshal(installIDs)
		if err != nil {
			return usageFactsResult{}, err
		}
		fromSQL = `FROM json_each(` + b.Add(string(raw)) + `) ids
			CROSS JOIN usage_rollup_installs i ON i.id = ids.value
			CROSS JOIN usage_daily_rollups r ON r.rollup_install_id = i.id`
	}
	where := `i.timezone_id=` + b.Add(timezoneID)
	if from != "" {
		where += ` AND r.local_date>=` + b.Add(from)
	}
	if to != "" {
		where += ` AND r.local_date<=` + b.Add(to)
	}
	rows, err := conn.QueryContext(ctx, `SELECT i.session_id, r.local_date,
		r.reported_model, r.provider_id, r.priced_model, r.matched_pattern, r.rate_ok,
		r.pricing_timestamp,
		r.input_tokens, r.output_tokens, r.reasoning_tokens,
		r.cache_creation_tokens, r.cache_read_tokens,
		r.estimated_cost_microdollars, r.savings_microdollars,
		r.authoritative_cost_microdollars, r.computed_request_count,
		r.computed_aggregate_count, r.reported_count, r.base_request_count,
		r.band_threshold, r.discarded_snapshot_output_tokens
		`+fromSQL+`
		WHERE `+where+restriction+`
		ORDER BY r.local_date, i.session_id, r.reported_model,
			r.provider_id, r.band_threshold`,
		append(b.Args(), ownerArgs...)...)
	if err != nil {
		return usageFactsResult{}, err
	}
	defer rows.Close()
	sessions := usageRollupSessionMap(snapshot)
	result := usageFactsResult{
		Groups:           make([]usageFactsGroup, 0, len(snapshot.Sessions)),
		MatchingSessions: make(map[string]UsageSessionInfo, len(snapshot.Sessions)),
	}
	if err := scanUsageDailyRollupRows(rows, sessions, filter, &result); err != nil {
		return usageFactsResult{}, err
	}
	return result, nil
}

func scanUsageDailyRollupRows(
	rows *sql.Rows, sessions map[string]*UsageQuerySession,
	filter UsageFilter, result *usageFactsResult,
) error {
	for rows.Next() {
		var group usageFactsGroup
		var rateOK int
		var authoritative, band sql.NullInt64
		if err := rows.Scan(&group.SessionID, &group.Date, &group.Model,
			&group.ProviderID, &group.PricedModel, &group.MatchedPattern, &rateOK,
			&group.PricingTimestamp,
			&group.InputTokens, &group.OutputTokens, &group.ReasoningTokens,
			&group.CacheCreationTokens, &group.CacheReadTokens,
			&group.CostMicrodollars, &group.SavingsMicrodollars, &authoritative,
			&group.ComputedRequestCount, &group.ComputedAggregateCount,
			&group.ReportedCount, &group.BaseRequestCount, &band,
			&group.DiscardedSnapshotOutputTokens); err != nil {
			return err
		}
		session, ok := sessions[group.SessionID]
		if !ok || !session.PassesFilter || !usageRollupModelPasses(filter, group.Model) {
			continue
		}
		group.Project, group.Agent, group.Machine, group.GitBranch = session.Project, session.Agent, session.Machine, session.GitBranch
		group.RateOK = rateOK != 0
		if authoritative.Valid {
			value := authoritative.Int64
			group.AuthoritativeCostMicrodollars = &value
		}
		if band.Valid && band.Int64 >= 0 {
			value := int(band.Int64)
			group.BandThreshold = &value
		}
		result.Groups = append(result.Groups, group)
		result.MatchingSessions[group.SessionID] = UsageSessionInfo{
			Project: group.Project, Agent: group.Agent,
		}
	}
	return rows.Err()
}

func readUsageRollupExceptions(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	snapshot usageQuerySnapshot, filter UsageFilter,
) ([]usageRollupFact, error) {
	from, to := usageRollupDateBounds(snapshot)
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	where := `i.timezone_id=` + b.Add(timezoneID)
	if from != "" {
		where += ` AND e.local_date>=` + b.Add(from)
	}
	if to != "" {
		where += ` AND e.local_date<=` + b.Add(to)
	}
	if !snapshot.exactAccountRevision || snapshot.CursorHighWater == 0 {
		where += ` AND (i.session_id != ` + b.Add(usageRollupCursorSessionID) + ` OR e.fact_index <= ` + b.Add(snapshot.CursorHighWater) + `)`
	}
	rows, err := conn.QueryContext(ctx, `SELECT e.cached_session_id, e.fact_index,
		e.source_session_id, e.local_date, e.source, e.message_ordinal,
		e.timestamp_ms, e.timestamp_ns, e.raw_timestamp, e.uses_session_start,
		e.model, e.provider_id, e.input_tokens, e.output_tokens, e.reasoning_tokens,
		e.cache_creation_tokens, e.cache_creation_1h_tokens,
		e.cache_read_tokens, e.web_search_requests,
		e.reported_cost_microdollars, e.cost_source, e.cost_status, e.request_scoped,
		e.is_headless, e.claude_message_id, e.claude_request_id, e.source_uuid,
		e.usage_dedup_key, e.ranking_output_tokens
		FROM usage_rollup_exceptions e
		JOIN usage_rollup_installs i ON i.id = e.rollup_install_id
		WHERE `+where+`
		GROUP BY e.rollup_install_id, e.cached_session_id, e.fact_index
		ORDER BY e.cached_session_id, e.fact_index`,
		b.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []usageRollupFact
	var sessions map[string]*UsageQuerySession
	for rows.Next() {
		var fact usageRollupFact
		var ordinal, millis, nanos, reported sql.NullInt64
		var usesStart, requestScoped, isHeadless int
		if err := rows.Scan(&fact.CachedSessionID, &fact.FactIndex,
			&fact.SourceSessionID, &fact.LocalDate, &fact.Fact.Source, &ordinal,
			&millis, &nanos, &fact.Fact.RawTimestamp, &usesStart, &fact.Model,
			&fact.Fact.ProviderID, &fact.Fact.InputTokens, &fact.Fact.OutputTokens,
			&fact.Fact.ReasoningTokens, &fact.Fact.CacheCreationTokens,
			&fact.Fact.CacheCreation1hTokens,
			&fact.Fact.CacheReadTokens, &fact.Fact.WebSearchRequests, &reported,
			&fact.Fact.CostSource, &fact.Fact.CostStatus, &requestScoped, &isHeadless,
			&fact.Fact.ClaudeMessageID,
			&fact.Fact.ClaudeRequestID, &fact.Fact.SourceUUID,
			&fact.Fact.UsageDedupKey, &fact.Fact.RankingOutputTokens); err != nil {
			return nil, err
		}
		if sessions == nil {
			sessions = usageRollupSessionMap(snapshot)
		}
		if _, ok := sessions[fact.SourceSessionID]; !ok &&
			fact.SourceSessionID != "" {
			continue
		}
		if ordinal.Valid {
			value := int(ordinal.Int64)
			fact.Fact.MessageOrdinal = &value
		}
		if millis.Valid {
			value := millis.Int64
			fact.Fact.TimestampMillis = &value
			fact.EffectiveMillis = &value
		}
		if nanos.Valid {
			value := nanos.Int64
			fact.Fact.TimestampNanos = &value
			fact.EffectiveNanos = &value
		}
		if reported.Valid {
			value := reported.Int64
			fact.Fact.ReportedCostMicrodollars = &value
		}
		fact.Fact.UsesSessionStart = usesStart != 0
		fact.Fact.RequestScoped = requestScoped != 0
		fact.IsHeadless = isHeadless != 0
		fact.Fact.TokenEligible = true
		fact.DedupTimestamp = fact.Fact.RawTimestamp
		session := sessions[fact.SourceSessionID]
		if session == nil {
			session = &UsageQuerySession{}
		}
		fact.Agent = session.Agent
		if fact.SourceSessionID == "" {
			fact.Agent = fact.Fact.Source
		}
		fact.AttributionSessionID = fact.SourceSessionID
		if fact.Fact.UsesSessionStart {
			fact.EffectiveMillis, fact.EffectiveNanos = session.StartedAtMillis, session.StartedAtNanos
			fact.DedupTimestamp = session.StartedAt
		}
		result = append(result, fact)
	}
	return result, rows.Err()
}

func (cache *UsageCache) usageRollupActivityQuery(
	ctx context.Context, prepared UsagePreparedWindow, filter UsageFilter,
	resolver *export.PricingResolver,
) (map[string]UsageSessionInfo, bool, error) {
	snapshot := prepared.Snapshot
	conn, err := cache.DB.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return nil, false, err
	}
	committed := false
	defer func() {
		if !committed {
			// Roll back even after cancellation so the pooled connection is clean.
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	if err := verifyUsageResetEpoch(ctx, conn, snapshot.resetEpoch); err != nil {
		return nil, false, err
	}
	if len(snapshot.Sessions) == 0 {
		return make(map[string]UsageSessionInfo), false, nil
	}
	identity := UsageTimezoneIdentityFor(snapshot.location, snapshot.Intervals)
	timezoneID, usedForward, err := verifyUsageRollupQueryWithOptions(
		ctx, conn, identity.Key, &snapshot, prepared.Installs, filter, resolver,
		prepared.allowForwardInstalls,
	)
	if err != nil {
		return nil, false, err
	}
	from, to := usageRollupDateBounds(snapshot)
	rows, err := conn.QueryContext(ctx, `SELECT i.session_id, a.model
		FROM usage_activity_rollups a
		JOIN usage_rollup_installs i ON i.id = a.rollup_install_id
		WHERE i.timezone_id = ? AND (? = '' OR a.local_date >= ?)
		  AND (? = '' OR a.local_date <= ?)
		GROUP BY i.session_id, a.model`, timezoneID, from, from, to, to)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	sessions := usageRollupSessionMap(snapshot)
	result := make(map[string]UsageSessionInfo)
	for rows.Next() {
		var sessionID, model string
		if err := rows.Scan(&sessionID, &model); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		session, ok := sessions[sessionID]
		if ok && session.PassesFilter && usageRollupModelPasses(filter, model) {
			result[sessionID] = UsageSessionInfo{
				Project: session.Project, Agent: session.Agent,
			}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, false, err
	}
	committed = true
	return result, usedForward, nil
}

// readUsageAccountTotals reads the priced account rows that pass the
// filter's account rules. A snapshot without account rows reads none.
func readUsageAccountTotals(
	ctx context.Context, conn *sql.Conn, timezoneID int64,
	snapshot usageQuerySnapshot, filter UsageFilter,
) ([]usageAccountTotal, error) {
	if snapshot.CursorHighWater == 0 || !usageCursorIncluded(filter) {
		return nil, nil
	}
	from, to := usageRollupDateBounds(snapshot)
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	where := `i.timezone_id=` + b.Add(timezoneID) +
		` AND i.session_id=` + b.Add(usageRollupCursorSessionID)
	if from != "" {
		where += ` AND t.local_date>=` + b.Add(from)
	}
	if to != "" {
		where += ` AND t.local_date<=` + b.Add(to)
	}
	rows, err := conn.QueryContext(ctx, `SELECT t.local_date, t.agent,
		t.is_headless, t.reported_model, t.provider_id, t.priced_model,
		t.matched_pattern, t.rate_ok, t.rate_hash, t.band_threshold,
		t.pricing_key, t.pricing_timestamp, t.input_tokens, t.output_tokens,
		t.reasoning_tokens, t.cache_creation_tokens, t.cache_read_tokens,
		t.estimated_cost_microdollars, t.savings_microdollars,
		t.computed_request_count, t.computed_aggregate_count,
		t.reported_count, t.base_request_count
		FROM usage_rollup_account_totals t
		JOIN usage_rollup_installs i ON i.id = t.rollup_install_id
		WHERE `+where, b.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents, excludedAgents := db.CSVFilterValues(filter.Agent), db.CSVFilterValues(filter.ExcludeAgent)
	var result []usageAccountTotal
	for rows.Next() {
		var row usageAccountTotal
		var headless, rateOK, band int
		if err := rows.Scan(&row.LocalDate, &row.Agent, &headless,
			&row.ReportedModel, &row.ProviderID, &row.PricedModel,
			&row.MatchedPattern, &rateOK, &row.RateHash, &band,
			&row.PricingKey, &row.PricingTimestamp, &row.InputTokens,
			&row.OutputTokens, &row.ReasoningTokens, &row.CacheCreationTokens,
			&row.CacheReadTokens, &row.CostMicrodollars, &row.SavingsMicrodollars,
			&row.ComputedRequestCount, &row.ComputedAggregateCount,
			&row.ReportedCount, &row.BaseRequestCount); err != nil {
			return nil, err
		}
		row.IsHeadless, row.RateOK = headless != 0, rateOK != 0
		if band >= 0 {
			row.BandThreshold = &band
		}
		if (len(agents) > 0 && !slices.Contains(agents, row.Agent)) ||
			slices.Contains(excludedAgents, row.Agent) ||
			!usageCursorAutomatedScopePasses(filter, row.IsHeadless) ||
			!usageRollupModelPasses(filter, row.ReportedModel) {
			continue
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func aggregateUsageRollupExceptions(
	facts []usageRollupFact, accounts []usageAccountTotal,
	snapshot usageQuerySnapshot, filter UsageFilter,
	resolver *export.PricingResolver, evidence *usageFactsResult,
) ([]usageFactsGroup, error) {
	if len(facts) == 0 && len(accounts) == 0 {
		return nil, nil
	}
	sessions := usageRollupSessionMap(snapshot)
	plain, general, discarded := rankUsageRollupSnapshots(facts)
	plain = filterUsageRollupOwners(plain, sessions, filter)
	general = filterUsageRollupOwners(general, sessions, filter)
	general = deduplicateUsageRollupGeneral(general, sessions, evidence.PairwiseEvidence, snapshot.MissingTimestampsLast)
	survivors := slices.Concat(plain, general)
	type key struct {
		session, agent, date, model, providerID, priced, pattern, rateHash string
		rateOK                                                             bool
		band                                                               int
	}
	groups := make(map[key]*usageFactsGroup)
	// pricingKeys holds the dedup key of the fact that set each group's
	// PricingTimestamp, so stored account totals can pick the same fact.
	pricingKeys := make(map[key]string)
	type authoritativeCandidate struct {
		fact  usageRollupFact
		cost  int64
		group *usageFactsGroup
	}
	authoritative := make(map[string]authoritativeCandidate)
	rateMemo := NewUsageRateMemo(resolver)
	for _, fact := range survivors {
		priced, err := PriceUsageFactWithMemo(UsagePriceInput{
			Fact: fact.Fact, Timestamp: fact.Fact.RawTimestamp,
			ReportedModel: fact.Model,
			ProviderID:    fact.Fact.ProviderID,
		}, resolver, rateMemo)
		if err != nil {
			return nil, err
		}
		band := -1
		if priced.BandThreshold != nil {
			band = *priced.BandThreshold
		}
		itemKey := key{
			fact.AttributionSessionID, fact.Agent, fact.LocalDate, fact.Model,
			fact.Fact.ProviderID,
			priced.PricedModel, priced.MatchedPattern, priced.rateHash(),
			priced.RateOK, band,
		}
		group := groups[itemKey]
		if group == nil {
			var session UsageQuerySession
			if captured := sessions[fact.AttributionSessionID]; captured != nil {
				session = *captured
			}
			if fact.AttributionSessionID == "" {
				session.Agent = fact.Agent
			}
			group = &usageFactsGroup{
				SessionID: fact.AttributionSessionID, Date: fact.LocalDate,
				Project: session.Project, Agent: session.Agent, Machine: session.Machine,
				GitBranch:  session.GitBranch,
				ProviderID: fact.Fact.ProviderID,
				Model:      fact.Model, PricedModel: priced.PricedModel,
				MatchedPattern: priced.MatchedPattern, RateOK: priced.RateOK,
				PricingTimestamp:              fact.Fact.RawTimestamp,
				BandThreshold:                 priced.BandThreshold,
				DiscardedSnapshotOutputTokens: discarded,
			}
			groups[itemKey] = group
			pricingKeys[itemKey] = usageRollupGeneralKey(fact)
		} else if group.PricingTimestamp == "" {
			group.PricingTimestamp = fact.Fact.RawTimestamp
			pricingKeys[itemKey] = usageRollupGeneralKey(fact)
		}
		if err := addUsageFactToGroup(group, fact, priced); err != nil {
			return nil, err
		}
		if priced.AuthoritativeCost != nil {
			candidate, exists := authoritative[fact.AttributionSessionID]
			if !exists || usageFactTimestampOrder(snapshot.MissingTimestampsLast, compareUsageAuthoritativeOrder)(candidate.fact, fact) < 0 {
				authoritative[fact.AttributionSessionID] = authoritativeCandidate{
					fact: fact, cost: priced.AuthoritativeCost.Microdollars, group: group,
				}
			}
		}
	}
	// Survivors iterate general keys in order, so the first fact that set a
	// group's timestamp has its lowest key. A stored total takes over when
	// its own lowest key sorts first.
	for i := range accounts {
		row := &accounts[i]
		band := -1
		if row.BandThreshold != nil {
			band = *row.BandThreshold
		}
		itemKey := key{
			"", row.Agent, row.LocalDate, row.ReportedModel, row.ProviderID,
			row.PricedModel, row.MatchedPattern, row.RateHash, row.RateOK, band,
		}
		group := groups[itemKey]
		if group == nil {
			group = &usageFactsGroup{
				Date: row.LocalDate, Agent: row.Agent,
				ProviderID: row.ProviderID, Model: row.ReportedModel,
				PricedModel: row.PricedModel, MatchedPattern: row.MatchedPattern,
				RateOK: row.RateOK, BandThreshold: row.BandThreshold,
				DiscardedSnapshotOutputTokens: discarded,
			}
			groups[itemKey] = group
		}
		if row.PricingTimestamp != "" && (group.PricingTimestamp == "" ||
			row.PricingKey < pricingKeys[itemKey]) {
			group.PricingTimestamp = row.PricingTimestamp
			pricingKeys[itemKey] = row.PricingKey
		}
		if err := addUsageContributionToGroup(group, row.usageDailyContribution); err != nil {
			return nil, err
		}
	}
	for _, group := range groups {
		group.AuthoritativeCostMicrodollars = nil
	}
	for _, candidate := range authoritative {
		value := candidate.cost
		candidate.group.AuthoritativeCostMicrodollars = &value
	}
	result := make([]usageFactsGroup, 0, len(groups))
	for _, group := range groups {
		result = append(result, *group)
	}
	return result, nil
}

func compareUsageAuthoritativeOrder(left, right usageRollupFact) int {
	if order := cmp.Compare(left.DedupTimestamp, right.DedupTimestamp); order != 0 {
		return order
	}
	if order := cmp.Compare(left.SourceSessionID, right.SourceSessionID); order != 0 {
		return order
	}
	leftOrdinal, rightOrdinal := -1, -1
	if left.Fact.MessageOrdinal != nil {
		leftOrdinal = *left.Fact.MessageOrdinal
	}
	if right.Fact.MessageOrdinal != nil {
		rightOrdinal = *right.Fact.MessageOrdinal
	}
	if order := cmp.Compare(leftOrdinal, rightOrdinal); order != 0 {
		return order
	}
	return compareUsageRollupFactIdentity(left, right)
}

func rankUsageRollupSnapshots(
	facts []usageRollupFact,
) (plain, general []usageRollupFact, discarded int64) {
	type survivorRef struct {
		index   int
		general bool
	}
	type snapshotGroup struct {
		first int
		rest  []int
	}
	// Keep only indexes in the grouping map. usageRollupFact is intentionally
	// wide enough to resolve every dedup edge; copying it into each group made
	// warm aggregate reads allocate another full exception set.
	bySnapshot := make(map[string]snapshotGroup)
	survivors := make([]survivorRef, 0, len(facts))
	for index := range facts {
		key := usageRollupSnapshotKey(facts[index])
		if key == "" {
			survivors = append(survivors, survivorRef{index: index, general: usageRollupGeneralKey(facts[index]) != ""})
			continue
		}
		group, exists := bySnapshot[key]
		if !exists {
			bySnapshot[key] = snapshotGroup{first: index}
			continue
		}
		group.rest = append(group.rest, index)
		bySnapshot[key] = group
	}
	keys := db.SortedKeys(bySnapshot)
	for _, key := range keys {
		group := bySnapshot[key]
		if len(group.rest) == 0 {
			member := facts[group.first]
			survivors = append(survivors, survivorRef{
				index: group.first, general: usageRollupGeneralKey(member) != "",
			})
			continue
		}
		attribution := facts[group.first]
		winnerIndex := group.first
		winner := attribution
		for _, index := range group.rest {
			member := facts[index]
			if compareUsageSnapshotAttribution(member, attribution) < 0 {
				attribution = member
			}
			if compareUsageSnapshotWinner(member, winner) > 0 {
				winnerIndex = index
				winner = member
			}
		}
		winner.AttributionSessionID = attribution.SourceSessionID
		first := facts[group.first]
		winner.Fact.WebSearchRequests = max(
			winner.Fact.WebSearchRequests, first.Fact.WebSearchRequests)
		if usageRollupFactIdentity(first) != usageRollupFactIdentity(winner) {
			discarded += first.Fact.OutputTokens
		}
		for _, index := range group.rest {
			member := facts[index]
			winner.Fact.WebSearchRequests = max(
				winner.Fact.WebSearchRequests, member.Fact.WebSearchRequests)
			if usageRollupFactIdentity(member) != usageRollupFactIdentity(winner) {
				discarded += member.Fact.OutputTokens
			}
		}
		facts[winnerIndex] = winner
		survivors = append(survivors, survivorRef{
			index: winnerIndex, general: winner.Fact.UsageDedupKey != "",
		})
	}

	// Compact survivors into the input backing array in source order. The nth
	// survivor's source index is always at least n, so no unread survivor is
	// overwritten. Partitioning that compacted prefix then gives both result
	// slices without allocating another wide-fact backing array.
	slices.SortFunc(survivors, func(a, b survivorRef) int {
		return cmp.Compare(a.index, b.index)
	})
	classes := make([]bool, len(survivors))
	plainCount := 0
	for output, survivor := range survivors {
		facts[output] = facts[survivor.index]
		classes[output] = survivor.general
		if !survivor.general {
			plainCount++
		}
	}
	left, right := 0, len(survivors)-1
	for left < plainCount {
		if !classes[left] {
			left++
			continue
		}
		for classes[right] {
			right--
		}
		facts[left], facts[right] = facts[right], facts[left]
		classes[left], classes[right] = classes[right], classes[left]
		left++
		right--
	}
	return facts[:plainCount], facts[plainCount:len(survivors)], discarded
}

func filterUsageRollupOwners(
	facts []usageRollupFact, sessions map[string]*UsageQuerySession,
	filter UsageFilter,
) []usageRollupFact {
	result := facts[:0]
	agents, excludedAgents := db.CSVFilterValues(filter.Agent), db.CSVFilterValues(filter.ExcludeAgent)
	for _, fact := range facts {
		if fact.AttributionSessionID == "" {
			if usageCursorIncluded(filter) &&
				(len(agents) == 0 || slices.Contains(agents, fact.Agent)) &&
				!slices.Contains(excludedAgents, fact.Agent) &&
				usageCursorAutomatedScopePasses(filter, fact.IsHeadless) &&
				usageRollupModelPasses(filter, fact.Model) {
				result = append(result, fact)
			}
			continue
		}
		owner, ok := sessions[fact.AttributionSessionID]
		if ok && owner.PassesFilter && usageRollupModelPasses(filter, fact.Model) {
			fact.Agent = owner.Agent
			result = append(result, fact)
		}
	}
	return result
}

func usageCursorAutomatedScopePasses(filter UsageFilter, isHeadless bool) bool {
	switch db.NormalizeAutomatedScope(filter.AutomatedScope, filter.ExcludeAutomated) {
	case "human":
		return !isHeadless
	case "automated":
		return isHeadless
	default:
		return true
	}
}

func deduplicateUsageRollupGeneral(facts []usageRollupFact, sessions map[string]*UsageQuerySession, sides *UsagePairwiseSides, missingLast bool) []usageRollupFact {
	byKey := make(map[string][]usageRollupFact)
	for _, fact := range facts {
		byKey[usageRollupGeneralKey(fact)] = append(
			byKey[usageRollupGeneralKey(fact)], fact)
	}
	keys := db.SortedKeys(byKey)
	result := make([]usageRollupFact, 0, len(keys))
	for _, key := range keys {
		winner := slices.MinFunc(byKey[key], usageFactTimestampOrder(missingLast, compareUsageGeneralWinner))
		if sides != nil {
			for _, fact := range byKey[key] {
				var project, winnerProject string
				if session := sessions[fact.AttributionSessionID]; session != nil {
					project = session.Project
				}
				if session := sessions[winner.AttributionSessionID]; session != nil {
					winnerProject = session.Project
				}
				sides.MarkDifference(fact.Model, project, winner.Model, winnerProject)
			}
		}
		result = append(result, winner)
	}
	return result
}

func addUsageFactToGroup(
	group *usageFactsGroup, fact usageRollupFact, priced usagePriceResult,
) error {
	row := usageDailyContribution{}
	if err := addUsageFactToDailyContribution(&row, fact, priced); err != nil {
		return err
	}
	return addUsageContributionToGroup(group, row)
}

func addUsageContributionToGroup(
	group *usageFactsGroup, row usageDailyContribution,
) error {
	fields := []struct {
		target *int64
		value  int64
	}{
		{&group.InputTokens, row.InputTokens},
		{&group.OutputTokens, row.OutputTokens},
		{&group.ReasoningTokens, row.ReasoningTokens},
		{&group.CacheCreationTokens, row.CacheCreationTokens},
		{&group.CacheReadTokens, row.CacheReadTokens},
		{&group.CostMicrodollars, row.CostMicrodollars},
		{&group.SavingsMicrodollars, row.SavingsMicrodollars},
	}
	for _, field := range fields {
		value, err := addUsageInt64(*field.target, field.value)
		if err != nil {
			return err
		}
		*field.target = value
	}
	if row.AuthoritativeCostMicrodollars != nil &&
		(group.AuthoritativeCostMicrodollars == nil ||
			*row.AuthoritativeCostMicrodollars > *group.AuthoritativeCostMicrodollars) {
		value := *row.AuthoritativeCostMicrodollars
		group.AuthoritativeCostMicrodollars = &value
	}
	group.ComputedRequestCount += row.ComputedRequestCount
	group.ComputedAggregateCount += row.ComputedAggregateCount
	group.ReportedCount += row.ReportedCount
	group.BaseRequestCount += row.BaseRequestCount
	return nil
}

func compareUsageSnapshotAttribution(left, right usageRollupFact) int {
	if order := compareNullableInt64(left.effectiveMillis(), right.effectiveMillis(), true); order != 0 {
		return order
	}
	if order := compareNullableInt64(left.EffectiveNanos, right.EffectiveNanos, true); order != 0 {
		return order
	}
	return compareUsageFactTies(left, right)
}

func compareUsageSnapshotWinner(left, right usageRollupFact) int {
	if order := cmp.Compare(usageSnapshotRankingOutput(left.Fact), usageSnapshotRankingOutput(right.Fact)); order != 0 {
		return order
	}
	if order := compareNullableInt64(left.effectiveMillis(), right.effectiveMillis(), false); order != 0 {
		return order
	}
	if order := compareNullableInt64(left.EffectiveNanos, right.EffectiveNanos, false); order != 0 {
		return order
	}
	return compareUsageFactTies(left, right)
}

func compareUsageGeneralWinner(left, right usageRollupFact) int {
	if order := cmp.Compare(left.DedupTimestamp, right.DedupTimestamp); order != 0 {
		return order
	}
	return compareUsageFactTies(left, right)
}

// usageFactTimestampOrder keeps SQLite's empty-first string order unless the
// source sorts missing timestamps after dated ones.
func usageFactTimestampOrder(missingLast bool, compare func(left, right usageRollupFact) int) func(left, right usageRollupFact) int {
	if !missingLast {
		return compare
	}
	return func(left, right usageRollupFact) int {
		switch {
		case left.DedupTimestamp == "" && right.DedupTimestamp != "":
			return 1
		case left.DedupTimestamp != "" && right.DedupTimestamp == "":
			return -1
		}
		return compare(left, right)
	}
}

func compareUsageFactTies(left, right usageRollupFact) int {
	values := [][2]string{
		{left.SourceSessionID, right.SourceSessionID},
		{left.Fact.Source, right.Fact.Source},
		{left.Fact.SourceUUID, right.Fact.SourceUUID},
		{left.Fact.UsageDedupKey, right.Fact.UsageDedupKey},
	}
	leftOrdinal, rightOrdinal := -1, -1
	if left.Fact.MessageOrdinal != nil {
		leftOrdinal = *left.Fact.MessageOrdinal
	}
	if right.Fact.MessageOrdinal != nil {
		rightOrdinal = *right.Fact.MessageOrdinal
	}
	orders := []int{
		cmp.Compare(values[0][0], values[0][1]),
		cmp.Compare(leftOrdinal, rightOrdinal),
	}
	for _, pair := range values[1:] {
		orders = append(orders, cmp.Compare(pair[0], pair[1]))
	}
	orders = append(orders, cmp.Compare(left.FactIndex, right.FactIndex))
	for _, order := range orders {
		if order != 0 {
			return order
		}
	}
	return 0
}

func compareNullableInt64(left, right *int64, nilHigh bool) int {
	if left == nil || right == nil {
		if left == right {
			return 0
		}
		if left == nil {
			if nilHigh {
				return 1
			}
			return -1
		}
		if nilHigh {
			return -1
		}
		return 1
	}
	return cmp.Compare(*left, *right)
}

func compareUsageFactsGroup(left, right usageFactsGroup) int {
	for _, pair := range [][2]string{
		{left.Date, right.Date},
		{left.SessionID, right.SessionID},
		{left.GitBranch, right.GitBranch},
		{left.Model, right.Model},
		{left.ProviderID, right.ProviderID},
	} {
		if order := cmp.Compare(pair[0], pair[1]); order != 0 {
			return order
		}
	}
	return 0
}

func usageRollupModelPasses(filter UsageFilter, model string) bool {
	if values := db.CSVFilterValues(filter.Model); len(values) > 0 && !slices.Contains(values, model) {
		return false
	}
	return !slices.Contains(db.CSVFilterValues(filter.ExcludeModel), model)
}

func usageRollupSessionMap(snapshot usageQuerySnapshot) map[string]*UsageQuerySession {
	result := make(map[string]*UsageQuerySession, len(snapshot.Sessions))
	for i := range snapshot.Sessions {
		session := &snapshot.Sessions[i]
		result[session.ID] = session
	}
	return result
}

func usageRollupDateBounds(snapshot usageQuerySnapshot) (string, string) {
	if len(snapshot.Intervals) == 0 {
		return "", ""
	}
	return snapshot.Intervals[0].FromLocalDate,
		snapshot.Intervals[len(snapshot.Intervals)-1].ToLocalDate
}

// SessionTotal keeps zero cost distinct from a missing cost for each source.
type SessionTotal struct {
	Revision           int64
	Computed, Reported sql.NullInt64
}

// CurrentSessionTotals reads only installed totals that match the archive and
// its prices. A session omitted from the result needs request-level pricing.
func CurrentSessionTotals(ctx context.Context, conn *sql.Conn, snapshot UsageSourceSnapshot, ids []string) (map[string]SessionTotal, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	fills, err := readUsageCachedSessions(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	identity := UsageTimezoneIdentityFor(snapshot.location, snapshot.Intervals)
	pricing := NewUsagePricingIdentities(export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest))
	var installs []int64
	for start := 0; start < len(snapshot.Versions); start += usageLongRefreshLimit {
		end := min(start+usageLongRefreshLimit, len(snapshot.Versions))
		batch := snapshot
		batch.Versions, batch.Sessions = snapshot.Versions[start:end], snapshot.Sessions[start:end]
		items, stale, err := readUsageRollupInstalls(ctx, tx, identity, batch, fills, pricing)
		if err != nil {
			return nil, err
		}
		for _, v := range batch.Versions {
			if fill, ok := fills[v.SessionID]; ok && fill.source.Equal(v) && !stale[v.SessionID] {
				installs = append(installs, items[v.SessionID].ID)
			}
		}
	}
	if len(installs) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(installs)
	if err != nil {
		return nil, err
	}
	// A mixed daily row has a single cost, so it can't tell us how much
	// belongs to each source. Keep those sessions on the request path.
	rows, err := tx.QueryContext(ctx, `SELECT i.session_id, i.fact_install_revision,
		sum(CASE WHEN d.reported_count = 0 AND (d.input_tokens OR d.output_tokens OR d.reasoning_tokens
			OR d.cache_creation_tokens OR d.cache_read_tokens OR d.web_search_requests)
			THEN d.estimated_cost_microdollars END),
		sum(CASE WHEN d.reported_count > 0 THEN d.estimated_cost_microdollars END)
		FROM usage_rollup_installs i LEFT JOIN usage_daily_rollups d ON d.rollup_install_id = i.id
		WHERE i.id IN (SELECT value FROM json_each(?)) AND i.has_authoritative = 0
		AND NOT EXISTS (SELECT 1 FROM usage_rollup_exceptions e WHERE e.rollup_install_id = i.id)
		GROUP BY i.id
		HAVING count(d.rollup_install_id) = sum(CASE WHEN
			(d.computed_request_count + d.computed_aggregate_count > 0 AND d.reported_count = 0 AND d.rate_ok)
			OR (d.computed_request_count + d.computed_aggregate_count = 0 AND d.reported_count > 0)
			THEN 1 ELSE 0 END)`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	totals := make(map[string]SessionTotal, len(installs))
	for rows.Next() {
		var id string
		var total SessionTotal
		if err := rows.Scan(&id, &total.Revision, &total.Computed, &total.Reported); err != nil {
			return nil, err
		}
		totals[id] = total
	}
	return totals, rows.Err()
}

// SessionTotalsCurrent checks for replacements and for archive requests that
// weren't present when the cache classified shared requests.
func (store *Usage) SessionTotalsCurrent(ctx context.Context, snapshot UsageSourceSnapshot, totals map[string]SessionTotal, archive []activity.UsageIdentity) bool {
	cache, release, ok := store.UsageCache.AcquireExistingGeneration(snapshot.DatabaseID)
	if !ok {
		return false
	}
	defer release()
	conns, closeConns, err := ConversationCacheConns(ctx, cache.DB, 1)
	if err != nil {
		return false
	}
	defer closeConns()
	tx, err := conns[0].BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer tx.Rollback()
	ids := make([]string, 0, len(totals))
	for id := range totals {
		ids = append(ids, id)
	}
	current, err := MatchingUsageRevisions(ctx, tx, snapshot, ids)
	if err != nil {
		return false
	}
	for id, total := range totals {
		if current[id] != total.Revision {
			return false
		}
	}
	keys := newUsageDedupIdentitySet()
	for _, r := range archive {
		keys.add(r.ClaudeMessageID, r.ClaudeRequestID, r.SourceUUID, r.UsageDedupKey)
	}
	if keys.isEmpty() {
		return true
	}
	if err := prepareUsageDedupIdentities(ctx, tx, keys); err != nil {
		return false
	}
	sharers, err := findUsageDedupSharers(ctx, tx, nil)
	if err != nil {
		return false
	}
	for _, id := range sharers {
		if _, ok := totals[id]; ok {
			return false
		}
	}
	return true
}
