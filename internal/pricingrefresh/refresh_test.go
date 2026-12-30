package pricingrefresh

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/testutil"
)

const refreshAttemptMetaKeyForTest = "_litellm_last_attempt"

type fetchRecorder struct {
	calls int
	rows  []pricing.ModelPricing
	err   error
}

func (f *fetchRecorder) fetch(context.Context) (pricing.Catalog, error) {
	f.calls++
	return pricing.Catalog{LiteLLM: f.rows}, f.err
}

func TestEnsureSeedsFallbackAndFetchedModel(t *testing.T) {
	database := testDB(t)
	fetcher := &fetchRecorder{rows: []pricing.ModelPricing{{
		ModelPattern:  "new-model",
		InputPerMTok:  money.MustParseDollars("2"),
		OutputPerMTok: money.MustParseDollars("8"),
	}}}

	refreshed, err := Ensure(
		t.Context(), database, false, fetcher.fetch, pricingTestNow(),
	)
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, 1, fetcher.calls)

	fallback, err := database.GetModelPricing("gpt-5.5")
	require.NoError(t, err)
	require.NotNil(t, fallback)
	fetched, err := database.GetModelPricing("new-model")
	require.NoError(t, err)
	require.NotNil(t, fetched)
	assert.Equal(t, money.MustParseDollars("8"), fetched.OutputPerMTok)
}

func TestSeedFallbackReseedsBandsWhenStorageVersionIsMissing(t *testing.T) {
	database := testDB(t)
	fallback := pricing.FallbackPricing()
	var gpt pricing.ModelPricing
	for _, model := range fallback {
		if model.ModelPattern == "gpt-5.5" {
			gpt = model
			break
		}
	}
	require.NotEmpty(t, gpt.Bands)
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         gpt.ModelPattern,
		InputPerMTok:         gpt.InputPerMTok,
		OutputPerMTok:        gpt.OutputPerMTok,
		CacheCreationPerMTok: gpt.CacheCreationPerMTok,
		CacheReadPerMTok:     gpt.CacheReadPerMTok,
	}}))
	require.NoError(t, database.SetPricingMeta(
		fallbackVersionMetaKey,
		pricing.FallbackVersion,
	))

	require.NoError(t, SeedFallback(database))
	got, err := database.GetModelPricing("gpt-5.5")
	require.NoError(t, err)
	require.NotNil(t, got)

	assert.NotEmpty(t, got.Bands)
}

func TestRefreshIfStaleFreshAttemptSkipsFetch(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	previous := seedPricingAttempt(t, database, now, 10*time.Minute)
	fetcher := &fetchRecorder{}

	refreshed, err := RefreshIfStale(
		t.Context(), database, fetcher.fetch, time.Hour, now,
	)

	require.NoError(t, err)
	assert.False(t, refreshed)
	assert.Zero(t, fetcher.calls)
	assertPricingAttemptMeta(t, database, previous)
}

func TestRefreshIfStaleStaleTriggersFetch(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	seedPricingAttempt(t, database, now, 2*time.Hour)
	fetcher := &fetchRecorder{rows: []pricing.ModelPricing{{
		ModelPattern:  "new-model",
		InputPerMTok:  money.MustParseDollars("1.25"),
		OutputPerMTok: money.MustParseDollars("10"),
		Bands: []pricing.PricingBand{{
			AboveInputTokens:     200_000,
			InputPerMTok:         money.MustParseDollars("2.50"),
			OutputPerMTok:        money.MustParseDollars("15"),
			CacheCreationPerMTok: money.MustParseDollars("3.125"),
			CacheReadPerMTok:     money.MustParseDollars("0.25"),
		}},
	}}}

	refreshed, err := RefreshIfStale(
		t.Context(), database, fetcher.fetch, time.Hour, now,
	)

	require.NoError(t, err)
	assert.True(t, refreshed)
	price, err := database.GetModelPricing("new-model")
	require.NoError(t, err)
	require.NotNil(t, price)
	assert.Equal(t, money.MustParseDollars("10"), price.OutputPerMTok)
	require.Len(t, price.Bands, 1)
	assert.Equal(t, 200_000, price.Bands[0].AboveInputTokens)
	assert.Equal(t, money.MustParseDollars("15"), price.Bands[0].OutputPerMTok)
	assertPricingAttemptMeta(t, database, now.Format(time.RFC3339))
}

