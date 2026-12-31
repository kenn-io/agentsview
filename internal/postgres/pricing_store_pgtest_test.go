//go:build pgtest

package postgres

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
)

func hostedPricingFixture(t *testing.T) (projectionFixture, *HostedStore, *PricingStore) {
	t.Helper()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "priced", "")
	outcome := projectionOutcome("priced transcript")
	outcome.Outcome.Results[0].Result.UsageEvents = append(outcome.Outcome.Results[0].Result.UsageEvents, parser.ParsedUsageEvent{Source: "turn", Model: "k3-agent", InputTokens: 1000000})
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	return f, h, NewPricingStore(h.DB())
}

func hostedPricingCatalog(context.Context) (pricing.Catalog, error) {
	return pricing.Catalog{LiteLLM: []pricing.ModelPricing{
		{ModelPattern: "synthetic-model", InputPerMTok: money.MustParseDollars("2"), OutputPerMTok: money.MustParseDollars("3")},
		{ModelPattern: "gpt-5.5", InputPerMTok: money.MustParseDollars("999")},
	}}, nil
}

func hostedPrice(t *testing.T, store *PricingStore, model string) db.ModelPricing {
	t.Helper()
	rows, err := store.ListModelPricing(t.Context())
	require.NoError(t, err)
	index := slices.IndexFunc(rows, func(row db.ModelPricing) bool { return row.ModelPattern == model })
	require.NotEqual(t, -1, index, model)
	return rows[index]
}

func TestHostedPricingRefreshAndUpgrade(t *testing.T) {
	t.Parallel()
	f, h, store := hostedPricingFixture(t)
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.True(t, usage.HasCost)
	assert.Equal(t, int64(3000043), usage.Cost.Microdollars)
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)

	failed := func(context.Context) (pricing.Catalog, error) {
		return pricing.Catalog{}, errors.New("catalog unavailable")
	}
	_, err = f.runtime.ExecContext(t.Context(), `UPDATE model_pricing SET input_microdollars_per_mtok=$1 WHERE model_pattern='k3-agent'`, money.MustParseDollars("999"))
	require.NoError(t, err)
	require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "old"))
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "k3-agent").InputPerMTok)

	require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "old"))
	require.ErrorContains(t, pricingrefresh.RefreshStore(t.Context(), store, failed), "catalog unavailable")
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)
}

func TestHostedPricingFailedRefreshKeepsProviderFallbacks(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	store := NewPricingStore(h.DB())
	const saved = "bedrock/us-gov-east-1/anthropic.claude-opus-5-5"
	const fallback = "bedrock_mantle/anthropic.claude-opus-5-5"
	savedPrice := money.MustParseDollars("123")
	require.NoError(t, store.ReconcileModelPricingContext(t.Context(), []db.ModelPricing{{ModelPattern: saved, InputPerMTok: savedPrice}}, nil, usagedb.PricingMeta{}))

	err = pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) {
		return pricing.Catalog{}, errors.New("catalog unavailable")
	})
	require.ErrorContains(t, err, "catalog unavailable")
	assert.Equal(t, savedPrice, hostedPrice(t, store, saved).InputPerMTok)
	assert.NotEqual(t, money.Money{}, hostedPrice(t, store, fallback).InputPerMTok)

	for _, tc := range []struct {
		session string
		model   string
		cost    int64
	}{
		{session: "saved", model: saved, cost: 123_000_000},
		{session: "fallback", model: fallback, cost: 4_400_000},
	} {
		m, _ := f.acceptScoped(t, "device-a", tc.session, "", parser.AgentCodex, "", tc.session)
		outcome := projectionOutcome("priced transcript")
		result := &outcome.Outcome.Results[0].Result
		result.Session.ID = "codex:" + tc.session
		result.Session.SourceSessionID = tc.session
		result.UsageEvents = []parser.ParsedUsageEvent{{Source: "turn", Model: tc.model, InputTokens: 1_000_000}}
		require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))
		usage, err := h.GetSessionUsage(t.Context(), result.Session.ID, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.True(t, usage.HasCost, tc.model)
		assert.Equal(t, tc.cost, usage.Cost.Microdollars, tc.model)
	}
}

func TestHostedPricingPreservesFetchedGenAI(t *testing.T) {
	t.Parallel()
	_, h, store := hostedPricingFixture(t)
	raw := []byte(`[{"id":"test-provider","model_match":{"starts_with":"test-model"},"models":[{"id":"test-model","match":{"equals":"test-model"},"prices":{"input_mtok":1}}]}]`)
	parsed, err := pricing.ParseGenAIPrices(raw)
	require.NoError(t, err)
	document, err := pricing.NewGenAIDocument(parsed, "upstream-main")
	require.NoError(t, err)
	doc := db.GenAIPricingDocument{Version: document.Version, Source: usagedb.GenAIPricingSourceFetched, SourceRef: document.SourceRef, Data: raw}
	require.NoError(t, store.UpsertGenAIPricing(t.Context(), doc))
	err = pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) { return pricing.Catalog{}, errors.New("offline") })
	require.ErrorContains(t, err, "offline")
	var data []byte
	var source string
	require.NoError(t, h.DB().QueryRowContext(t.Context(), `SELECT data_json,source FROM genai_pricing WHERE singleton=1`).Scan(&data, &source))
	assert.Equal(t, doc.Data, data)
	assert.Equal(t, doc.Source, source)
}

