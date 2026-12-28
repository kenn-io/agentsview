package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/pricing/catalog"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/stacktest"
)

// Resync may spend up to five seconds draining SQLite connections before a
// swap, and the surrounding work can take longer on loaded Windows runners.
const pricingResyncTestTimeout = 30 * time.Second

// pricingCatalogTransport serves fixed catalogs and records fetch attempts.
type pricingCatalogTransport struct {
	requests chan *http.Request
	fail     func(*http.Request) bool
	before   func(*http.Request)
}

func (t pricingCatalogTransport) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	if t.requests != nil {
		t.requests <- req
	}
	if t.before != nil {
		t.before(req)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if t.fail != nil && t.fail(req) {
		return nil, errors.New("simulated pricing catalog transport failure")
	}
	var body string
	switch req.URL.String() {
	case "https://raw.githubusercontent.com/pydantic/genai-prices/main/prices/new_data/v2/data.json":
		// GenAI Prices rejects catalogs without providers.
		body = `[{
			"id": "test-provider",
			"model_match": {"starts_with": "test-model"},
			"models": [{
				"id": "test-model",
				"match": {"equals": "test-model"},
				"prices": {"input_mtok": 1}
			}]
		}]`
	case "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json":
		body = `{
			"scheduled-model": {
				"input_cost_per_token": 0.000002,
				"litellm_provider": "test"
			}
		}`
	case "https://openrouter.ai/api/v1/models":
		body = `{"data": []}`
	default:
		return nil, fmt.Errorf("unexpected pricing URL: %s", req.URL)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func withPricingCatalogTransport(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	original := http.DefaultTransport
	originalCatalog := catalog.Transport
	http.DefaultTransport = transport
	catalog.Transport = transport
	t.Cleanup(func() {
		http.DefaultTransport = original
		catalog.Transport = originalCatalog
	})
}

func TestPricingRefreshStartsDespiteRecentAttemptAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		previousAttempt := time.Now().Add(-10 * time.Minute).UTC().Format(
			time.RFC3339,
		)
		require.NoError(t, database.SetPricingMeta(
			"_litellm_last_attempt", previousAttempt,
		))

		failing := true
		withPricingCatalogTransport(t, pricingCatalogTransport{
			requests: make(chan *http.Request, 6),
			fail:     func(*http.Request) bool { return failing },
		})

		ctx, cancel := context.WithCancel(t.Context())
		sched := poller.Start(ctx, pricingRefreshJob(database, nil))
		t.Cleanup(func() {
			cancel()
			sched.Wait()
		})
		synctest.Wait()
		require.Contains(t, sched.Status()[0].LastError, "simulated pricing catalog transport failure")

		failing = false
		require.NoError(t, sched.TriggerNow(pricingRefreshJobName))

		price, err := database.GetModelPricing("scheduled-model")
		require.NoError(t, err)
		require.NotNil(t, price)
		assert.Equal(t, int64(2_000_000), price.InputPerMTok.Microdollars)
	})
}

func TestPricingWritesWaitForResyncSwap(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		seed        bool
	}{
		{name: "refresh", model: "scheduled-model"},
		{name: "fallback seed", model: "gpt-5.5", seed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{})
			t.Cleanup(engine.Close)
			coretest.EnsureAt(t, engine.ResyncTempPath())

			swapEntered := make(chan error, 1)
			releaseSwap := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseSwap) })
			t.Cleanup(release)
			swapDone := make(chan error, 1)
			go func() {
				swapDone <- engine.RunExclusive(func() error {
					swapEntered <- nil
					<-releaseSwap
					if _, err := engine.SwapResyncDatabase(t.Context(), engine.ResyncTempPath()); err != nil {
						return err
					}
					return engine.ResetCachesAfterSwap(t.Context())
				})
			}()
			awaitPricingResult(t, swapEntered)

			requests := make(chan *http.Request, 3)
			withPricingCatalogTransport(t, pricingCatalogTransport{requests: requests})
			runDone := make(chan error, 1)
			go func() {
				if tc.seed {
					seedPricing(t.Context(), database, engine)
					runDone <- nil
				} else {
					job := pricingRefreshJob(database, engine)
					runDone <- job.Run(t.Context())
				}
			}()
			assert.Never(t, func() bool {
				return len(requests) > 0 || len(runDone) > 0
			}, time.Second, time.Millisecond)

			release()
			awaitPricingResult(t, swapDone)
			awaitPricingResult(t, runDone)
			price, err := database.GetModelPricing(tc.model)
			require.NoError(t, err)
			require.NotNil(t, price, "pricing must be written to the replacement database")
		})
	}
}

func awaitPricingResult(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(pricingResyncTestTimeout):
		stacktest.Dump(t)
		require.FailNow(t, "pricing operation did not finish")
	}
}

type fakeUsageCacheRewarmer struct {
	digest    string
	digestErr error
	calls     int
	err       error
}