func TestRefreshIfStaleNeverAttemptedTriggersFetch(t *testing.T) {
	database := testDB(t)
	fetcher := &fetchRecorder{}

	refreshed, err := RefreshIfStale(
		t.Context(), database, fetcher.fetch, time.Hour, pricingTestNow(),
	)

	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, 1, fetcher.calls)
}

func TestRefreshIfStaleFetchFailureRecordsAttempt(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	wantErr := errors.New("network down")
	fetcher := &fetchRecorder{err: wantErr}

	refreshed, err := RefreshIfStale(
		t.Context(), database, fetcher.fetch, time.Hour, now,
	)

	require.ErrorIs(t, err, wantErr)
	assert.False(t, refreshed)
	assertPricingAttemptMeta(t, database, now.Format(time.RFC3339))

	second := &fetchRecorder{}
	_, err = RefreshIfStale(
		t.Context(), database, second.fetch, time.Hour, now.Add(time.Minute),
	)
	require.NoError(t, err)
	assert.Zero(t, second.calls)
}

func TestRefreshIfStaleStoresDegradedCatalog(t *testing.T) {
	database := testDB(t)
	wantErr := errors.New("openrouter down")
	fetcher := &fetchRecorder{
		rows: []pricing.ModelPricing{{
			ModelPattern:  "degraded-model",
			InputPerMTok:  money.MustParseDollars("1"),
			OutputPerMTok: money.MustParseDollars("2"),
		}},
		err: wantErr,
	}

	refreshed, err := RefreshIfStale(
		t.Context(), database, fetcher.fetch, time.Hour, pricingTestNow(),
	)

	require.ErrorIs(t, err, wantErr,
		"the degradation is reported alongside the refresh")
	assert.True(t, refreshed)
	stored, priceErr := database.GetModelPricing("degraded-model")
	require.NoError(t, priceErr)
	require.NotNil(t, stored, "LiteLLM rows stored despite the error")
	assert.Equal(t, money.MustParseDollars("1"), stored.InputPerMTok)
}

func TestRefreshIfStaleStoresGenAIDocumentWhenLiteLLMFails(t *testing.T) {
	database := testDB(t)
	raw := []byte(`[
  {
    "id":"test-provider",
    "model_match":{"starts_with":"test-model"},
    "models":[{
      "id":"test-model",
      "match":{"equals":"test-model"},
      "prices":{"input_mtok":1}
    }]
  }
]`)
	prices, err := pricing.ParseGenAIPrices(raw)
	require.NoError(t, err)
	document, err := pricing.NewGenAIDocument(prices, "upstream-main")
	require.NoError(t, err)
	wantErr := errors.New("LiteLLM unavailable")

	refreshed, err := RefreshIfStale(t.Context(), database, func(context.Context) (pricing.Catalog, error) {
		return pricing.Catalog{GenAI: &document}, wantErr
	}, time.Hour, pricingTestNow())

	require.ErrorIs(t, err, wantErr)
	assert.True(t, refreshed)
	stored, readErr := database.GetGenAIPricing(t.Context())
	require.NoError(t, readErr)
	require.NotNil(t, stored)
	assert.Equal(t, document.Version, stored.Version)
	assert.Equal(t, "upstream-main", stored.SourceRef)
	assert.Equal(t, usagedb.GenAIPricingSourceFetched, stored.Source)
	assert.Equal(t, raw, stored.Data)
}

func TestEnsureFetchFailurePreservesFallback(t *testing.T) {
	database := testDB(t)
	wantErr := errors.New("network down")
	fetcher := &fetchRecorder{err: wantErr}

	refreshed, err := Ensure(
		t.Context(), database, false, fetcher.fetch, pricingTestNow(),
	)

	require.ErrorIs(t, err, wantErr)
	assert.False(t, refreshed)
	fallback, priceErr := database.GetModelPricing("gpt-5.5")
	require.NoError(t, priceErr)
	require.NotNil(t, fallback)
}