func TestHostedPricingGrantFailureKeepsSavedPrices(t *testing.T) {
	t.Parallel()
	f, _, store := hostedPricingFixture(t)
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	_, err := f.admin.ExecContext(t.Context(), `REVOKE INSERT, UPDATE, DELETE ON "`+f.schema+`".model_pricing FROM "`+f.role+`"`)
	require.NoError(t, err)
	require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "old"))
	require.Error(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)
}

func TestHostedPricingRejectsUnsupportedStorageVersion(t *testing.T) {
	for _, version := range []string{"999", "future"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			_, _, store := hostedPricingFixture(t)
			require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
			require.NoError(t, store.SetPricingMetaContext(t.Context(), "_pricing_storage_version", version))
			require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "older"))
			calls := 0
			err := pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) { calls++; return hostedPricingCatalog(t.Context()) })
			require.ErrorContains(t, err, "unsupported pricing storage version")
			assert.Zero(t, calls)
			stored, err := store.GetPricingMetaContext(t.Context(), "_pricing_storage_version")
			require.NoError(t, err)
			assert.Equal(t, version, stored)
		})
	}
}

type waitingPricingStore struct {
	*PricingStore
	ready   chan struct{}
	release chan struct{}
}

func (s *waitingPricingStore) ReconcilePricingCatalog(ctx context.Context, catalog pricing.Catalog) error {
	close(s.ready)
	select {
	case <-s.release:
		return s.PricingStore.ReconcilePricingCatalog(ctx, catalog)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestHostedPricingConcurrentRefreshPreservesOwnership(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "priced", "")
	outcome := projectionOutcome("priced transcript")
	outcome.Outcome.Results[0].Result.UsageEvents[0].Model = "concurrent-synthetic-model"
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	store := NewPricingStore(h.DB())
	base := pricing.Catalog{LiteLLM: []pricing.ModelPricing{{ModelPattern: "unrelated-model", InputPerMTok: money.MustParseDollars("1")}}}
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) { return base, nil }))
	openRouterModel := "provider-a/concurrent-synthetic-model"
	full := base
	full.OpenRouter = []pricing.ModelPricing{{ModelPattern: openRouterModel, InputPerMTok: money.MustParseDollars("9")}}

	// Reconciliation writes model rows only after reading ownership and prices.
	f.parkOn(t, "INSERT", "model_pricing", "NEW.model_pattern = 'provider-a/concurrent-synthetic-model'")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	gate, err := f.admin.BeginTx(ctx, nil)
	require.NoError(t, err)
	var refreshes sync.WaitGroup
	defer func() {
		_ = gate.Rollback()
		cancel()
		refreshes.Wait()
	}()
	_, err = gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, f.schema)
	require.NoError(t, err)
	// Wait until the partial refresh has finished both seed phases before the
	// full refresh takes the lock, so its next operation is reconciliation.
	waiting := &waitingPricingStore{PricingStore: store, ready: make(chan struct{}), release: make(chan struct{})}
	fastDone := make(chan error, 1)
	refreshes.Add(1)
	go func() {
		defer refreshes.Done()
		fastDone <- pricingrefresh.RefreshStore(ctx, waiting, func(context.Context) (pricing.Catalog, error) {
			return base, errors.New("OpenRouter unavailable")
		})
	}()
	select {
	case <-waiting.ready:
	case <-ctx.Done():
		t.Fatal("partial refresh did not reach reconciliation")
	}

	slowDone := make(chan error, 1)
	refreshes.Add(1)
	go func() {
		defer refreshes.Done()
		slowDone <- pricingrefresh.RefreshStore(ctx, store, func(context.Context) (pricing.Catalog, error) { return full, nil })
	}()
	require.Eventually(t, func() bool {
		var parked bool
		err := f.admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE usename=$1 AND wait_event='advisory')`, f.role).Scan(&parked)
		return err == nil && parked
	}, 3*time.Second, 10*time.Millisecond)

	close(waiting.release)
	require.Eventually(t, func() bool {
		var blocked bool
		err := f.admin.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity slow JOIN pg_stat_activity fast ON slow.pid = ANY(pg_blocking_pids(fast.pid))
			WHERE slow.usename=$1 AND slow.wait_event='advisory' AND fast.usename=$1 AND fast.wait_event_type='Lock'
		)`, f.role).Scan(&blocked)
		return err == nil && blocked
	}, 3*time.Second, 10*time.Millisecond, "the competing refresh must wait for the snapshot owner")
	require.NoError(t, gate.Commit())
	select {
	case err := <-slowDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("slow refresh did not finish")
	}
	require.ErrorContains(t, <-fastDone, "OpenRouter unavailable")
	owned, err := store.GetPricingMetaContext(t.Context(), pricing.OpenRouterModelsMetaKey)
	require.NoError(t, err)
	assert.Contains(t, owned, openRouterModel, "a concurrent partial refresh must retain the successful refresh's ownership")

	later := pricing.Catalog{LiteLLM: []pricing.ModelPricing{{ModelPattern: "provider-b/concurrent-synthetic-model", InputPerMTok: money.MustParseDollars("2")}}}
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) { return later, nil }))
	usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.NotContains(t, usage.UnpricedModels, "concurrent-synthetic-model", "the later provider spelling must retire the old OpenRouter row")
}
