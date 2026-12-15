package db

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/timeutil"
	"go.kenn.io/agentsview/internal/usagefacts"
)

type usagePriceInput struct {
	Fact                                 usagefacts.Fact
	Timestamp, ReportedModel, ProviderID string
}

type usagePriceResult struct {
	PricedModel, MatchedPattern        string
	RateOK                             bool
	Cost, Savings                      money.Money
	AuthoritativeCost                  *money.Money
	BandThreshold                      *int
	ComputedRequest, ComputedAggregate int
	Reported, BaseRequest              int
	// model, canonical and lookup are the exact pricing inputs behind Cost:
	// the plain resolution for reported rows and the billed resolution
	// otherwise. Provenance recording reuses lookup instead of resolving the
	// row again.
	model, canonical string
	lookup           export.PricingLookup
}

// rateHash fingerprints the rates behind Cost. Rollup grouping and
// persistence compute it on demand; provenance-only callers skip it.
func (p usagePriceResult) rateHash() string {
	return usageRateHash(
		p.model, p.PricedModel, p.MatchedPattern, p.lookup.Adjustment, p.RateOK, p.lookup.Rates)
}

type usageRollupFact struct {
	CachedSessionID      int64
	FactIndex            int
	SourceSessionID      string
	AttributionSessionID string
	LocalDate            string
	Model                string
	Agent                string
	IsHeadless           bool
	EffectiveMillis      *int64
	EffectiveNanos       *int64
	DedupTimestamp       string
	Fact                 usagefacts.Fact
}

type usageDailyContribution struct {
	AttributedSessionID, LocalDate             string
	ReportedModel, PricedModel, MatchedPattern string
	PricingTimestamp                           string
	RateOK                                     bool
	RateHash                                   string
	BandThreshold                              *int
	InputTokens, OutputTokens, ReasoningTokens int64
	CacheCreationTokens, CacheReadTokens       int64
	WebSearchRequests                          int64
	CostMicrodollars, SavingsMicrodollars      int64
	AuthoritativeCostMicrodollars              *int64
	ComputedRequestCount                       int
	ComputedAggregateCount                     int
	ReportedCount, BaseRequestCount            int
	DiscardedSnapshotOutputTokens              int64
	ProviderID                                 string
}

type usageActivityContribution struct {
	AttributedSessionID, LocalDate, Model string
	UserMessageCount                      int
}

type usageExceptionRow struct {
	GroupKind, GroupKey string
	Fact                usageRollupFact
}

type usageRollupBuild struct {
	SessionID, Agent, StartedAt string
	Project, Machine, GitBranch string
	GroupKey, GroupLabel        string
	IsAutomated                 bool
	UserMessageCount            int
	HasAuthoritative            bool
	// PricingInputs encodes the lookups Daily used; PricingHash is their identity.
	PricingInputs, PricingHash string
	Source                     usageSourceVersion
	FactRevision               int64
	CursorAfter                int64 // Installed Cursor fact revision, or zero for a full build.
	ExactAccountRevision       bool
	// AccountTotals hold priced account rows of a full external generation.
	// AccountCollisions are the keys kept as exceptions; an install aborts
	// when another key collides before it commits.
	AccountTotals     []usageAccountTotal
	AccountCollisions map[string]bool
	ChangeRevision    int64
	SourcePricing     string
	Daily             []usageDailyContribution
	Activity          []usageActivityContribution
	Exceptions        []usageExceptionRow
}

func priceUsageFact(
	input usagePriceInput, resolver *export.PricingResolver,
) (usagePriceResult, error) {
	return priceUsageFactWithMemo(input, resolver, nil)
}

