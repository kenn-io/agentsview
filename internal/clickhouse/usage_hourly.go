package clickhouse

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
)

// GetHourlyUsage returns token usage and cost aggregated by local hour.
func (s *Store) GetHourlyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.HourlyUsageResult, error) {
	if err := s.checkUsageBackfillReady(); err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	ctx, err := s.withPartsSnapshot(ctx)
	if err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	snapshot, err := s.pricingSnapshot(ctx)
	if err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	return retryUsagePriceContexts(snapshot, func(snapshot *pricingSnapshot) (usagedb.HourlyUsageResult, error) {
		return s.hourlyUsageForCatalog(ctx, f, snapshot)
	})
}

func (s *Store) hourlyUsageForCatalog(ctx context.Context, f usagedb.UsageFilter, snapshot *pricingSnapshot) (usagedb.HourlyUsageResult, error) {
	catalog := snapshot.catalog
	rateResolver, priceContexts, customModels, err := s.usagePricingForCatalog(ctx, snapshot)
	if err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	state, err := s.preparedUsageState(ctx)
	if err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	readCtx, err := withUsageDeltaTables(ctx, state)
	if err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	qf := f
	qf.Breakdowns, qf.BranchBreakdowns, qf.PairwiseSides = false, false, false
	query, args, err := s.hourlyUsageGroupSQL(ctx, state, qf, catalog.digest, customModels)
	if err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	useAuthoritative := !f.HasModelFilter()
	builder := usagedb.NewHourlyUsageBuilder(f.Location(), useAuthoritative)
	if err := s.scanDailyUsageGroups(readCtx, query, args, false, func(r chDailyUsageGroupRow) error {
		if r.TS == "" {
			return nil
		}
		ts, err := time.Parse(time.RFC3339Nano, r.TS)
		if err != nil {
			return fmt.Errorf("parsing clickhouse hourly usage timestamp %q: %w", r.TS, err)
		}
		cost, savings, unpriced, err := chUsageGroupCost(r, priceContexts, catalog.digest, rateResolver)
		if err != nil {
			return err
		}
		var auth *money.Money
		if useAuthoritative && r.AuthoritativeCostRows > 0 {
			auth = new(money.Money{Microdollars: r.AuthoritativeCost})
		}
		return builder.Add(r.SessionID, r.Project, r.Agent, r.Machine, r.Model, r.ProviderID, ts, r.InputTok, r.OutputTok, r.CacheCr, r.CacheRd, cost, savings, auth, unpriced)
	}); err != nil {
		return usagedb.HourlyUsageResult{}, err
	}
	return builder.Build(ctx, rateResolver)
}

func (s *Store) hourlyUsageGroupSQL(
	ctx context.Context, state preparedUsageState, f usagedb.UsageFilter,
	pricingDigest string, customModels [][2]string,
) (string, []any, error) {
	source, err := s.dailyUsageCTE(ctx, state, f, nil)
	if err != nil {
		return "", nil, err
	}
	customPred, customArgs := chUsageCustomPred(customModels)
	pricedSQL, pricedArgs := chUsagePricedCTE(source, pricingDigest)
	tzExpr, tzArg := chUsageLocalHourSQL(f)
	args := append(append(append(source.args, pricedArgs...), customArgs...), tzArg)
	query := source.cte + pricedSQL + chUsageClassifiedCTE("''", customPred) + chUsageGroupSelectCols + `
		FROM usage_classified
		GROUP BY session_id, local_date, ` + tzExpr + `, project, agent,
			group_machine, model, provider_id, explicit_key, group_kind, group_context, group_band
		` + chUsageGroupOrder(false, "any(usage_dedup_key)")
	return query, args, nil
}

func chUsageLocalHourSQL(f usagedb.UsageFilter) (string, any) {
	if f.Timezone != "" {
		return "if(ts IS NULL, '', formatDateTime(ts, '%Y-%m-%dT%H%z', ?))", f.Timezone
	}
	return "if(ts IS NULL, '', formatDateTime(ts + toIntervalSecond(?), '%Y-%m-%dT%H', 'UTC'))", chUsageFixedOffset(f)
}