func TestEnsureSkipsFetchWithinCooldown(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	seedPricingAttempt(t, database, now, 10*time.Minute)
	fetcher := &fetchRecorder{rows: []pricing.ModelPricing{{
		ModelPattern:  "network-only-model",
		InputPerMTok:  money.MustParseDollars("1"),
		OutputPerMTok: money.MustParseDollars("1"),
	}}}

	refreshed, err := Ensure(t.Context(), database, false, fetcher.fetch, now)

	require.NoError(t, err)
	assert.False(t, refreshed)
	assert.Zero(t, fetcher.calls)
	fallback, err := database.GetModelPricing("gpt-5.5")
	require.NoError(t, err)
	require.NotNil(t, fallback)
	networkOnly, err := database.GetModelPricing("network-only-model")
	require.NoError(t, err)
	assert.Nil(t, networkOnly)
}

func TestEnsureOfflineSeedsFallbackWithoutFetch(t *testing.T) {
	database := testDB(t)
	fetch := func(context.Context) (pricing.Catalog, error) {
		require.FailNow(t, "offline ensure must not fetch")
		return pricing.Catalog{}, nil
	}

	refreshed, err := Ensure(t.Context(), database, true, fetch, pricingTestNow())

	require.NoError(t, err)
	assert.False(t, refreshed)
	fallback, err := database.GetModelPricing("gpt-5.5")
	require.NoError(t, err)
	require.NotNil(t, fallback)
}

func TestStoreCatalogRetiresShadowedOpenRouterRows(t *testing.T) {
	database := testDB(t)
	// A stale row from an earlier LiteLLM catalog that the live catalog
	// no longer lists.
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "acme/Stale-Model",
		InputPerMTok: money.MustParseDollars("1"),
	}}))
	openrouter := []pricing.ModelPricing{
		{
			ModelPattern: "minimax/minimax-m3",
			InputPerMTok: money.MustParseDollars("9"),
		},
		{
			ModelPattern: "acme/stale-model",
			InputPerMTok: money.MustParseDollars("8"),
		},
	}
	require.NoError(t, storeCatalog(t.Context(), database, pricing.Catalog{
		OpenRouter: openrouter,
	}))
	meta, err := database.GetPricingMeta(pricing.OpenRouterModelsMetaKey)
	require.NoError(t, err)
	assert.Equal(t, `["minimax/minimax-m3"]`, meta,
		"stored row from another source shadows OpenRouter's spelling")
	shadowed, err := database.GetModelPricing("acme/stale-model")
	require.NoError(t, err)
	assert.Nil(t, shadowed)

	// LiteLLM now lists the model under its own spelling.
	require.NoError(t, storeCatalog(t.Context(), database, pricing.Catalog{
		LiteLLM: []pricing.ModelPricing{{
			ModelPattern: "minimax/MiniMax-M3",
			InputPerMTok: money.MustParseDollars("2"),
		}},
		OpenRouter: openrouter,
	}))

	stale, err := database.GetModelPricing("minimax/minimax-m3")
	require.NoError(t, err)
	assert.Nil(t, stale, "shadowed OpenRouter row retired")
	current, err := database.GetModelPricing("minimax/MiniMax-M3")
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, money.MustParseDollars("2"), current.InputPerMTok)
	meta, err = database.GetPricingMeta(pricing.OpenRouterModelsMetaKey)
	require.NoError(t, err)
	assert.Equal(t, `[]`, meta)
}

