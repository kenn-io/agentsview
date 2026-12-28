package usagedb

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// LoadExportPricingSnapshot returns the effective pricing catalog and digest
// for an export read, reusing DB.SnapshotPricing when q is a transaction on a
// database with an established database_id.
func (store *Usage) LoadExportPricingSnapshot(
	ctx context.Context, q db.SessionExportQuerier, databaseID string,
) ([]export.EffectivePricingRow, string, error) {
	if tx, ok := q.(*sql.Tx); ok {
		if databaseID == "" {
			if id, err := db.SessionExportMetadataValue(
				ctx, tx, db.ArchiveMetadataDatabaseIDKey, db.ErrDatabaseIDMissing, "database id",
			); err == nil {
				databaseID = id
			}
		}
		if databaseID != "" {
			rows, digest, err := store.SnapshotPricing(ctx, tx, databaseID)
			if err != nil {
				return nil, "", fmt.Errorf("loading pricing: %w", err)
			}
			return rows, digest, nil
		}
	}
	rows, err := store.LoadPricingMapFrom(ctx, q)
	if err != nil {
		return nil, "", fmt.Errorf("loading pricing: %w", err)
	}
	digest, err := export.EffectivePricingDigest(rows)
	if err != nil {
		return nil, "", fmt.Errorf("loading pricing: %w", err)
	}
	return rows, digest, nil
}

// UsageRowTokens holds one usage row's normalized token counters.
type UsageRowTokens struct {
	Input, Output, Reasoning, CacheCreation, CacheCreation1h, CacheRead int
}

func ExtractUsageRowTokens(
	usageSource string,
	parsed usagefacts.ParsedTokenUsage,
	input, output, cacheCreation, cacheRead, reasoning int,
) UsageRowTokens {
	if usageSource == "message" {
		var t UsageRowTokens
		t.Input, t.Output, t.CacheCreation, t.CacheRead, t.Reasoning = ClampedUsageTokenCountersWithReasoning(parsed)
		t.CacheCreation1h = clampedCacheCreation1hTokens(parsed)
		return t
	}
	inTok, outTok, crTok, rdTok := UsageEventRowTokens(
		usageSource, input, output, cacheCreation, cacheRead,
	)
	return UsageRowTokens{
		Input:         inTok,
		Output:        outTok,
		Reasoning:     reasoning,
		CacheCreation: crTok,
		CacheRead:     rdTok,
	}
}

// ExtractAuthoritativeSessionCost extracts a Copilot-reported whole-session
// cost so callers allocate it across rows instead of treating it as a single
// row's reported cost.
func ExtractAuthoritativeSessionCost(
	costSource string, cost sql.NullInt64, resolver *export.PricingResolver,
) (*money.Money, sql.NullInt64) {
	if costSource != CopilotReportedCostSource || !cost.Valid {
		return nil, cost
	}
	if resolver != nil {
		resolver.RecordUnattributedReported()
	}
	return &money.Money{Microdollars: cost.Int64}, sql.NullInt64{}
}

// UsageRateMemo caches resolved catalog and billed rates across usage rows
// using PricingResolver.PriceChanges intervals so timestamp-dependent GenAI
// and Kimi rules remain exact.
type UsageRateMemo struct {
	Resolver   *export.PricingResolver
	hasChanges bool
	changes    []time.Time
	minBound   time.Time
	maxBound   time.Time
	byInterval map[usageRateKey]export.UsageRate
	byRawTS    map[usageRawRateKey]export.UsageRate
}

type usageRateKey struct {
	providerID string
	model      string
	interval   int
}

type usageRawRateKey struct {
	providerID string
	model      string
	pricingTS  string
}

func NewUsageRateMemo(resolver *export.PricingResolver) *UsageRateMemo {
	return &UsageRateMemo{Resolver: resolver}
}