func (f *fakeUsageCacheRewarmer) UsagePricingDigest(context.Context) (string, error) {
	return f.digest, f.digestErr
}

func (f *fakeUsageCacheRewarmer) RewarmUsageCache() error {
	f.calls++
	return f.err
}

func TestRunPricingRefreshRewarmsAfterCommittedWrites(t *testing.T) {
	refreshErr := errors.New("openrouter failed")
	tests := []struct {
		name      string
		writes    bool
		refresh   error
		digestErr error
		rewarm    error
		wantErr   error
		wantCalls int
	}{
		{name: "committed writes", writes: true, wantCalls: 1},
		{name: "no writes", wantCalls: 0},
		{name: "partial refresh", writes: true, refresh: refreshErr, wantErr: refreshErr, wantCalls: 1},
		{name: "failed refresh without writes", refresh: refreshErr, wantErr: refreshErr},
		{name: "unreadable digest", digestErr: errors.New("locked"), wantCalls: 1},
		{name: "rewarm failure keeps job healthy", writes: true, rewarm: errors.New("busy"), wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rewarmer := &fakeUsageCacheRewarmer{
				digest: "before", digestErr: tt.digestErr, err: tt.rewarm,
			}
			err := runPricingRefresh(t.Context(), func(context.Context) error {
				assert.Zero(t, rewarmer.calls, "re-warm must wait for the refresh")
				if tt.writes {
					rewarmer.digest = "after"
				}
				return tt.refresh
			}, rewarmer)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantCalls, rewarmer.calls)
		})
	}
}

func TestPricingRefreshReleasesSyncLockDuringNetworkFetch(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{})
	t.Cleanup(engine.Close)

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFetch) })
	t.Cleanup(release)

	withPricingCatalogTransport(t, pricingCatalogTransport{
		requests: make(chan *http.Request, 3),
		before: func(req *http.Request) {
			if strings.Contains(req.URL.String(), "genai-prices") {
				close(fetchStarted)
				select {
				case <-releaseFetch:
				case <-req.Context().Done():
				}
			}
		},
	})

	runDone := make(chan error, 1)
	go func() {
		job := pricingRefreshJob(database, engine)
		runDone <- job.Run(t.Context())
	}()

	select {
	case <-fetchStarted:
	case <-time.After(pricingResyncTestTimeout):
		stacktest.Dump(t)
		require.FailNow(t, "pricing refresh did not begin fetching")
	}

	require.NoError(t, engine.TryRunExclusive(func() error { return nil }),
		"sync lock must stay free while pricing refresh fetches upstream catalogs")

	release()
	awaitPricingResult(t, runDone)

	price, err := database.GetModelPricing("scheduled-model")
	require.NoError(t, err)
	require.NotNil(t, price)
}

func TestPricingRefreshWritesReplacementDatabaseAfterSwapDuringFetch(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{})
	t.Cleanup(engine.Close)
	coretest.EnsureAt(t, engine.ResyncTempPath())

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFetch) })
	t.Cleanup(release)

	withPricingCatalogTransport(t, pricingCatalogTransport{
		requests: make(chan *http.Request, 3),
		before: func(req *http.Request) {
			if strings.Contains(req.URL.String(), "genai-prices") {
				close(fetchStarted)
				select {
				case <-releaseFetch:
				case <-req.Context().Done():
				}
			}
		},
	})

	runDone := make(chan error, 1)
	go func() {
		job := pricingRefreshJob(database, engine)
		runDone <- job.Run(t.Context())
	}()

	select {
	case <-fetchStarted:
	case <-time.After(pricingResyncTestTimeout):
		stacktest.Dump(t)
		require.FailNow(t, "pricing refresh did not begin fetching")
	}

	require.NoError(t, engine.RunExclusive(func() error {
		if _, err := engine.SwapResyncDatabase(t.Context(), engine.ResyncTempPath()); err != nil {
			return err
		}
		return engine.ResetCachesAfterSwap(t.Context())
	}))

	release()
	awaitPricingResult(t, runDone)

	price, err := database.GetModelPricing("scheduled-model")
	require.NoError(t, err)
	require.NotNil(t, price, "fetched pricing must land in the replacement database")
}

func TestPricingRefreshCancelsWhileWaitingForSyncLock(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{})
	t.Cleanup(engine.Close)

	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLock) })
	t.Cleanup(release)

	holderDone := make(chan error, 1)
	go func() {
		holderDone <- engine.RunExclusive(func() error {
			close(lockHeld)
			<-releaseLock
			return nil
		})
	}()
	<-lockHeld

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		job := pricingRefreshJob(database, engine)
		runDone <- job.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("lockctx.Lock")
	}, pricingResyncTestTimeout, 5*time.Millisecond)
	cancel()
	select {
	case err := <-runDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		release()
		stacktest.Dump(t)
		require.FailNow(t, "canceled pricing refresh kept waiting for sync lock")
	}

	release()
	awaitPricingResult(t, holderDone)
}