func TestStoreFallbackReconcilesOpenRouterOwnership(t *testing.T) {
	database := testDB(t)
	fallback := pricing.FallbackPricing()
	require.NotEmpty(t, fallback)
	exact := fallback[0].ModelPattern
	var spelled string
	for _, p := range fallback {
		if upper := strings.ToUpper(p.ModelPattern); upper != p.ModelPattern {
			spelled = upper
			break
		}
	}
	require.NotEmpty(t, spelled, "need a fallback pattern with lowercase")
	require.NoError(t, storeCatalog(t.Context(), database, pricing.Catalog{
		OpenRouter: []pricing.ModelPricing{
			{ModelPattern: exact, InputPerMTok: money.MustParseDollars("99")},
			{ModelPattern: spelled, InputPerMTok: money.MustParseDollars("98")},
			{ModelPattern: "acme/only-openrouter"},
		},
	}))

	require.NoError(t, SeedFallback(database))

	shadowed, err := database.GetModelPricing(spelled)
	require.NoError(t, err)
	assert.Nil(t, shadowed, "OpenRouter spelling of a seeded model retired")
	seeded, err := database.GetModelPricing(exact)
	require.NoError(t, err)
	require.NotNil(t, seeded)
	assert.Equal(t, fallback[0].InputPerMTok, seeded.InputPerMTok,
		"embedded rate wins on the exact pattern")
	meta, err := database.GetPricingMeta(pricing.OpenRouterModelsMetaKey)
	require.NoError(t, err)
	assert.Equal(t, `["acme/only-openrouter"]`, meta,
		"ownership of seeded and retired patterns transferred")
}

func TestSeedFallbackWithoutSentinelWritesNone(t *testing.T) {
	database := testDB(t)
	require.NoError(t, SeedFallback(database))
	meta, err := database.GetPricingMeta(pricing.OpenRouterModelsMetaKey)
	require.NoError(t, err)
	assert.Empty(t, meta)
}

func TestEnsureCurrentCancellationAllowsImmediateRetry(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	previous := seedPricingAttempt(t, database, now, 2*time.Hour)
	ctx, cancel := context.WithCancel(t.Context())

	err := ensureCurrent(ctx, database, func(
		context.Context,
	) (pricing.Catalog, error) {
		cancel()
		return pricing.Catalog{}, ctx.Err()
	}, now)

	require.ErrorIs(t, err, context.Canceled)
	assertPricingAttemptMeta(t, database, previous)
	retryCalls := 0
	err = ensureCurrent(t.Context(), database, func(
		context.Context,
	) (pricing.Catalog, error) {
		retryCalls++
		return pricing.Catalog{}, nil
	}, now.Add(time.Minute))

	require.NoError(t, err)
	assert.Equal(t, 1, retryCalls)
}

func TestCanceledRefreshAllowsImmediateRetry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refresh func(context.Context, *archivedb.DB, func(context.Context) (pricing.Catalog, error), time.Time) (bool, error)
	}{
		{"Ensure", func(ctx context.Context, database *archivedb.DB, fetch func(context.Context) (pricing.Catalog, error), now time.Time) (bool, error) {
			return Ensure(ctx, database, false, fetch, now)
		}},
		{"RefreshIfStale", func(ctx context.Context, database *archivedb.DB, fetch func(context.Context) (pricing.Catalog, error), now time.Time) (bool, error) {
			return RefreshIfStale(ctx, database, fetch, time.Hour, now)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testDB(t)
			now := pricingTestNow()
			previous := seedPricingAttempt(t, database, now, 2*time.Hour)
			ctx, cancel := context.WithCancel(t.Context())

			_, err := tc.refresh(ctx, database, func(
				context.Context,
			) (pricing.Catalog, error) {
				cancel()
				return pricing.Catalog{}, ctx.Err()
			}, now)

			require.ErrorIs(t, err, context.Canceled)
			assertPricingAttemptMeta(t, database, previous)
			retry := &fetchRecorder{}
			_, err = tc.refresh(t.Context(), database, retry.fetch, now.Add(time.Minute))
			require.NoError(t, err)
			assert.Equal(t, 1, retry.calls)
		})
	}
}

// A push refreshes pricing first. Canceling the push must end the refresh
// even while a long archive write holds the lock its pricing writes need.
func TestEnsureCurrentStopsWaitingBehindALongWrite(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	previous := seedPricingAttempt(t, database, now, 2*time.Hour)
	inWrite := make(chan struct{})
	release := make(chan struct{})
	endWrite := sync.OnceFunc(func() { close(release) })
	t.Cleanup(endWrite)
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- database.Update(t.Context(), func(*sql.Tx) error {
			close(inWrite)
			<-release
			return nil
		})
	}()
	<-inWrite

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refreshed := make(chan error, 1)
	go func() {
		refreshed <- ensureCurrent(ctx, database, func(
			context.Context,
		) (pricing.Catalog, error) {
			return pricing.Catalog{}, nil
		}, now)
	}()
	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("lockctx.Lock")
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-refreshed:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the canceled refresh kept waiting for the archive write")
	}

	endWrite()
	require.NoError(t, <-writeDone)
	assertPricingAttemptMeta(t, database, previous)
}