func (m *UsageRateMemo) Resolve(
	providerID, model, pricingTS string,
) (export.UsageRate, error) {
	ts := usagePricingTimestamp(pricingTS)
	if ts.IsZero() {
		k := usageRateKey{providerID: providerID, model: model, interval: -1}
		if rate, ok := m.byInterval[k]; ok {
			return rate, rate.BilledErr
		}
		rate := m.Resolver.UsageRateAt(providerID, model, time.Time{})
		if m.byInterval == nil {
			m.byInterval = make(map[usageRateKey]export.UsageRate, 8)
		}
		m.byInterval[k] = rate
		return rate, rate.BilledErr
	}
	// Lazily initialize a 1-year window of PriceChanges centered around the first
	// observed timestamp and expand up to 5 years when older/newer rows arrive.
	const maxRateWindowSpan = 5 * 365 * 24 * time.Hour
	if !m.hasChanges {
		m.minBound = ts.Add(-180 * 24 * time.Hour)
		m.maxBound = ts.Add(180 * 24 * time.Hour)
		m.changes = m.Resolver.PriceChanges(m.minBound, m.maxBound)
		m.hasChanges = true
	} else if ts.Before(m.minBound) || !ts.Before(m.maxBound) {
		newMin := m.minBound
		newMax := m.maxBound
		if ts.Before(newMin) {
			newMin = ts.Add(-180 * 24 * time.Hour)
		}
		if !ts.Before(newMax) {
			newMax = ts.Add(180 * 24 * time.Hour)
		}
		if newMax.Sub(newMin) <= maxRateWindowSpan {
			m.minBound = newMin
			m.maxBound = newMax
			m.changes = m.Resolver.PriceChanges(m.minBound, m.maxBound)
			for k := range m.byInterval {
				if k.interval >= 0 {
					delete(m.byInterval, k)
				}
			}
		}
	}
	if !ts.Before(m.minBound) && ts.Before(m.maxBound) {
		idx := sort.Search(len(m.changes), func(i int) bool {
			return ts.Before(m.changes[i])
		})
		k := usageRateKey{providerID: providerID, model: model, interval: idx}
		if rate, ok := m.byInterval[k]; ok {
			return rate, rate.BilledErr
		}
		rate := m.Resolver.UsageRateAt(providerID, model, ts)
		if m.byInterval == nil {
			m.byInterval = make(map[usageRateKey]export.UsageRate, 8)
		}
		m.byInterval[k] = rate
		return rate, rate.BilledErr
	}
	rk := usageRawRateKey{providerID: providerID, model: model, pricingTS: pricingTS}
	if rate, ok := m.byRawTS[rk]; ok {
		return rate, rate.BilledErr
	}
	rate := m.Resolver.UsageRateAt(providerID, model, ts)
	if m.byRawTS == nil {
		m.byRawTS = make(map[usageRawRateKey]export.UsageRate, 8)
	}
	m.byRawTS[rk] = rate
	return rate, rate.BilledErr
}

// PriceUsageRowTokens prices one usage row from its normalized tokens,
// applying ReportedCostForPricing, web-search fees, and pricing provenance.
// When rateMemo is non-nil, repeated rows share interval-memoized rate lookups.
func PriceUsageRowTokens(
	providerID, model, pricingTS string,
	tokens UsageRowTokens, webSearches int,
	requestScoped bool,
	reportedCost sql.NullInt64, costStatus string,
	resolver *export.PricingResolver, rateMemo *UsageRateMemo,
) (cost money.Money, priced, contributes, reported bool, err error) {
	var rate export.UsageRate
	if rateMemo != nil {
		rate, err = rateMemo.Resolve(providerID, model, pricingTS)
	} else {
		rate = resolver.UsageRateAt(providerID, model, usagePricingTimestamp(pricingTS))
		err = rate.BilledErr
	}
	if reportedCost.Valid {
		reportedCost = ReportedCostForPricing(reportedCost, costStatus, func() bool {
			return rate.Catalog.OK
		})
	}
	if reportedCost.Valid {
		resolver.RecordResolvedReported(model, rate.CatalogModel, rate.Catalog)
		return money.Money{Microdollars: reportedCost.Int64}, true, true, true, nil
	}
	if !activity.UsageDataContributes(
		false, tokens.Input, tokens.Output, tokens.Reasoning,
		tokens.CacheCreation, tokens.CacheRead, webSearches,
	) {
		return money.Money{}, true, false, false, nil
	}
	if !rate.Catalog.OK {
		resolver.RecordResolvedComputed(model, rate.CatalogModel, rate.Catalog)
		fee, feeErr := export.WebSearchFee(webSearches)
		if feeErr != nil {
			return money.Money{}, false, false, false, feeErr
		}
		return fee, false, true, false, nil
	}
	if err != nil {
		return money.Money{}, false, false, false, err
	}
	cost, err = rate.Billed.Rates.CostForTokensScoped(
		requestScoped,
		tokens.Input, tokens.Output, tokens.Reasoning,
		tokens.CacheCreation, tokens.CacheCreation1h, tokens.CacheRead,
	)
	if err != nil {
		return money.Money{}, false, false, false,
			fmt.Errorf("pricing usage for model %q: %w", model, err)
	}
	cost, err = export.AddWebSearchFee(cost, webSearches)
	if err != nil {
		return money.Money{}, false, false, false,
			fmt.Errorf("pricing usage for model %q: %w", model, err)
	}
	RecordComputedUsagePricing(
		resolver,
		model,
		rate.BilledModel,
		rate.Billed,
		requestScoped,
		tokens.Input,
		tokens.CacheCreation,
		tokens.CacheRead,
	)
	return cost, true, true, false, nil
}
