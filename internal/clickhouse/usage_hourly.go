package clickhouse

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

// GetHourlyUsage returns token usage and cost aggregated by local hour.
func (s *Store) GetHourlyUsage(
	ctx context.Context, f db.UsageFilter,
) (db.HourlyUsageResult, error) {
	if err := s.checkUsageBackfillReady(); err != nil {
		return db.HourlyUsageResult{}, err
	}
	ctx, err := s.withPartsSnapshot(ctx)
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	snapshot, err := s.pricingSnapshot(ctx)
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	return retryUsagePriceContexts(snapshot, func(snapshot *pricingSnapshot) (db.HourlyUsageResult, error) {
		return s.hourlyUsageForCatalog(ctx, f, snapshot)
	})
}

func (s *Store) hourlyUsageForCatalog(
	ctx context.Context, f db.UsageFilter, snapshot *pricingSnapshot,
) (db.HourlyUsageResult, error) {
	catalog := snapshot.catalog
	rateResolver, priceContexts, customModels, err := s.usagePricingForCatalog(ctx, snapshot)
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	state, err := s.preparedUsageState(ctx)
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	readCtx, err := withUsageDeltaTables(ctx, state)
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	queryFilter := f
	queryFilter.Breakdowns = false
	queryFilter.BranchBreakdowns = false
	queryFilter.PairwiseSides = false
	query, args, err := s.hourlyUsageGroupSQL(ctx, state, queryFilter, catalog.digest, customModels)
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	loc := f.Location()
	useAuthoritative := !f.HasModelFilter()
	builder := db.NewHourlyUsageBuilder(loc, useAuthoritative)
	err = s.scanDailyUsageGroups(readCtx, query, args, false, func(r chDailyUsageGroupRow) error {
		if r.TS == "" {
			return nil
		}
		ts, parseErr := time.Parse(time.RFC3339Nano, r.TS)
		if parseErr != nil {
			return fmt.Errorf("parsing clickhouse hourly usage timestamp %q: %w", r.TS, parseErr)
		}
		cost, savings, priceErr := chUsageGroupCost(r, priceContexts, catalog.digest, rateResolver)
		if priceErr != nil {
			return priceErr
		}
		var auth *money.Money
		if useAuthoritative && r.AuthoritativeCostRows > 0 {
			auth = new(money.Money{Microdollars: r.AuthoritativeCost})
		}
		return builder.Add(
			r.SessionID, r.Project, r.Agent, r.Machine, r.Model, r.ProviderID, ts,
			r.InputTok, r.OutputTok, r.CacheCr, r.CacheRd,
			cost, savings, auth,
		)
	})
	if err != nil {
		return db.HourlyUsageResult{}, err
	}
	return builder.Build(ctx, rateResolver)
}

func (s *Store) hourlyUsageGroupSQL(
	ctx context.Context, state preparedUsageState, f db.UsageFilter,
	pricingDigest string, customModels [][2]string,
) (string, []any, error) {
	source, err := s.dailyUsageCTE(ctx, state, f, nil)
	if err != nil {
		return "", nil, err
	}
	cte, args := source.cte, source.args
	customPred, customArgs := chUsageCustomPred(customModels)
	pricedSQL, pricedArgs := chUsagePricedCTE(source, pricingDigest)
	args = append(args, pricedArgs...)
	args = append(args, customArgs...)
	tzExpr, tzArg := chUsageLocalHourSQL(f)
	args = append(args, tzArg)
	query := cte + pricedSQL + chUsageClassifiedCTE("''", customPred) + `
		SELECT session_id, local_date, project, agent, group_machine, model, provider_id,
			` + chUsageGroupKeySelect + `,
			toInt64(count()) AS events,
			sum(input_tokens_norm), sum(output_tokens_norm),
			sum(cache_create_norm), sum(cache_read_norm),
			toInt64(sum(toInt128(p_token_cost))), toInt64(sum(toInt128(p_savings))),
			toInt64(sum(toInt128(explicit_cost))), sum(billable_web_search_requests),
			` + chUsageGroupPriceErrorSQL + `,
			arrayExists(total -> total < toInt128('-9223372036854775808')
				OR total > toInt128('9223372036854775807'),
				[sum(toInt128(p_token_cost)), sum(toInt128(p_savings)), sum(toInt128(explicit_cost))]),
			any(price_model) AS row_price_model, any(source) AS row_source,
			any(message_ordinal) AS row_message_ordinal,
			any(ts) AS row_ts, any(pricing_ts),
			any(cache_create_1h_norm),
			any(billable_input_tokens), any(billable_output_tokens),
			any(billable_reasoning_tokens), any(billable_cache_creation_tokens),
			any(billable_cache_creation_1h_tokens), any(billable_cache_read_tokens),
			toInt64(any(reported_cost_rows)),
			any(authoritative_cost), toInt64(any(authoritative_cost_rows)),
			any(recorded_cost_microdollars)
		FROM usage_classified
		GROUP BY session_id, local_date, ` + tzExpr + `, project, agent,
			group_machine, model, provider_id, explicit_key, group_kind, group_context, group_band
		` + chUsageGroupOrder(false, "any(usage_dedup_key)")
	return query, args, nil
}

func chUsageLocalHourSQL(f db.UsageFilter) (string, any) {
	if f.Timezone != "" {
		return "if(ts IS NULL, '', formatDateTime(ts, '%Y-%m-%dT%H%z', ?))", f.Timezone
	}
	return "if(ts IS NULL, '', formatDateTime(ts + toIntervalSecond(?), '%Y-%m-%dT%H', 'UTC'))", chUsageFixedOffset(f)
}
