package postgres

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

// GetHourlyUsage returns token usage and cost aggregated by local hour.
func (s *Store) GetHourlyUsage(ctx context.Context, f db.UsageFilter) (db.HourlyUsageResult, error) {
	if err := s.checkUsageCountersReady(); err != nil {
		return db.HourlyUsageResult{}, err
	}
	if !s.deferUsage(ctx, f) {
		cached, release, handled, err := cachedUsage(ctx, s.usageCache, func(cache *db.UsageCacheReader) (db.HourlyUsageResult, error) {
			return cache.GetHourlyUsage(ctx, f)
		})
		if handled {
			return cached, err
		}
		defer release()
	} else {
		defer s.usageCache.HoldWarm()()
	}
	return s.readDirectHourlyUsage(ctx, f)
}

func (s *Store) readDirectHourlyUsage(ctx context.Context, f db.UsageFilter) (db.HourlyUsageResult, error) {
	loc := f.Location()
	pricing, err := s.loadPricingMap(ctx)
	if err != nil {
		return db.HourlyUsageResult{}, fmt.Errorf("loading pg pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)
	qf := f
	qf.Breakdowns, qf.BranchBreakdowns = false, false

	pb := &paramBuilder{}
	query := pgDailyUsageRowQuery(pb, qf, pgHasTable(ctx, s.pg, "cursor_usage_events"), s.sessionDialect()) +
		` ORDER BY u.ts ASC, u.session_id ASC, COALESCE(u.message_ordinal, -1) ASC`
	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return db.HourlyUsageResult{}, fmt.Errorf("querying hourly usage: %w", err)
	}
	defer rows.Close()

	builder := db.NewHourlyUsageBuilder(loc, !f.HasModelFilter())
	seen := make(map[activity.UsageDedupToken]struct{})
	for rows.Next() {
		r, err := scanPGDailyUsageRowWithMachine(rows, false)
		if err != nil {
			return db.HourlyUsageResult{}, fmt.Errorf("scanning hourly usage row: %w", err)
		}
		if !r.ts.Valid {
			continue
		}
		if date := usageDate(r.ts, loc); (f.From != "" && date < f.From) || (f.To != "" && date > f.To) {
			continue
		}
		if token, ok := activity.SessionUsageDedupTokenForRow(r.UsageIdentity()); ok {
			if _, dup := seen[token]; dup {
				continue
			}
			seen[token] = struct{}{}
		}
		in, out, cc, cr, cost, savings, unpriced, err := pgDailyUsageAmounts(r, rateResolver)
		if err != nil {
			return db.HourlyUsageResult{}, err
		}
		var auth *money.Money
		if !f.HasModelFilter() && r.costSource == db.CopilotReportedCostSource && r.cost.Valid {
			auth = new(money.Money{Microdollars: r.cost.Int64})
		}
		if err := builder.Add(r.sessionID, r.project, r.agent, r.machine, r.model, r.providerID, r.ts.Time, in, out, cc, cr, cost, savings, auth, unpriced); err != nil {
			return db.HourlyUsageResult{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return db.HourlyUsageResult{}, fmt.Errorf("iterating hourly usage rows: %w", err)
	}
	return builder.Build(ctx, rateResolver)
}