func TestRefreshCurrentFetchesDespiteRecentAttempt(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	seedPricingAttempt(t, database, now, 10*time.Minute)

	err := refreshCurrent(t.Context(), database, func(
		context.Context,
	) (pricing.Catalog, error) {
		return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
			ModelPattern: "scheduled-model",
		}}}, nil
	}, now, nil)

	require.NoError(t, err)
	price, err := database.GetModelPricing("scheduled-model")
	require.NoError(t, err)
	require.NotNil(t, price)
	assertPricingAttemptMeta(t, database, now.Format(time.RFC3339))
}

func TestRefreshCurrentReleasesWriteLockDuringFetch(t *testing.T) {
	database := testDB(t)
	now := pricingTestNow()
	previous := seedPricingAttempt(t, database, now, 2*time.Hour)

	var held atomic.Bool
	var lockCalls atomic.Int32
	withWriteLock := func(_ context.Context, work func() error) error {
		lockCalls.Add(1)
		held.Store(true)
		defer held.Store(false)
		return work()
	}

	var heldDuringFetch bool
	err := refreshCurrent(t.Context(), database, func(
		context.Context,
	) (pricing.Catalog, error) {
		heldDuringFetch = held.Load()
		return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
			ModelPattern: "unlocked-fetch-model",
		}}}, nil
	}, now, withWriteLock)
	require.NoError(t, err)
	assert.False(t, heldDuringFetch, "write lock must not be held during network fetch")
	assert.Equal(t, int32(2), lockCalls.Load(), "expected pre-fetch and post-fetch write locks")
	price, err := database.GetModelPricing("unlocked-fetch-model")
	require.NoError(t, err)
	require.NotNil(t, price)

	// Canceling during fetch must restore the previous attempt under the write lock.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lockCalls.Store(0)
	err = refreshCurrent(ctx, database, func(
		context.Context,
	) (pricing.Catalog, error) {
		assert.False(t, held.Load())
		cancel()
		return pricing.Catalog{}, context.Canceled
	}, now.Add(time.Minute), withWriteLock)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(2), lockCalls.Load(), "expected pre-fetch and restore write locks")
	assertPricingAttemptMeta(t, database, now.Format(time.RFC3339))
	assert.NotEqual(t, previous, now.Format(time.RFC3339))
}

func TestRefreshCurrentCancelRestoreTimesOutBehindHeldLock(t *testing.T) {
	tests := []struct {
		name      string
		cancelIn  string
		fetchBody func(context.Context, context.CancelFunc, func()) (pricing.Catalog, error)
	}{
		{
			name:     "during fetch",
			cancelIn: "fetch",
			fetchBody: func(ctx context.Context, cancel context.CancelFunc, holdLock func()) (pricing.Catalog, error) {
				holdLock()
				cancel()
				return pricing.Catalog{}, ctx.Err()
			},
		},
		{
			name:     "during post-fetch lock wait",
			cancelIn: "post-fetch",
			fetchBody: func(_ context.Context, _ context.CancelFunc, holdLock func()) (pricing.Catalog, error) {
				holdLock()
				return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
					ModelPattern: "post-fetch-cancel-model",
				}}}, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				database := testDB(t)
				now := pricingTestNow()
				seedPricingAttempt(t, database, now, 2*time.Hour)

				lockCh := make(chan struct{}, 1)
				lockCh <- struct{}{}
				var lockHeld atomic.Bool
				holdLock := func() {
					<-lockCh
					lockHeld.Store(true)
				}
				releaseLock := func() {
					if lockHeld.CompareAndSwap(true, false) {
						lockCh <- struct{}{}
					}
				}
				defer releaseLock()

				postFetchWaiting := make(chan struct{}, 1)
				var calls atomic.Int32
				withWriteLock := func(ctx context.Context, work func() error) error {
					call := calls.Add(1)
					if tt.cancelIn == "post-fetch" && call == 2 {
						postFetchWaiting <- struct{}{}
					}
					select {
					case <-lockCh:
						defer func() { lockCh <- struct{}{} }()
						return work()
					case <-ctx.Done():
						return ctx.Err()
					}
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					done <- refreshCurrent(ctx, database, func(fetchCtx context.Context) (pricing.Catalog, error) {
						return tt.fetchBody(fetchCtx, cancel, holdLock)
					}, now, withWriteLock)
				}()

				if tt.cancelIn == "post-fetch" {
					synctest.Wait()
					select {
					case <-postFetchWaiting:
					default:
						require.FailNow(t, "refresh did not reach post-fetch lock wait")
					}
					cancel()
				}

				synctest.Wait()
				select {
				case err := <-done:
					require.FailNowf(t, "cleanup exited before timeout", "err=%v", err)
				default:
				}

				time.Sleep(cancelRestoreTimeout)
				synctest.Wait()
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.Canceled)
					require.NotErrorIs(t, err, context.DeadlineExceeded)
				default:
					require.FailNow(t, "canceled refresh did not bound its cleanup wait")
				}
			})
		})
	}
}