func priceUsageFactWithMemo(
	input usagePriceInput, resolver *export.PricingResolver, memo *usageRateMemo,
) (usagePriceResult, error) {
	model := input.ReportedModel
	if model == "" {
		model = input.Fact.Model
	}
	var (
		canonicalModel string
		timestamp      time.Time
		rate           export.UsageRate
		hasMemoRate    bool
	)
	if memo != nil {
		rate, _ = memo.resolve(input.ProviderID, model, input.Timestamp)
		hasMemoRate = true
	} else {
		canonicalModel = usageLookupModel(model, input.Timestamp)
		timestamp = usagePricingTimestamp(input.Timestamp)
	}
	reported := input.Fact.ReportedCostMicrodollars
	copilot := input.Fact.CostSource == CopilotReportedCostSource
	// useReported is whether the row's own cost is its price. A
	// harness-recorded cost the catalog can beat is kept out of the charge.
	useReported := reported != nil && !copilot
	if useReported {
		useReported = ReportedCostForPricing(
			sql.NullInt64{Int64: *reported, Valid: true}, input.Fact.CostStatus,
			func() bool {
				if hasMemoRate {
					return rate.Catalog.OK
				}
				_, plain := resolver.ResolveAt(model, canonicalModel, timestamp)
				return plain.OK
			}).Valid
	}
	// Reported rows keep the unadjusted lookup; computed rows are charged at
	// billed rates. Resolve only the one each row uses.
	var pricedModel string
	var lookup export.PricingLookup
	if useReported {
		if hasMemoRate {
			pricedModel, lookup = rate.CatalogModel, rate.Catalog
		} else {
			pricedModel, lookup = resolver.ResolveAt(model, canonicalModel, timestamp)
		}
	} else {
		var err error
		if hasMemoRate {
			pricedModel, lookup, err = rate.BilledModel, rate.Billed, rate.BilledErr
		} else {
			pricedModel, lookup, err = resolver.ResolveBilledAt(
				input.ProviderID, model, canonicalModel, timestamp)
		}
		if err != nil {
			return usagePriceResult{}, fmt.Errorf("pricing usage row for model %q: %w", model, err)
		}
	}
	if err := validateNonnegativeUsageRates(lookup.Rates); err != nil {
		return usagePriceResult{}, fmt.Errorf("pricing usage row for model %q: %w", model, err)
	}
	result := usagePriceResult{
		PricedModel: pricedModel, MatchedPattern: lookup.Pattern,
		RateOK: lookup.OK,
		model:  model, canonical: canonicalModel, lookup: lookup,
	}
	selectedRates := lookup.Rates
	if input.Fact.RequestScoped {
		selectedRates, result.BandThreshold = usageRatesAndBandForFact(
			lookup.Rates, input.Fact)
	}
	savingsRates := selectedRates
	if useReported &&
		(input.Fact.CacheReadTokens != 0 || input.Fact.CacheCreationTokens != 0) {
		var savingsLookup export.PricingLookup
		var err error
		if hasMemoRate {
			savingsLookup, err = rate.Billed, rate.BilledErr
		} else {
			_, savingsLookup, err = resolver.ResolveBilledAt(
				input.ProviderID, model, canonicalModel, timestamp)
		}
		if err != nil {
			return usagePriceResult{}, fmt.Errorf(
				"pricing reported usage cache savings for model %q: %w", model, err)
		}
		if err := validateNonnegativeUsageRates(savingsLookup.Rates); err != nil {
			return usagePriceResult{}, fmt.Errorf(
				"pricing reported usage cache savings for model %q: %w", model, err)
		}
		savingsRates = savingsLookup.Rates
		if input.Fact.RequestScoped {
			savingsRates, _ = usageRatesAndBandForFact(
				savingsLookup.Rates, input.Fact)
		}
	}
	var err error
	if useReported {
		result.Cost = money.Money{Microdollars: *reported}
		result.Reported = 1
	} else {
		result.Cost, err = selectedRates.CostForTokensScoped(
			false, int(input.Fact.InputTokens), int(input.Fact.OutputTokens),
			int(input.Fact.ReasoningTokens), int(input.Fact.CacheCreationTokens),
			int(input.Fact.CacheCreation1hTokens), int(input.Fact.CacheReadTokens))
		if err != nil {
			return usagePriceResult{}, fmt.Errorf("pricing usage row for model %q: %w", model, err)
		}
		result.Cost, err = export.AddWebSearchFee(
			result.Cost, int(input.Fact.WebSearchRequests))
		if err != nil {
			return usagePriceResult{}, fmt.Errorf("pricing usage row for model %q: %w", model, err)
		}
		switch {
		case reported != nil && !copilot && usageFactHasNoBillableUsage(input.Fact):
			// A cost-only evidence row the catalog price beat charges nothing
			// and is not a priced request.
		case input.Fact.RequestScoped:
			result.ComputedRequest = 1
			if result.BandThreshold == nil {
				result.BaseRequest = 1
			}
		default:
			result.ComputedAggregate = 1
		}
		if reported != nil && copilot {
			value := money.Money{Microdollars: *reported}
			result.AuthoritativeCost = &value
		}
	}
	readRate, err := money.Sub(savingsRates.InputPerMTok, savingsRates.CacheReadPerMTok)
	if err != nil {
		return usagePriceResult{}, fmt.Errorf("deriving cache read rate for model %q: %w", model, err)
	}
	writeRate, err := money.Sub(savingsRates.InputPerMTok, savingsRates.CacheWritePerMTok)
	if err != nil {
		return usagePriceResult{}, fmt.Errorf("deriving cache creation rate for model %q: %w", model, err)
	}
	write1hRate, err := money.Sub(
		savingsRates.InputPerMTok, savingsRates.EffectiveCacheWrite1hPerMTok())
	if err != nil {
		return usagePriceResult{}, fmt.Errorf("deriving 1h cache creation rate for model %q: %w", model, err)
	}
	cache1hTokens := min(
		input.Fact.CacheCreation1hTokens, input.Fact.CacheCreationTokens)
	result.Savings, err = money.SignedCostPerMillion([]money.RatedTokens{
		{Tokens: input.Fact.CacheReadTokens, Rate: readRate},
		{Tokens: input.Fact.CacheCreationTokens - cache1hTokens, Rate: writeRate},
		{Tokens: cache1hTokens, Rate: write1hRate},
	})
	if err != nil {
		return usagePriceResult{}, fmt.Errorf("pricing cache savings for model %q: %w", model, err)
	}
	return result, nil
}

