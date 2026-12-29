package db

import (
	"context"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// location loads the timezone or returns the system local timezone.
var usageLocationCache sync.Map

// LoadLocationOr caches named timezones and returns fallback for an empty or
// unknown name. Local follows the current process timezone.
func LoadLocationOr(name string, fallback *time.Location) *time.Location {
	if name == "" {
		return fallback
	}
	if name == "Local" {
		// Tests can replace time.Local between report requests, so a cached
		// pointer could keep using the previous timezone's date boundaries.
		return time.Local //nolint:forbidigo // Preserve time.LoadLocation("Local") semantics without caching a mutable global.
	}
	if cached, ok := usageLocationCache.Load(name); ok {
		return cached.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return fallback
	}
	actual, _ := usageLocationCache.LoadOrStore(name, loc)
	return actual.(*time.Location)
}

func ParseUsageTokenCounters(
	tokenJSON string,
) (inputTok, outputTok, cacheCrTok, cacheRdTok int) {
	parsed := usagefacts.ParseTokenUsage(tokenJSON)
	return int(parsed.InputTokens), int(parsed.OutputTokens),
		int(parsed.CacheCreationTokens), int(parsed.CacheReadTokens)
}

func ParseUsageWebSearchRequests(tokenJSON string) int {
	return int(usagefacts.ParseTokenUsage(tokenJSON).WebSearchRequests)
}

func (db *DB) LoadPricingMapFrom(
	ctx context.Context, q SessionExportQuerier,
) ([]export.EffectivePricingRow, error) {
	prices, err := ListModelPricingFrom(ctx, q)
	if err != nil {
		return nil, err
	}

	fallback := FallbackRateMap()
	out := make(map[string]export.ModelRates)
	for _, p := range prices {
		rates := ModelPricingRates(p)
		rates.Source = ModelPricingSource(p.ModelPattern, rates, fallback)
		out[p.ModelPattern] = rates
	}

	if len(out) == 0 {
		for model, rates := range db.emptyCatalogPricing {
			rates.Bands = append([]export.PricingBand(nil), rates.Bands...)
			out[model] = rates
		}
	}
	for model, cp := range db.customPricing {
		if cp.PriceAs != "" {
			continue
		}
		rates := export.ModelRates{
			InputPerMTok: money.Money{
				Microdollars: cp.InputMicrodollarsPerMTok,
			},
			OutputPerMTok: money.Money{
				Microdollars: cp.OutputMicrodollarsPerMTok,
			},
			CacheWritePerMTok: money.Money{
				Microdollars: cp.CacheCreationMicrodollarsPerMTok,
			},
			CacheWrite1hPerMTok: money.Money{
				Microdollars: cp.CacheCreation1hMicrodollarsPerMTok,
			},
			CacheReadPerMTok: money.Money{
				Microdollars: cp.CacheReadMicrodollarsPerMTok,
			},
		}
		rates.Source = export.PricingRowSourceCustom
		out[model] = rates
	}
	for model, rates := range db.effectivePricing {
		rates.Bands = append([]export.PricingBand(nil), rates.Bands...)
		out[model] = rates
	}
	genAI, err := genAIEffectivePricingRow(ctx, q)
	if err != nil {
		return nil, err
	}
	rows := PricingMapRows(out)
	return append(rows, genAI), nil
}

func genAIEffectivePricingRow(
	ctx context.Context, q SessionExportQuerier,
) (export.EffectivePricingRow, error) {
	stored, err := GetGenAIPricingFrom(ctx, q)
	if err != nil {
		return export.EffectivePricingRow{}, err
	}
	return GenAIEffectivePricingRow(stored)
}

// FallbackRateMap converts the embedded fallback pricing into rates keyed by
// model pattern, tagged as embedded.
func FallbackRateMap() map[string]export.ModelRates {
	return export.FallbackRateMap()
}

// ModelPricingRates converts a stored pricing row to rates. An unparseable
// UpdatedAt becomes nil.
func ModelPricingRates(p ModelPricing) export.ModelRates {
	var updatedAt *time.Time
	if p.UpdatedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, p.UpdatedAt); err == nil {
			t := parsed.UTC()
			updatedAt = &t
		}
	}
	return export.ModelRates{
		InputPerMTok:        p.InputPerMTok,
		OutputPerMTok:       p.OutputPerMTok,
		CacheWritePerMTok:   p.CacheCreationPerMTok,
		CacheWrite1hPerMTok: p.CacheCreation1hPerMTok,
		CacheReadPerMTok:    p.CacheReadPerMTok,
		UpdatedAt:           updatedAt,
		Bands:               storedPricingBands(p.Bands),
	}
}

func storedPricingBands(bands []PricingBand) []export.PricingBand {
	out := make([]export.PricingBand, len(bands))
	for i, band := range bands {
		var updatedAt *time.Time
		if parsed, err := time.Parse(time.RFC3339Nano, band.UpdatedAt); err == nil {
			t := parsed.UTC()
			updatedAt = &t
		}
		out[i] = export.PricingBand{
			AboveInputTokens:    band.AboveInputTokens,
			InputPerMTok:        band.InputPerMTok,
			OutputPerMTok:       band.OutputPerMTok,
			CacheWritePerMTok:   band.CacheCreationPerMTok,
			CacheWrite1hPerMTok: band.CacheCreation1hPerMTok,
			CacheReadPerMTok:    band.CacheReadPerMTok,
			UpdatedAt:           updatedAt,
		}
	}
	return out
}

// ModelPricingSource reports embedded when rates and bands equal the fallback
// entry for model, and fetched otherwise.
func ModelPricingSource(
	model string, rates export.ModelRates, fallback map[string]export.ModelRates,
) export.PricingRowSource {
	if f, ok := fallback[model]; ok &&
		f.InputPerMTok == rates.InputPerMTok &&
		f.OutputPerMTok == rates.OutputPerMTok &&
		f.CacheWritePerMTok == rates.CacheWritePerMTok &&
		f.CacheWrite1hPerMTok == rates.CacheWrite1hPerMTok &&
		f.CacheReadPerMTok == rates.CacheReadPerMTok &&
		exportPricingBandsEqual(f.Bands, rates.Bands) {
		return export.PricingRowSourceEmbedded
	}
	return export.PricingRowSourceFetched
}

func exportPricingBandsEqual(a, b []export.PricingBand) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].AboveInputTokens != b[i].AboveInputTokens ||
			a[i].InputPerMTok != b[i].InputPerMTok ||
			a[i].OutputPerMTok != b[i].OutputPerMTok ||
			a[i].CacheWritePerMTok != b[i].CacheWritePerMTok ||
			a[i].CacheWrite1hPerMTok != b[i].CacheWrite1hPerMTok ||
			a[i].CacheReadPerMTok != b[i].CacheReadPerMTok {
			return false
		}
	}
	return true
}

// PricingMapRows converts a rate map to effective pricing rows without
// copying bands.
func PricingMapRows(
	in map[string]export.ModelRates,
) []export.EffectivePricingRow {
	out := make([]export.EffectivePricingRow, 0, len(in))
	for pattern, rates := range in {
		out = append(out, export.EffectivePricingRow{
			ModelPattern: pattern,
			Rates:        rates,
		})
	}
	return out
}