func TestRefreshCurrentSkipsWhileEnsureCurrentInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		database := testDB(t)
		now := pricingTestNow()
		ensureFetchStarted := make(chan struct{})
		releaseEnsureFetch := make(chan struct{}, 1)
		ensureDone := make(chan error, 1)

		go func() {
			ensureDone <- ensureCurrent(t.Context(), database, func(
				context.Context,
			) (pricing.Catalog, error) {
				close(ensureFetchStarted)
				<-releaseEnsureFetch
				return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
					ModelPattern: "ensure-model",
				}}}, nil
			}, now)
		}()
		defer func() {
			releaseEnsureFetch <- struct{}{}
		}()

		synctest.Wait()
		select {
		case <-ensureFetchStarted:
		default:
			require.FailNow(t, "ensureCurrent did not start its fetch")
		}

		var refreshFetchCalls atomic.Int32
		refreshDone := make(chan error, 1)
		go func() {
			refreshDone <- refreshCurrent(
				t.Context(), database, func(
					context.Context,
				) (pricing.Catalog, error) {
					refreshFetchCalls.Add(1)
					return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
						ModelPattern: "scheduled-model",
					}}}, nil
				}, now.Add(time.Minute), nil,
			)
		}()

		synctest.Wait()
		var refreshErr error
		select {
		case refreshErr = <-refreshDone:
		default:
			require.FailNow(t, "refreshCurrent did not finish while ensureCurrent was in flight")
		}
		require.NoError(t, refreshErr)
		assert.Zero(t, refreshFetchCalls.Load())
		scheduledPrice, err := database.GetModelPricing("scheduled-model")
		require.NoError(t, err)
		assert.Nil(t, scheduledPrice)

		releaseEnsureFetch <- struct{}{}
		synctest.Wait()
		var ensureErr error
		select {
		case ensureErr = <-ensureDone:
		default:
			require.FailNow(t, "ensureCurrent did not finish after its fetch was released")
		}
		require.NoError(t, ensureErr)
		ensuredPrice, err := database.GetModelPricing("ensure-model")
		require.NoError(t, err)
		require.NotNil(t, ensuredPrice)
	})
}

func testDB(t *testing.T) *archivedb.DB {
	t.Helper()
	return dbtest.OpenTestDBAt(
		t, filepath.Join(t.TempDir(), "sessions.db"),
	)
}

func pricingTestNow() time.Time {
	return time.Date(2026, 5, 25, 12, 0, 0, 0, time.UTC)
}

func seedPricingAttempt(
	t *testing.T,
	database *archivedb.DB,
	now time.Time,
	age time.Duration,
) string {
	t.Helper()
	timestamp := now.Add(-age).Format(time.RFC3339)
	require.NoError(t, database.SetPricingMeta(
		refreshAttemptMetaKeyForTest, timestamp,
	))
	return timestamp
}

func assertPricingAttemptMeta(
	t *testing.T,
	database *archivedb.DB,
	want string,
) {
	t.Helper()
	got, err := database.GetPricingMeta(refreshAttemptMetaKeyForTest)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}