// usageFactHasNoBillableUsage reports whether a fact carries no token or
// web-search usage the catalog could charge.
func usageFactHasNoBillableUsage(fact usagefacts.Fact) bool {
	return fact.InputTokens == 0 && fact.OutputTokens == 0 &&
		fact.ReasoningTokens == 0 && fact.CacheCreationTokens == 0 &&
		fact.CacheReadTokens == 0 && fact.WebSearchRequests == 0
}

func usageRatesAndBandForFact(
	rates export.ModelRates, fact usagefacts.Fact,
) (export.ModelRates, *int) {
	totalInput := fact.InputTokens + fact.CacheCreationTokens + fact.CacheReadTokens
	var threshold *int
	for _, band := range rates.Bands {
		if totalInput > int64(band.AboveInputTokens) &&
			(threshold == nil || band.AboveInputTokens > *threshold) {
			value := band.AboveInputTokens
			threshold = &value
		}
	}
	if threshold == nil {
		return rates, nil
	}
	return rates.RatesForTokens(
		int(fact.InputTokens), int(fact.CacheCreationTokens),
		int(fact.CacheReadTokens)), threshold
}

func buildUsageDailyContributions(
	survivors []usageRollupSurvivor, resolver *export.PricingResolver,
) ([]usageDailyContribution, []usagePricingInput, error) {
	type key struct {
		session, date, model, providerID, priced, pattern, rateHash string
		rateOK                                                      bool
		band                                                        int
	}
	rows := make(map[key]*usageDailyContribution)
	inputs := make(map[usagePricingInput]bool)
	for _, survivor := range survivors {
		fact := survivor.Fact
		timestamp := fact.Fact.RawTimestamp
		priced, err := priceUsageFact(usagePriceInput{
			Fact: fact.Fact, Timestamp: timestamp, ReportedModel: fact.Model,
			ProviderID: fact.Fact.ProviderID,
		}, resolver)
		if err != nil {
			return nil, nil, err
		}
		inputs[usagePricingInput{
			ProviderID: fact.Fact.ProviderID, ReportedModel: priced.model,
			CanonicalModel: priced.canonical,
		}] = true
		rateHash := priced.rateHash()
		band := -1
		if priced.BandThreshold != nil {
			band = *priced.BandThreshold
		}
		itemKey := key{
			session: fact.AttributionSessionID, date: fact.LocalDate,
			model: fact.Model, providerID: fact.Fact.ProviderID,
			priced:  priced.PricedModel,
			pattern: priced.MatchedPattern, rateHash: rateHash,
			rateOK: priced.RateOK, band: band,
		}
		row := rows[itemKey]
		if row == nil {
			row = &usageDailyContribution{
				AttributedSessionID: fact.AttributionSessionID,
				LocalDate:           fact.LocalDate, ReportedModel: fact.Model,
				ProviderID:  fact.Fact.ProviderID,
				PricedModel: priced.PricedModel, MatchedPattern: priced.MatchedPattern,
				PricingTimestamp: timestamp,
				RateOK:           priced.RateOK, RateHash: rateHash,
				BandThreshold: priced.BandThreshold,
			}
			rows[itemKey] = row
		} else if row.PricingTimestamp == "" {
			row.PricingTimestamp = timestamp
		}
		if err := addUsageFactToDailyContribution(row, fact, priced); err != nil {
			return nil, nil, err
		}
		discarded, err := addUsageInt64(row.DiscardedSnapshotOutputTokens,
			survivor.DiscardedSnapshotOutputTokens)
		if err != nil {
			return nil, nil, fmt.Errorf("summing discarded snapshot output: %w", err)
		}
		row.DiscardedSnapshotOutputTokens = discarded
	}
	result := make([]usageDailyContribution, 0, len(rows))
	for _, row := range rows {
		result = append(result, *row)
	}
	slices.SortFunc(result, compareUsageDailyContribution)
	return result, slices.Collect(maps.Keys(inputs)), nil
}

func addUsageFactToDailyContribution(
	row *usageDailyContribution, fact usageRollupFact, priced usagePriceResult,
) error {
	fields := []struct {
		target *int64
		value  int64
		name   string
	}{
		{&row.InputTokens, fact.Fact.InputTokens, "input tokens"},
		{&row.OutputTokens, fact.Fact.OutputTokens, "output tokens"},
		{&row.ReasoningTokens, fact.Fact.ReasoningTokens, "reasoning tokens"},
		{&row.CacheCreationTokens, fact.Fact.CacheCreationTokens, "cache creation tokens"},
		{&row.CacheReadTokens, fact.Fact.CacheReadTokens, "cache read tokens"},
		{&row.WebSearchRequests, fact.Fact.WebSearchRequests, "web search requests"},
		{&row.CostMicrodollars, priced.Cost.Microdollars, "cost"},
		{&row.SavingsMicrodollars, priced.Savings.Microdollars, "savings"},
	}
	for _, field := range fields {
		value, err := addUsageInt64(*field.target, field.value)
		if err != nil {
			return fmt.Errorf("summing usage %s: %w", field.name, err)
		}
		*field.target = value
	}
	if priced.AuthoritativeCost != nil &&
		(row.AuthoritativeCostMicrodollars == nil ||
			priced.AuthoritativeCost.Microdollars > *row.AuthoritativeCostMicrodollars) {
		value := priced.AuthoritativeCost.Microdollars
		row.AuthoritativeCostMicrodollars = &value
	}
	row.ComputedRequestCount += priced.ComputedRequest
	row.ComputedAggregateCount += priced.ComputedAggregate
	row.ReportedCount += priced.Reported
	row.BaseRequestCount += priced.BaseRequest
	return nil
}

func populateUsageRollupBuildSessions(
	ctx context.Context, conn *sql.Conn, ids []string,
) error {
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS
		usage_rollup_build_sessions(session_id TEXT PRIMARY KEY) WITHOUT ROWID;
		DELETE FROM usage_rollup_build_sessions`); err != nil {
		return fmt.Errorf("preparing rollup build sessions: %w", err)
	}
	for start := 0; start < len(ids); start += usageFillInstallBatchSize {
		end := min(start+usageFillInstallBatchSize, len(ids))
		query := `INSERT INTO usage_rollup_build_sessions(session_id) VALUES ` +
			strings.TrimSuffix(strings.Repeat("(?),", end-start), ",")
		args := make([]any, 0, end-start)
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

const usageFactSelectCols = `f.cached_session_id, f.fact_index,
		cs.session_id, f.source, f.message_ordinal, f.timestamp_ms, f.timestamp_ns,
		f.raw_timestamp, f.uses_session_start, f.model, f.provider_id, f.input_tokens,
		f.output_tokens, f.reasoning_tokens, f.cache_creation_tokens,
		f.cache_creation_1h_tokens,
		f.cache_read_tokens, f.web_search_requests, f.reported_cost_microdollars,
		f.cost_source, f.cost_status, f.request_scoped, f.claude_message_id, f.claude_request_id,
		f.source_uuid, f.usage_dedup_key, f.token_eligible, f.activity_eligible, f.ranking_output_tokens`

func scanUsageRollupFactRow(rows *sql.Rows) (usageRollupFact, error) {
	var item usageRollupFact
	var ordinal, millis, nanos, reported sql.NullInt64
	var usesStart, requestScoped, tokenEligible, activityEligible int
	if err := rows.Scan(
		&item.CachedSessionID, &item.FactIndex, &item.SourceSessionID,
		&item.Fact.Source, &ordinal, &millis, &nanos, &item.Fact.RawTimestamp,
		&usesStart, &item.Fact.Model, &item.Fact.ProviderID, &item.Fact.InputTokens,
		&item.Fact.OutputTokens, &item.Fact.ReasoningTokens,
		&item.Fact.CacheCreationTokens, &item.Fact.CacheCreation1hTokens,
		&item.Fact.CacheReadTokens,
		&item.Fact.WebSearchRequests, &reported, &item.Fact.CostSource,
		&item.Fact.CostStatus,
		&requestScoped, &item.Fact.ClaudeMessageID, &item.Fact.ClaudeRequestID,
		&item.Fact.SourceUUID, &item.Fact.UsageDedupKey,
		&tokenEligible, &activityEligible, &item.Fact.RankingOutputTokens); err != nil {
		return usageRollupFact{}, err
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
	item.Fact.TokenEligible = tokenEligible != 0
	item.Fact.ActivityEligible = activityEligible != 0
	return item, nil
}

func bindUsageRollupFactSession(item *usageRollupFact, session usageQuerySession) {
	item.AttributionSessionID = item.SourceSessionID
	item.Agent, item.Model = session.Agent, item.Fact.Model
	item.EffectiveMillis, item.EffectiveNanos = item.Fact.TimestampMillis, item.Fact.TimestampNanos
	item.DedupTimestamp = item.Fact.RawTimestamp
	if item.Fact.UsesSessionStart {
		item.EffectiveMillis, item.EffectiveNanos = session.StartedAtMillis, session.StartedAtNanos
		item.DedupTimestamp = session.StartedAt
	}
}

func loadUsageRollupFacts(
	ctx context.Context, conn *sql.Conn, sessions map[string]usageQuerySession,
) ([]usageRollupFact, error) {
	ids := make([]string, 0, len(sessions))
	for id := range sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if err := populateUsageRollupBuildSessions(ctx, conn, ids); err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, `SELECT `+usageFactSelectCols+`
		FROM usage_rollup_build_sessions selected
		CROSS JOIN usage_cached_sessions cs ON cs.session_id = selected.session_id
		CROSS JOIN usage_facts f ON f.cached_session_id = cs.id
		ORDER BY cs.session_id, f.fact_index`)
	if err != nil {
		return nil, fmt.Errorf("loading rollup facts: %w", err)
	}
	defer rows.Close()
	var facts []usageRollupFact
	for rows.Next() {
		item, err := scanUsageRollupFactRow(rows)
		if err != nil {
			return nil, err
		}
		bindUsageRollupFactSession(&item, sessions[item.SourceSessionID])
		facts = append(facts, item)
	}
	return facts, rows.Err()
}

const cursorFactSelectCols = `source_id, agent, timestamp_ms,
		raw_timestamp, model, input_tokens, output_tokens,
		cache_creation_tokens, cache_read_tokens, charged_microdollars,
		is_headless, dedup_key`

func scanCursorUsageFactRow(rows *sql.Rows, loc *time.Location) (usageRollupFact, error) {
	var fact usageRollupFact
	var sourceID, charged int64
	var millis sql.NullInt64
	var isHeadless int
	if err := rows.Scan(&sourceID, &fact.Agent, &millis, &fact.Fact.RawTimestamp,
		&fact.Model, &fact.Fact.InputTokens, &fact.Fact.OutputTokens,
		&fact.Fact.CacheCreationTokens, &fact.Fact.CacheReadTokens, &charged,
		&isHeadless, &fact.Fact.UsageDedupKey); err != nil {
		return usageRollupFact{}, err
	}
	fact.IsHeadless = isHeadless != 0
	fact.FactIndex = int(sourceID)
	fact.Fact.Source, fact.Fact.Model = fact.Agent, fact.Model
	fact.Fact.CostSource = fact.Agent + "-reported"
	fact.Fact.TokenEligible = true
	fact.Fact.ReportedCostMicrodollars = &charged
	if millis.Valid {
		fact.Fact.TimestampMillis = new(millis.Int64)
		fact.EffectiveMillis = fact.Fact.TimestampMillis
	}
	fact.DedupTimestamp = fact.Fact.RawTimestamp
	fact.LocalDate = usageRollupLocalDate(fact, loc)
	return fact, nil
}

func loadCursorUsageRollupBuild(
	ctx context.Context, conn *sql.Conn, after int64,
	snapshot usageQuerySnapshot, pricing *usagePricingIdentities,
) (usageRollupBuild, error) {
	// External accounts replace a whole generation; their IDs do not bound it.
	where, args := "source_id > ? AND source_id <= ?", []any{after, snapshot.CursorHighWater}
	if snapshot.exactAccountRevision {
		after, where, args = 0, "1", nil
	}
	// Cursor rows price at read time, so only the policy identity applies.
	inputs, pricingHash, err := pricing.forInputs(nil)
	if err != nil {
		return usageRollupBuild{}, err
	}
	build := usageRollupBuild{
		SessionID: usageRollupCursorSessionID, Agent: "cursor",
		PricingInputs: inputs, PricingHash: pricingHash,
		Source: usageSourceVersion{
			SessionID:  usageRollupCursorSessionID,
			SyncMarker: strconv.FormatInt(snapshot.CursorHighWater, 10),
		},
		FactRevision:         snapshot.CursorHighWater,
		ExactAccountRevision: snapshot.exactAccountRevision,
		CursorAfter:          after,
	}
	// A full external generation prices every row that no other usage row can
	// replace, as it streams in, so the build holds only the colliding rows
	// and the daily totals. Requests then read a few rows per day instead of
	// resolving every account row. Rows sharing a key keep the exception tier,
	// where request-time deduplication picks the survivor. Collisions load
	// first because the connection serves one statement at a time.
	var accounts *usageAccountTotalsBuilder
	if snapshot.exactAccountRevision {
		collisions, err := loadCursorUsageCollisions(ctx, conn)
		if err != nil {
			return build, err
		}
		accounts = newUsageAccountTotalsBuilder(collisions, pricing.resolver)
	}
	rows, err := conn.QueryContext(ctx, `SELECT `+cursorFactSelectCols+`
		FROM cursor_usage_facts WHERE `+where+` ORDER BY source_id`, args...)
	if err != nil {
		return build, err
	}
	defer rows.Close()
	var facts []usageRollupFact
	for rows.Next() {
		fact, err := scanCursorUsageFactRow(rows, snapshot.location)
		if err != nil {
			return build, err
		}
		if usageRollupGeneralKey(fact) == "" {
			return build, fmt.Errorf(
				"Cursor usage fact %d has no dedup identity", fact.FactIndex)
		}
		if accounts == nil {
			facts = append(facts, fact)
		} else if err := accounts.add(fact); err != nil {
			return build, err
		}
	}
	if err := rows.Err(); err != nil {
		return build, err
	}
	if accounts == nil {
		// Incremental builds append rows by source_id, so existing exception
		// rows remain valid. Request-time grouping prices them.
		build.Exceptions = usageRollupExceptionRows(facts)
		return build, nil
	}
	build.PricingInputs, build.PricingHash, err = pricing.forInputs(accounts.pricingInputs())
	if err != nil {
		return build, err
	}
	build.AccountTotals, build.AccountCollisions = accounts.result(), accounts.collisions
	build.Exceptions = usageRollupExceptionRows(accounts.exceptions)
	return build, nil
}

// usageAccountCollisionSQL finds account keys a cached session also reports.
// The empty-key predicate lets SQLite probe the partial usage key index.
const usageAccountCollisionSQL = `SELECT c.dedup_key FROM cursor_usage_facts c
	WHERE EXISTS (SELECT 1 FROM usage_facts f
		WHERE f.usage_dedup_key = c.dedup_key AND f.usage_dedup_key != '')`

func loadCursorUsageCollisions(
	ctx context.Context, runner usageCacheStatementRunner,
) (map[string]bool, error) {
	collisions := make(map[string]bool)
	err := scanUsageIdentityColumn(ctx, runner, usageAccountCollisionSQL,
		func(key string) { collisions[key] = true })
	if err != nil {
		return nil, fmt.Errorf("loading colliding account usage keys: %w", err)
	}
	return collisions, nil
}

type usageAccountTotal struct {
	usageDailyContribution
	Agent      string
	IsHeadless bool
	// PricingKey is the dedup key of the fact that set PricingTimestamp.
	// Request-time grouping takes the timestamp of the lowest key, so a
	// group that also holds exception rows can pick the same one.
	PricingKey string
}

type usageAccountTotalKey struct {
	date, agent, model, providerID, rateHash string
	headless                                 bool
	band                                     int
}

// usageAccountTotalsBuilder prices account rows one at a time and sums the
// rows no other usage can replace.
type usageAccountTotalsBuilder struct {
	collisions map[string]bool
	resolver   *export.PricingResolver
	totals     map[usageAccountTotalKey]*usageAccountTotal
	inputs     map[usagePricingInput]bool
	exceptions []usageRollupFact
}

func newUsageAccountTotalsBuilder(
	collisions map[string]bool, resolver *export.PricingResolver,
) *usageAccountTotalsBuilder {
	return &usageAccountTotalsBuilder{
		collisions: collisions, resolver: resolver,
		totals: make(map[usageAccountTotalKey]*usageAccountTotal),
		inputs: make(map[usagePricingInput]bool),
	}
}

func (b *usageAccountTotalsBuilder) add(fact usageRollupFact) error {
	if b.collisions[fact.Fact.UsageDedupKey] {
		b.exceptions = append(b.exceptions, fact)
		return nil
	}
	priced, err := priceUsageFact(usagePriceInput{
		Fact: fact.Fact, Timestamp: fact.Fact.RawTimestamp,
		ReportedModel: fact.Model, ProviderID: fact.Fact.ProviderID,
	}, b.resolver)
	if err != nil {
		return err
	}
	if priced.AuthoritativeCost != nil {
		// Authoritative cost picks one row per owner at request time.
		b.exceptions = append(b.exceptions, fact)
		return nil
	}
	b.inputs[usagePricingInput{
		ProviderID: fact.Fact.ProviderID, ReportedModel: priced.model,
		CanonicalModel: priced.canonical,
	}] = true
	band := -1
	if priced.BandThreshold != nil {
		band = *priced.BandThreshold
	}
	rateHash := priced.rateHash()
	key := usageAccountTotalKey{
		date: fact.LocalDate, agent: fact.Agent, model: fact.Model,
		providerID: fact.Fact.ProviderID, rateHash: rateHash,
		headless: fact.IsHeadless, band: band,
	}
	total := b.totals[key]
	if total == nil {
		total = &usageAccountTotal{
			LocalDate: fact.LocalDate, ReportedModel: fact.Model,
			ProviderID:  fact.Fact.ProviderID,
			PricedModel: priced.PricedModel, MatchedPattern: priced.MatchedPattern,
			RateOK: priced.RateOK, RateHash: rateHash,
			BandThreshold: priced.BandThreshold,
			Agent:         fact.Agent, IsHeadless: fact.IsHeadless,
		}
		b.totals[key] = total
	}
	dedupKey := usageRollupGeneralKey(fact)
	if fact.Fact.RawTimestamp != "" &&
		(total.PricingTimestamp == "" || dedupKey < total.PricingKey) {
		total.PricingTimestamp, total.PricingKey = fact.Fact.RawTimestamp, dedupKey
	}
	return addUsageFactToDailyContribution(&total.usageDailyContribution, fact, priced)
}

func (b *usageAccountTotalsBuilder) pricingInputs() []usagePricingInput {
	return slices.Collect(maps.Keys(b.inputs))
}

func (b *usageAccountTotalsBuilder) result() []usageAccountTotal {
	result := make([]usageAccountTotal, 0, len(b.totals))
	for _, total := range b.totals {
		result = append(result, *total)
	}
	return result
}

func buildUsageRollupSessions(
	facts []usageRollupFact, sessions map[string]usageQuerySession,
	versions map[string]usageSourceVersion, fills map[string]usageFillResult,
	location *time.Location, pricing *usagePricingIdentities,
	cross usageDedupIdentitySet,
) ([]usageRollupBuild, error) {
	if location == nil {
		location = time.Local //nolint:forbidigo // Report date buckets use the local calendar timezone; source timestamps remain UTC.
	}
	for index := range facts {
		facts[index].LocalDate = usageRollupLocalDate(facts[index], location)
	}
	ids := make([]string, 0, len(sessions))
	for id := range sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	builds := make([]usageRollupBuild, 0, len(ids))
	factIndex := 0
	for _, id := range ids {
		start := factIndex
		for factIndex < len(facts) && facts[factIndex].SourceSessionID == id {
			factIndex++
		}
		sessionFacts := facts[start:factIndex]
		survivors, exceptions := classifyUsageRollupFacts(sessionFacts, cross)
		daily, inputs, err := buildUsageDailyContributions(survivors, pricing.resolver)
		if err != nil {
			return nil, err
		}
		pricingInputs, pricingHash, err := pricing.forInputs(inputs)
		if err != nil {
			return nil, err
		}
		hasAuthoritative := false
		for _, fact := range sessionFacts {
			if usageFactHasAuthoritativeCost(fact) {
				hasAuthoritative = true
			}
		}
		builds = append(builds, usageRollupBuild{
			SessionID: id, Agent: sessions[id].Agent, StartedAt: sessions[id].StartedAt,
			Project: sessions[id].Project, Machine: sessions[id].Machine, GitBranch: sessions[id].GitBranch, GroupKey: sessions[id].GroupKey, GroupLabel: bakedUsageSession(sessions[id]).GroupLabel,
			IsAutomated: sessions[id].IsAutomated, UserMessageCount: sessions[id].UserMessageCount,
			HasAuthoritative: hasAuthoritative,
			PricingInputs:    pricingInputs, PricingHash: pricingHash,
			Source: versions[id], FactRevision: fills[id].InstallRevision,
			Daily: daily, Activity: usageRollupActivityContributions(id, sessionFacts),
			Exceptions: usageRollupExceptionRows(exceptions),
		})
	}
	return builds, nil
}

func usageRollupSnapshotKey(fact usageRollupFact) string {
	if fact.Fact.ClaudeMessageID == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s%s", len(fact.Fact.ClaudeMessageID),
		fact.Fact.ClaudeMessageID, fact.Fact.ClaudeRequestID)
}

func usageRollupGeneralKey(fact usageRollupFact) string {
	if fact.Fact.Source == "message" && fact.Agent != "" &&
		fact.Fact.SourceUUID != "" && usageRollupSnapshotKey(fact) == "" {
		return fmt.Sprintf("source:%d:%s%s", len(fact.Agent), fact.Agent, fact.Fact.SourceUUID)
	}
	if fact.Fact.UsageDedupKey != "" {
		return "usage:" + fact.Fact.UsageDedupKey
	}
	return ""
}

func usageRollupExceptionRows(facts []usageRollupFact) []usageExceptionRow {
	var rows []usageExceptionRow
	for _, fact := range facts {
		for _, group := range []struct{ kind, key string }{
			{"snapshot", usageRollupSnapshotKey(fact)},
			{"general", usageRollupGeneralKey(fact)},
		} {
			if group.key != "" {
				rows = append(rows, usageExceptionRow{
					GroupKind: group.kind, GroupKey: group.key, Fact: fact,
				})
			}
		}
	}
	return rows
}

func usageRollupActivityContributions(
	sessionID string, facts []usageRollupFact,
) []usageActivityContribution {
	type key struct{ date, model string }
	counts := make(map[key]int)
	for _, fact := range facts {
		if fact.Fact.ActivityEligible {
			counts[key{fact.LocalDate, fact.Fact.Model}]++
		}
	}
	keys := make([]key, 0, len(counts))
	for item := range counts {
		keys = append(keys, item)
	}
	slices.SortFunc(keys, func(left, right key) int {
		if order := cmp.Compare(left.date, right.date); order != 0 {
			return order
		}
		return cmp.Compare(left.model, right.model)
	})
	result := make([]usageActivityContribution, 0, len(keys))
	for _, item := range keys {
		result = append(result, usageActivityContribution{
			AttributedSessionID: sessionID,
			LocalDate:           item.date, Model: item.model,
			UserMessageCount: counts[item],
		})
	}
	return result
}

func usageRollupLocalDate(fact usageRollupFact, location *time.Location) string {
	if millis := fact.effectiveMillis(); millis != nil {
		return timeutil.ReportDate(time.UnixMilli(*millis), location).String()
	}
	raw := fact.DedupTimestamp
	if raw == "" {
		raw = fact.Fact.RawTimestamp
	}
	if len(raw) >= len(time.DateOnly) {
		return raw[:len(time.DateOnly)]
	}
	return ""
}

func (fact usageRollupFact) effectiveMillis() *int64 {
	if fact.EffectiveMillis != nil {
		return fact.EffectiveMillis
	}
	return fact.Fact.TimestampMillis
}

func compareUsageRollupFactIdentity(left, right usageRollupFact) int {
	if order := cmp.Compare(left.CachedSessionID, right.CachedSessionID); order != 0 {
		return order
	}
	return cmp.Compare(left.FactIndex, right.FactIndex)
}

func compareUsageDailyContribution(left, right usageDailyContribution) int {
	for _, values := range [][2]string{
		{left.AttributedSessionID, right.AttributedSessionID},
		{left.LocalDate, right.LocalDate},
		{left.ReportedModel, right.ReportedModel},
		{left.ProviderID, right.ProviderID},
		{left.RateHash, right.RateHash},
	} {
		if order := cmp.Compare(values[0], values[1]); order != 0 {
			return order
		}
	}
	return 0
}

func usageRollupFactIdentity(fact usageRollupFact) string {
	return fmt.Sprintf("%d:%d", fact.CachedSessionID, fact.FactIndex)
}

func addUsageInt64(left, right int64) (int64, error) {
	if (right > 0 && left > math.MaxInt64-right) ||
		(right < 0 && left < math.MinInt64-right) {
		return 0, money.ErrOverflow
	}
	return left + right, nil
}
