//go:build pgtest

package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestPGUsageCachePersistsRollupsBeforeInterruptedFill(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at)
SELECT 'batch-' || n, 'project', 'test-machine', 'claude', '2026-01-01'
FROM generate_series(1, 1100) n`)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens,occurred_at,dedup_key)
VALUES ('batch-1','provider','paid-a',20,'2026-01-01','shared'),
       ('batch-999','provider','paid-a',30,'2026-01-01','shared')`)
	require.NoError(t, err)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	var calls atomic.Int64
	var completed []string
	interrupted := errors.New("interrupted fill")
	probe.before = func(_ context.Context, ids []string) error {
		if calls.Add(1) == 1 {
			completed = slices.Clone(ids)
		} else {
			return interrupted
		}
		return nil
	}
	_, err = store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.ErrorIs(t, err, interrupted)
	require.NoError(t, store.usageCache.Close())
	files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	cached, err := sql.Open("sqlite3", files[0])
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cached.Close()) })
	var count int
	require.NoError(t, cached.QueryRowContext(ctx, `SELECT count(*) FROM usage_rollup_installs WHERE session_id <> ''`).Scan(&count))
	assert.Positive(t, count, "finished batches must retain their daily rollups")
	probe = attachUsageCacheProbe(t, store, directory)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	probe.before = func(ctx context.Context, _ []string) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var captures atomic.Int64
	probe.afterCapture = func(context.Context) error { captures.Add(1); return nil }
	hold := store.usageCache.HoldWarm()
	t.Cleanup(hold)
	_, err = store.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err, "restart should serve the direct read while the fill is blocked")
	assert.Zero(t, captures.Load(), "an incomplete cache must bypass request preparation")
	hold()
	unblock()
	require.NoError(t, store.usageCache.WaitWarm(ctx))
	for _, id := range probe.takeExtracted() {
		assert.NotContains(t, completed, id)
	}
	requireCachedUsageMatchesDirect(t, store, usagedb.UsageFilter{Timezone: "UTC"})
}

func TestPGUsageCacheLaunchResumesInterruptedFill(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	zone := "Pacific/Honolulu"
	if (usagedb.UsageFilter{}).Location().String() == zone {
		zone = "America/New_York"
	}
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	started := make(chan struct{})
	probe.before = func(ctx context.Context, _ []string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	_, err := store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("first timezone did not start warming")
	}
	_, err = store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: zone})
	require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
	files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	cached, err := sql.Open("sqlite3", files[0])
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cached.Close()) })
	require.NoError(t, store.usageCache.Close())
	var count int
	require.NoError(t, cached.QueryRowContext(ctx, `SELECT count(*) FROM usage_rollup_timezones WHERE timezone_name = ? AND change_revision IS NULL`, zone).Scan(&count))
	require.Equal(t, 1, count)
	attachUsageCacheProbe(t, store, directory)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	require.NoError(t, store.WarmUsageCache(ctx))
	require.NoError(t, store.usageCache.WaitWarm(ctx))
	require.NoError(t, cached.QueryRowContext(ctx, `SELECT count(*) FROM usage_rollup_timezones WHERE timezone_name = ? AND change_revision IS NOT NULL`, zone).Scan(&count))
	require.Equal(t, 1, count)
	_, err = store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: zone})
	require.NoError(t, err)
	requireCachedUsageMatchesDirect(t, store, usagedb.UsageFilter{Timezone: zone})
}

func TestPGUsageCacheLaunchRetriesDiscovery(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	probe := attachUsageCacheProbe(t, store, t.TempDir())
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	var captures atomic.Int64
	probe.afterCapture = func(context.Context) error {
		if captures.Add(1) <= 2 {
			return errors.New("temporary source failure")
		}
		return nil
	}
	require.Error(t, store.WarmUsageCache(ctx))
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	require.NoError(t, store.WaitUsageCacheWarm(waitCtx))
	_, err := store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{})
	require.NoError(t, err, "launch should finish the fill before the first read")
	requireCachedUsageMatchesDirect(t, store, usagedb.UsageFilter{})
}

func TestPGUsageCacheLaunchRetriesUnavailableOnce(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	probe := attachUsageCacheProbe(t, store, t.TempDir())
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	var captures atomic.Int64
	probe.afterCapture = func(context.Context) error {
		captures.Add(1)
		return usagedb.ErrUsageSourceUnavailable
	}
	require.ErrorIs(t, store.WarmUsageCache(t.Context()), usagedb.ErrUsageSourceUnavailable)
	require.NoError(t, store.WaitUsageCacheWarm(t.Context()))
	assert.Equal(t, int64(2), captures.Load())
}

func TestPGUsageCacheLaunchPreservesRequestRecency(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		requested, recent, ready bool
	}{{"launch", false, false, false}, {"request", true, false, false}, {"recent request", true, true, false}, {"ready", false, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, store, _ := keptUsageFixture(t)
			ctx := t.Context()
			zone := "Pacific/Honolulu"
			if (usagedb.UsageFilter{}).Location().String() == zone {
				zone = "America/New_York"
			}
			directory := t.TempDir()
			attachUsageCacheProbe(t, store, directory)
			for _, filter := range []usagedb.UsageFilter{{}, {Timezone: zone}} {
				_, err := store.usageCache.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
			}
			require.NoError(t, store.usageCache.Close())
			files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			cached, err := sql.Open("sqlite3", files[0])
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cached.Close()) })
			old := "2020-01-01T00:00:00Z"
			if tc.recent {
				old = time.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339Nano)
			}
			if !tc.ready {
				_, err = cached.ExecContext(ctx, `UPDATE usage_rollup_timezones SET last_requested_at = ?, change_revision = NULL WHERE timezone_name = ?`, old, zone)
				require.NoError(t, err)
			}
			probe := attachUsageCacheProbe(t, store, directory)
			require.NoError(t, store.usageCache.LoadReadiness(ctx))
			store.usageCache.DeferWork()
			var captures atomic.Int64
			probe.afterCapture = func(context.Context) error { captures.Add(1); return nil }
			t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
			hold := store.usageCache.HoldWarm()
			t.Cleanup(hold)
			require.NoError(t, store.WarmUsageCache(ctx))
			if tc.requested {
				_, err := store.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: zone})
				require.NoError(t, err)
			}
			hold()
			require.NoError(t, store.usageCache.WaitWarm(ctx))
			if tc.ready {
				assert.Zero(t, captures.Load())
				return
			}
			var stamp string
			require.NoError(t, cached.QueryRowContext(ctx, `SELECT last_requested_at FROM usage_rollup_timezones WHERE timezone_name = ?`, zone).Scan(&stamp))
			if tc.requested && !tc.recent {
				assert.NotEqual(t, old, stamp)
			} else {
				assert.Equal(t, old, stamp)
			}
		})
	}
}

func TestPGUsageCacheDeferredReadWithBusyCacheWriter(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	filter := usagedb.UsageFilter{Timezone: "Pacific/Honolulu"}
	directory := t.TempDir()
	attachUsageCacheProbe(t, store, directory)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	cached, err := sql.Open("sqlite3", files[0])
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cached.Close()) })
	conn, err := cached.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(ctx, `BEGIN IMMEDIATE`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`) })
	request, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = store.GetDailyUsage(request, filter)
	require.NoError(t, err)
}

func TestPGUsageCacheDeferredReadsReuseDirectResults(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"version 1", "fill in progress"} {
		t.Run(state, func(t *testing.T) {
			_, syncer, writer, _ := keptUsageFixture(t)
			ctx := t.Context()
			if state == "version 1" {
				_, err := writer.pg.ExecContext(ctx, `UPDATE sync_metadata SET value='1' WHERE key='usage_change_journal_version'; DELETE FROM sync_metadata WHERE key IN ('usage_account_revision', 'usage_history_token')`)
				require.NoError(t, err)
			}
			config, err := pgx.ParseConfig(testPGURL(t))
			require.NoError(t, err)
			config.RuntimeParams["search_path"] = syncer.schema
			config.RuntimeParams["TimeZone"] = "UTC"
			trace := &usageQueryTracer{queries: map[string]int{}}
			config.Tracer = trace
			pool := stdlib.OpenDB(*config)
			store := &Store{pg: pool, ownedDB: pool}
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			probe := attachUsageCacheProbe(t, store, t.TempDir())
			store.usageCache.DeferWork()
			t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
			filter := usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC"}
			if state == "fill in progress" {
				started, release := make(chan struct{}), make(chan struct{})
				signal := sync.OnceFunc(func() { close(started) })
				probe.before = func(ctx context.Context, _ []string) error {
					signal()
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				_, err := store.usageCache.GetDailyUsage(ctx, filter)
				require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
				t.Cleanup(func() { close(release) })
				select {
				case <-started:
				case <-time.After(30 * time.Second):
					t.Fatal("warm fill did not start")
				}
			} else {
				hold := store.usageCache.HoldWarm()
				t.Cleanup(hold)
			}
			daily, err := store.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			top, err := store.GetTopSessionsByCost(ctx, filter, 10)
			require.NoError(t, err)
			plan, err := store.GetPlanUsageSessionCounts(ctx, filter)
			require.NoError(t, err)
			require.Equal(t, 1250, daily.Totals.OutputTokens)
			require.Len(t, top, 2)
			require.Equal(t, 1, plan.PlanOnly)
			trace.mu.Lock()
			queries := maps.Clone(trace.queries)
			trace.mu.Unlock()
			require.GreaterOrEqual(t, len(queries), 3, "daily, top, and plan reads must scan their source")
			again, err := store.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, daily, again)
			topAgain, err := store.GetTopSessionsByCost(ctx, filter, 10)
			require.NoError(t, err)
			assert.Equal(t, top, topAgain)
			planAgain, err := store.GetPlanUsageSessionCounts(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, plan, planAgain)
			trace.mu.Lock()
			assert.Equal(t, queries, trace.queries)
			trace.mu.Unlock()
		})
	}
}

func TestPGUsageCacheDeferredReadChangesHistory(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	attachUsageCacheProbe(t, store, t.TempDir())
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	release := store.usageCache.HoldWarm()
	t.Cleanup(release)
	filter := usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC"}
	before, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 1250, before.Totals.OutputTokens)
	var revision int64
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT value::bigint FROM sync_metadata WHERE key='usage_change_revision'`).Scan(&revision))
	tx, err := store.beginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE usage_events SET output_tokens=output_tokens+100 WHERE session_id='paid-a'`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE sync_metadata SET value=$1::bigint::text WHERE key='usage_change_revision'`, revision-1)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	after, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 1350, after.Totals.OutputTokens)
}

func TestPGUsageCacheDeferredReadUsesSnapshot(t *testing.T) {
	t.Parallel()
	_, syncer, writer, _ := keptUsageFixture(t)
	ctx := t.Context()
	config, err := pgx.ParseConfig(testPGURL(t))
	require.NoError(t, err)
	config.RuntimeParams["search_path"] = syncer.schema
	trace := &usageQueryTracer{queries: map[string]int{}, started: make(chan struct{}), release: make(chan struct{})}
	config.Tracer = trace
	pool := stdlib.OpenDB(*config)
	reader := &Store{pg: pool, ownedDB: pool}
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	attachUsageCacheProbe(t, reader, t.TempDir())
	reader.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, reader.usageCache.Close()) })
	release := reader.usageCache.HoldWarm()
	t.Cleanup(release)
	unblock := sync.OnceFunc(func() { close(trace.release) })
	t.Cleanup(unblock)
	filter := usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC"}
	type result struct {
		usage usagedb.DailyUsageResult
		err   error
	}
	done := make(chan result, 1)
	go func() {
		usage, err := reader.GetDailyUsage(ctx, filter)
		done <- result{usage, err}
	}()
	select {
	case <-trace.started:
	case <-time.After(10 * time.Second):
		t.Fatal("usage read did not start")
	}
	_, err = writer.pg.ExecContext(ctx, `UPDATE usage_events SET output_tokens=output_tokens+100 WHERE session_id='paid-a'`)
	require.NoError(t, err)
	unblock()
	first := <-done
	require.NoError(t, first.err)
	require.Equal(t, 1250, first.usage.Totals.OutputTokens)
	after, err := reader.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 1350, after.Totals.OutputTokens)
}

func TestPGUsageCacheWaitsForDirectReadBeforeWarm(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at)
SELECT 'warm-' || n, 'project', 'test-machine', 'claude', '2026-01-01'
FROM generate_series(1, 1100) n`)
	require.NoError(t, err)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	store.usageCache.DeferWork()
	started := make(chan struct{})
	signal := sync.OnceFunc(func() { close(started) })
	probe.before = func(context.Context, []string) error { signal(); return nil }
	release := store.usageCache.HoldWarm()
	t.Cleanup(release)
	_, err = store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
	select {
	case <-started:
		require.FailNow(t, "warm pass started while the direct read was held")
	case <-time.After(2 * time.Second):
	}
	release()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "warm pass did not start after the direct read finished")
	}
	require.Eventually(t, func() bool {
		files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
		if err != nil || len(files) != 1 {
			return false
		}
		cached, err := sql.Open("sqlite3", files[0])
		if err != nil {
			return false
		}
		defer cached.Close()
		var count int
		err = cached.QueryRowContext(ctx, `SELECT count(*) FROM usage_rollup_installs WHERE session_id <> ''`).Scan(&count)
		return err == nil && count > 0
	}, 10*time.Second, 10*time.Millisecond)
}

func TestPGUsageCacheRetriesFailedWarmWithoutAnotherRequest(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	probe := attachUsageCacheProbe(t, store, t.TempDir())
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	store.usageCache.DeferWork()
	var calls atomic.Int64
	probe.before = func(context.Context, []string) error {
		if calls.Add(1) == 1 {
			return errors.New("temporary source failure")
		}
		return nil
	}
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	_, err := store.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, store.usageCache.WaitWarm(ctx))
	require.GreaterOrEqual(t, calls.Load(), int64(2))
	requireCachedUsageMatchesDirect(t, store, filter)
}

func TestPGUsageCacheInterruptedAccountStreamKeepsLastCompleteResult(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,charged_microdollars,dedup_key) VALUES
(1,'cursor','2026-01-01','paid-a',100,'one'), (2,'cursor','2026-01-01','paid-a',200,'two')`)
	require.NoError(t, err)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	requireCachedUsageMatchesDirect(t, store, filter)
	_, err = store.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET charged_microdollars=400 WHERE id=1`)
	require.NoError(t, err)
	interrupted := errors.New("account stream interrupted")
	probe.afterAccount = func() error { return interrupted }
	_, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.ErrorIs(t, err, interrupted)
	files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	cached, err := sql.Open("sqlite3", files[0])
	require.NoError(t, err)
	var charged int64
	require.NoError(t, cached.QueryRowContext(ctx, `SELECT charged_microdollars FROM cursor_usage_facts WHERE source_id=1`).Scan(&charged))
	assert.Equal(t, int64(100), charged)
	require.NoError(t, cached.Close())
	probe.afterAccount = nil
	requireCachedUsageMatchesDirect(t, store, filter)
}

func TestPGUsageCacheRefreshesLargeDeletion(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at)
SELECT 'remove-' || n, 'project', 'test-machine', 'claude', '2026-01-01'
FROM generate_series(1, 1100) n`)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens,occurred_at,dedup_key)
SELECT 'remove-' || n, 'provider', 'paid-a', 10, '2026-01-01', 'event'
FROM generate_series(1, 1100) n`)
	require.NoError(t, err)
	attachUsageCacheProbe(t, store, t.TempDir())
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	requireCachedUsageMatchesDirect(t, store, filter)
	before, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE sessions SET deleted_at=now() WHERE id LIKE 'remove-%'`)
	require.NoError(t, err)
	requireCachedUsageMatchesDirect(t, store, filter)
	after, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 11000, before.Totals.OutputTokens-after.Totals.OutputTokens)
}

type usageCacheProbe struct {
	*pgUsageCacheSource
	mu             sync.Mutex
	extracted      []string
	before         func(context.Context, []string) error
	after          func() error
	beforeAccounts func(context.Context) error
	afterAccount   func() error
	afterCapture   func(context.Context) error
}

type heldKeptRevision struct {
	storeExecutor
	started chan struct{}
	release chan struct{}
}

func (held *heldKeptRevision) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := held.storeExecutor.QueryRowContext(ctx, query, args...)
	if strings.Contains(query, "to_regclass('usage_session_changes')") {
		close(held.started)
		select {
		case <-held.release:
		case <-ctx.Done():
		}
	}
	return row
}

func (probe *usageCacheProbe) CaptureUsage(ctx context.Context, request usagedb.UsageSourceRequest) (usagedb.UsageSourceSnapshot, error) {
	snapshot, err := probe.pgUsageCacheSource.CaptureUsage(ctx, request)
	if err == nil && probe.afterCapture != nil {
		err = probe.afterCapture(ctx)
	}
	return snapshot, err
}

func (probe *usageCacheProbe) StreamUsageAccounts(ctx context.Context, emit func(usagedb.UsageSourceAccount) error) (string, int64, error) {
	if probe.beforeAccounts != nil {
		if err := probe.beforeAccounts(ctx); err != nil {
			return "", 0, err
		}
	}
	return probe.pgUsageCacheSource.StreamUsageAccounts(ctx, func(account usagedb.UsageSourceAccount) error {
		if err := emit(account); err != nil {
			return err
		}
		if probe.afterAccount != nil {
			return probe.afterAccount()
		}
		return nil
	})
}

func (probe *usageCacheProbe) StreamUsage(ctx context.Context, ids []string, emit func(string, usagefacts.Fact) error) (usagedb.UsageSourceSnapshot, error) {
	probe.mu.Lock()
	probe.extracted = append(probe.extracted, ids...)
	before, after := probe.before, probe.after
	probe.mu.Unlock()
	if before != nil {
		if err := before(ctx, ids); err != nil {
			return usagedb.UsageSourceSnapshot{}, err
		}
	}
	snapshot, err := probe.pgUsageCacheSource.StreamUsage(ctx, ids, emit)
	if err == nil && after != nil {
		err = after()
	}
	return snapshot, err
}

func (probe *usageCacheProbe) takeExtracted() []string {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	ids := slices.Clone(probe.extracted)
	probe.extracted = nil
	slices.Sort(ids)
	return slices.Compact(ids)
}

func attachUsageCacheProbe(t *testing.T, store *Store, directory string) *usageCacheProbe {
	t.Helper()
	probe := &usageCacheProbe{pgUsageCacheSource: &pgUsageCacheSource{Store: store, target: "cache-test-target"}}
	reader, err := usagedb.NewUsageCacheReader(directory, probe)
	require.NoError(t, err)
	reader.SetWarmRetryDelayForTest(10 * time.Millisecond)
	store.usageCache = reader
	return probe
}

type usageAggregateReader interface {
	GetDailyUsage(context.Context, usagedb.UsageFilter) (usagedb.DailyUsageResult, error)
	GetTopSessionsByCost(context.Context, usagedb.UsageFilter, int) ([]usagedb.TopSessionEntry, error)
	GetUsageSessionCounts(context.Context, usagedb.UsageFilter) (usagedb.UsageSessionCounts, error)
	GetUsageMatchingSessionCount(context.Context, usagedb.UsageFilter) (int, error)
}

func normalizeUsageTopTimes(rows []usagedb.TopSessionEntry) {
	for i := range rows {
		if stamp, err := time.Parse(time.RFC3339Nano, rows[i].StartedAt); err == nil {
			rows[i].StartedAt = stamp.UTC().Format(time.RFC3339Nano)
		}
	}
}

func requireCachedUsageMatchesDirect(t *testing.T, store *Store, filter usagedb.UsageFilter) {
	t.Helper()
	direct := &Store{pg: store.pg}
	store.runtimeState().pricingMu.Lock()
	direct.SetCustomPricing(store.runtimeState().customPricing)
	store.runtimeState().pricingMu.Unlock()
	require.NoError(t, completeUsageParity(t.Context(), direct, store.usageCache, filter, "", false))
}

// readWarmedUsage reads daily usage from a configured cache, waiting once
// for the background pass that a deferring read queues.
func readWarmedUsage(t *testing.T, store *Store, filter usagedb.UsageFilter) usagedb.DailyUsageResult {
	t.Helper()
	var got usagedb.DailyUsageResult
	var err error
	require.Eventually(t, func() bool {
		got, err = store.usageCache.GetDailyUsage(t.Context(), filter)
		if errors.Is(err, usagedb.ErrUsageCacheWarming) {
			err = store.usageCache.WaitWarm(t.Context())
			return false
		}
		return true
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, err)
	return got
}

func TestPGUsageCacheWindowRestartAndSmallPush(t *testing.T) {
	t.Parallel()
	local, syncer, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at) VALUES('older','old-project','test-machine','codex','2025-01-01'); INSERT INTO usage_events(session_id,source,model,input_tokens,output_tokens,occurred_at,dedup_key) VALUES('older','provider','paid-a',2,100,'2025-01-01','old'); INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',2,200,'persisted-account')`)
	require.NoError(t, err)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	bounded := usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC"}
	var extractions atomic.Int64
	probe.before = func(ctx context.Context, _ []string) error {
		extractions.Add(1)
		_, err := store.pg.ExecContext(ctx, `UPDATE sessions SET display_name=COALESCE(display_name,'')||'!' WHERE id='older'`)
		return err
	}
	_, err = store.GetDailyUsage(ctx, bounded)
	require.NoError(t, err)
	require.Equal(t, []string{"paid-a", "paid-b", "plan"}, probe.takeExtracted())
	require.Equal(t, int64(1), extractions.Load(), "unrelated writes must reuse the completed extraction")
	requireCachedUsageMatchesDirect(t, store, bounded)
	require.NoError(t, store.usageCache.Close())
	probe = attachUsageCacheProbe(t, store, directory)
	requireCachedUsageMatchesDirect(t, store, bounded)
	require.Empty(t, probe.takeExtracted(), "restart must reuse persisted token facts")
	all := usagedb.UsageFilter{Timezone: "UTC"}
	requireCachedUsageMatchesDirect(t, store, all)
	require.Equal(t, []string{"older"}, probe.takeExtracted(), "widening fills missing candidates")
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, "paid-a", []db.UsageEvent{{SessionID: "paid-a", Source: "provider", Model: "paid-a", OutputTokens: 900, DedupKey: "event", OccurredAt: "2026-01-01T09:00:00Z"}}))
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	requireCachedUsageMatchesDirect(t, store, all)
	require.Equal(t, []string{"paid-a"}, probe.takeExtracted(), "push refreshes only the changed session")
	store.SetCustomPricing(map[string]config.CustomModelRate{"paid-a": {OutputMicrodollarsPerMTok: 23000000}})
	requireCachedUsageMatchesDirect(t, store, all)
	require.NoError(t, store.usageCache.Close())
	probe = attachUsageCacheProbe(t, store, directory)
	requireCachedUsageMatchesDirect(t, store, all)
	require.Empty(t, probe.takeExtracted())

	for i, stamp := range []string{"2026-09-06T05:00:00Z", "2026-09-07T15:00:00Z"} {
		id := fmt.Sprintf("santiago-%d", i)
		require.NoError(t, local.UpsertSession(ctx, db.Session{ID: id, Project: "project-a", Machine: "test-machine", Agent: "codex", StartedAt: new(stamp)}))
		require.NoError(t, local.ReplaceSessionUsageEvents(ctx, id, []db.UsageEvent{{SessionID: id, Source: "provider", Model: "paid-a", OutputTokens: 20 * (i + 1), DedupKey: id, OccurredAt: stamp}}))
	}
	pushed, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Empty(t, pushed.Errors)
	for _, restart := range []bool{false, true} {
		if restart {
			require.NoError(t, store.usageCache.Close())
			attachUsageCacheProbe(t, store, directory)
		}
		for _, window := range []struct{ from, to string }{{"2026-09-06", "2026-09-06"}, {"2026-09-05", "2026-09-07"}, {"2026-08-10", "2026-09-08"}} {
			t.Run(fmt.Sprintf("%s..%s/restart=%t", window.from, window.to, restart), func(t *testing.T) {
				requireCachedUsageMatchesDirect(t, store, usagedb.UsageFilter{From: window.from, To: window.to, Timezone: "America/Santiago"})
			})
		}
	}
}

func TestPGUsageCacheRestartDefaultPairwiseParity(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	_, err := store.pg.ExecContext(t.Context(), `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','cursor-model',30,300,'account')`)
	require.NoError(t, err)
	directory := t.TempDir()
	attachUsageCacheProbe(t, store, directory)
	req := service.UsagePairwiseComparisonRequest{
		UsageRequest:      service.UsageRequest{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC", IncludeOneShot: true},
		FallbackToDefault: true,
	}
	direct := &Store{pg: store.pg}
	want, err := service.NewReadOnlyBackend(direct).UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	require.NotEmpty(t, want.Left.Value)
	require.NotEmpty(t, want.Right.Value)
	_, err = store.usageCache.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC"})
	require.NoError(t, err)
	require.NoError(t, store.usageCache.Close())
	reopened := &Store{pg: store.pg, ownedDB: store.DB()}
	attachUsageCacheProbe(t, reopened, directory)
	t.Cleanup(func() { require.NoError(t, reopened.usageCache.Close()) })
	got, err := service.NewReadOnlyBackend(reopened).UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.NoError(t, reopened.usageCache.Close())
	reopened = &Store{pg: store.pg, ownedDB: store.DB()}
	attachUsageCacheProbe(t, reopened, directory)
	backend := service.NewReadOnlyBackend(reopened)
	_, err = backend.UsageSummary(t.Context(), req.UsageRequest)
	require.NoError(t, err)
	got, err = backend.UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, want, got)
	req.LeftDimension, req.LeftValue = "model", "cursor-model"
	req.RightDimension, req.RightValue = "model", "paid-a"
	want, err = service.NewReadOnlyBackend(direct).UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	got, err = backend.UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 30, got.Left.OutputTokens)
	require.Equal(t, want, got)
}

func TestPGUsageCacheAccountReplacementAndPricing(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,input_tokens,output_tokens,charged_microdollars,is_headless,dedup_key) VALUES(100,'cursor','2026-01-01','paid-a',10,20,100,false,'one'),(2000000,'cursor','2026-01-01','paid-a',20,30,200,false,'two')`)
	require.NoError(t, err)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	requireCachedUsageMatchesDirect(t, store, filter)
	probe.takeExtracted()
	var accountReads atomic.Int64
	probe.beforeAccounts = func(context.Context) error { accountReads.Add(1); return nil }
	for _, mutation := range []struct {
		sql            string
		accountChanged bool
	}{
		{`UPDATE cursor_usage_events SET charged_microdollars=500,input_tokens=80 WHERE id=100`, true},
		{`DELETE FROM cursor_usage_events WHERE id=100; INSERT INTO cursor_usage_events(id,agent,occurred_at,model,input_tokens,output_tokens,charged_microdollars,is_headless,dedup_key) VALUES(150,'cursor','2026-01-01','paid-a',40,50,300,false,'three')`, true},
		{`UPDATE model_pricing SET output_microdollars_per_mtok=20000000 WHERE model_pattern='paid-a'`, false},
		{`DELETE FROM model_pricing WHERE model_pattern='paid-a'`, false},
		{`INSERT INTO source_project_identity_observations(source_archive_id,project,machine,observed_at) VALUES('account-journal','project-a','test-machine',now())`, false},
	} {
		accountReads.Store(0)
		_, err := store.pg.ExecContext(ctx, mutation.sql)
		require.NoError(t, err)
		requireCachedUsageMatchesDirect(t, store, filter)
		require.Empty(t, probe.takeExtracted(), "account or metadata changes must reuse session facts")
		if mutation.accountChanged {
			assert.Equal(t, int64(1), accountReads.Load())
		} else {
			assert.Zero(t, accountReads.Load())
		}
	}
	store.SetCustomPricing(map[string]config.CustomModelRate{"paid-a": {OutputMicrodollarsPerMTok: 23000000}})
	requireCachedUsageMatchesDirect(t, store, filter)
	store.SetCustomPricing(nil)
	requireCachedUsageMatchesDirect(t, store, filter)
}

func TestPGUsageAccountUpgradeWaitsForOldWriter(t *testing.T) {
	t.Parallel()
	// An empty database: this test rewinds the change journal to a version
	// without account revisions and tests how its installer upgrades it.
	testPGURL(t)
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	var schema string
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema))
	quoted, err := quoteIdentifier(schema)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, fmt.Sprintf(`
DROP FUNCTION mark_dashboard_messages() CASCADE;
DROP FUNCTION mark_dashboard_tool_calls() CASCADE;
DROP FUNCTION mark_activity_spawn() CASCADE;
DELETE FROM sync_metadata WHERE key IN ('dashboard_common','dashboard_tools','dashboard_velocity','dashboard_signals','dashboard_scope');
UPDATE sync_metadata SET value='2' WHERE key='usage_change_journal_version';
DELETE FROM sync_metadata WHERE key='usage_account_revision';
CREATE OR REPLACE FUNCTION stamp_usage_change() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, %[1]s, pg_temp AS $journal$%[2]s$journal$;
CREATE OR REPLACE FUNCTION mark_usage_cursor_usage_events() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, %[1]s, pg_temp AS $journal$%[3]s$journal$`, quoted, stampUsageChangeFunctionBodyPG, fmt.Sprintf(markUsageChangeFunctionBodyPG, "''", "true", "*")))
	require.NoError(t, err)
	writer, err := store.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Rollback() })
	_, err = writer.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',3,300,'upgrade')`)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() { ensureUsageChangeJournalPG(ctx, store.DB()); close(done) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := store.pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation='cursor_usage_events'::regclass AND mode='ShareRowExclusiveLock' AND NOT granted)`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, writer.Commit())
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "journal upgrade did not finish")
	}
	var accountRevision, changeRevision int64
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT (SELECT value::bigint FROM sync_metadata WHERE key='usage_account_revision'), (SELECT value::bigint FROM sync_metadata WHERE key='usage_change_revision')`).Scan(&accountRevision, &changeRevision))
	require.Equal(t, changeRevision, accountRevision)
	attachUsageCacheProbe(t, store, t.TempDir())
	requireCachedUsageMatchesDirect(t, store, usagedb.UsageFilter{Timezone: "UTC"})
}

func TestPGUsageCacheSnapshotPeersAndRanking(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at) VALUES('first','first-project','test-machine','claude','2026-01-01'),('second','second-project','test-machine','claude','2026-01-01');
 INSERT INTO messages(session_id,ordinal,role,content,timestamp,model,token_usage,claude_message_id,claude_request_id) VALUES
 ('first',0,'assistant','','2026-01-01 09:00:00.000001','paid-a','{"input_tokens":2,"output_tokens":900.0}','snapshot','request'),
 ('second',0,'assistant','','2026-01-01 09:00:00.000002','paid-b','{"input_tokens":4,"output_tokens":10}','snapshot','request')`)
	require.NoError(t, err)
	attachUsageCacheProbe(t, store, t.TempDir())
	filter := usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC", Project: "first-project"}
	requireCachedUsageMatchesDirect(t, store, filter)
	daily, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 10, daily.Totals.OutputTokens, "SQL ranking rejects a decimal-formatted integer that Go billing accepts")
	for _, mutation := range []string{`UPDATE sessions SET deleted_at=clock_timestamp() WHERE id='second'`, `UPDATE sessions SET deleted_at=NULL WHERE id='second'`, `UPDATE sessions SET group_key='job',session_name='daily job' WHERE id IN ('first','second')`} {
		_, err := store.pg.ExecContext(ctx, mutation)
		require.NoError(t, err)
		requireCachedUsageMatchesDirect(t, store, filter)
	}
}

func TestPGUsageCacheCloseFill(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	started, release := make(chan struct{}), make(chan struct{})
	once := sync.Once{}
	probe.before = func(ctx context.Context, _ []string) error {
		once.Do(func() { close(started) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	finishRelease := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finishRelease)
	finished := make(chan error, 1)
	go func() { _, err := store.usageCache.GetDailyUsage(t.Context(), filter); finished <- err }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "fill did not reach extraction")
	}
	require.NoError(t, store.usageCache.Close())
	require.ErrorIs(t, <-finished, context.Canceled)
	finishRelease()
	attachUsageCacheProbe(t, store, directory)
	requireCachedUsageMatchesDirect(t, store, filter)
}

func TestPGUsageCacheConcurrentHandlesFillSameWindow(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	started, release := make(chan struct{}), make(chan struct{})
	once := sync.Once{}
	probe.before = func(ctx context.Context, _ []string) error {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	finishRelease := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finishRelease)
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	type outcome struct {
		result usagedb.DailyUsageResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := store.usageCache.GetDailyUsage(t.Context(), filter)
		done <- outcome{result, err}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "fill did not reach extraction")
	}
	concurrent := &Store{pg: store.pg, ownedDB: store.DB()}
	second := attachUsageCacheProbe(t, concurrent, directory)
	t.Cleanup(func() { require.NoError(t, concurrent.usageCache.Close()) })
	requireCachedUsageMatchesDirect(t, concurrent, filter)
	finishRelease()
	first := <-done
	require.NoError(t, first.err)
	want, err := (&Store{pg: store.pg}).GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, want, first.result)
	require.NotEmpty(t, second.takeExtracted())
}

func TestPGUsageCacheTopRankingControlsAndGroupedRemainder(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at,group_key)
 SELECT 'expensive-'||n,'project-a','test-machine','codex','2026-01-01'::timestamptz,CASE WHEN n<=2 THEN 'shared' ELSE '' END FROM generate_series(1,4)n;
 INSERT INTO usage_events(session_id,source,model,input_tokens,output_tokens,occurred_at,dedup_key)
 SELECT id,'provider','paid-a',1,600,started_at,id FROM sessions WHERE id LIKE 'expensive-%'`)
	require.NoError(t, err)
	attachUsageCacheProbe(t, store, t.TempDir())
	direct := &Store{pg: store.pg}
	filter := usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC"}
	for _, grouped := range []bool{false, true} {
		filter.TopSessionsByGroup = grouped
		for _, selection := range []usagedb.UsageTokenTypes{0, usagedb.UsageTokenTypeOutput, usagedb.UsageTokenTypeInput} {
			filter.TopSessionsSort = "cost"
			if selection != 0 {
				filter.TopSessionsSort = "tokens"
			}
			filter.TopSessionsTokenTypes = selection
			want, err := direct.GetTopSessionsByCost(ctx, filter, 1)
			require.NoError(t, err)
			normalizeUsageTopTimes(want)
			public, err := store.GetTopSessionsByCost(ctx, filter, 1)
			require.NoError(t, err)
			normalizeUsageTopTimes(public)
			require.Equal(t, want, public)
		}
	}
	// Limit changes share the same selection but need their complete ranked rows.
	filter.TopSessionsSort = "tokens"
	filter.TopSessionsTokenTypes = usagedb.UsageTokenTypeOutput
	want, err := direct.GetTopSessionsByCost(ctx, filter, 3)
	require.NoError(t, err)
	got, err := store.GetTopSessionsByCost(ctx, filter, 3)
	require.NoError(t, err)
	normalizeUsageTopTimes(want)
	normalizeUsageTopTimes(got)
	require.Equal(t, want, got)
	require.Len(t, got, 4)
	require.Equal(t, "shared", got[0].GroupKey)
	require.Equal(t, 1200, got[0].OutputTokens)
	require.Empty(t, got[2].GroupKey)
	require.Equal(t, 600, got[2].OutputTokens)
	require.Empty(t, got[3].SessionID)
	require.Equal(t, 1100, got[3].OutputTokens)
}

func TestPGUsageCacheSessionFilters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mutation string
		filter         usagedb.UsageFilter
		wantTokens     int
	}{
		{"termination", `UPDATE sessions SET termination_status=CASE WHEN id='paid-a' THEN 'clean' ELSE NULL END`, usagedb.UsageFilter{Termination: "clean", Timezone: "UTC"}, 500},
		{"recency", `UPDATE sessions SET created_at=NULL,started_at=NULL,ended_at=NULL WHERE id!='paid-a'`, usagedb.UsageFilter{ActiveSince: "2026-01-01T00:00:00Z", Timezone: "UTC"}, 500},
		{"local activity day", `INSERT INTO sessions(id,project,machine,agent,started_at) VALUES('activity-midnight','activity-project','test-machine','codex','2026-01-01'); INSERT INTO messages(session_id,ordinal,role,content,timestamp,model) VALUES('activity-midnight',0,'assistant','','2026-01-02 00:30:00+00','activity')`, usagedb.UsageFilter{From: "2026-01-01", To: "2026-01-01", Timezone: "America/New_York"}, 1250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, store, _ := keptUsageFixture(t)
			ctx := t.Context()
			_, err := store.pg.ExecContext(ctx, tc.mutation)
			require.NoError(t, err)
			attachUsageCacheProbe(t, store, t.TempDir())
			direct := &Store{pg: store.pg}
			want, err := direct.GetDailyUsage(ctx, tc.filter)
			require.NoError(t, err)
			require.Equal(t, tc.wantTokens, want.Totals.OutputTokens)
			requireCachedUsageMatchesDirect(t, store, tc.filter)
		})
	}
}

func TestPGUsageCacheChronologicalTimestamps(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, toOnly string
		warm         bool
	}{
		{name: "chronological"},
		{name: "to-only ordinary/cold", toOnly: "ordinary"},
		{name: "to-only ordinary/warm", toOnly: "ordinary", warm: true},
		{name: "to-only exceptions/cold", toOnly: "exceptions"},
		{name: "to-only exceptions/warm", toOnly: "exceptions", warm: true},
		{name: "to-only undated billed session/cold", toOnly: "undated billed session"},
		{name: "to-only undated billed session/warm", toOnly: "undated billed session", warm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, syncer, store := newUsageJournalFixture(t)
			ctx := t.Context()
			require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "model-a", OutputPerMTok: money.MustParseDollars("10")}}))
			if tc.toOnly != "" {
				require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "session-a", Project: "project-a", Machine: "test-machine", Agent: "copilot"}))
				messages := []db.Message{
					{SessionID: "session-a", Ordinal: 0, Role: "assistant", Content: "undated", Model: "model-a", TokenUsage: []byte(`{"output_tokens":10}`)},
					{SessionID: "session-a", Ordinal: 1, Role: "user", Content: "dated", Timestamp: "2026-01-01T09:00:00Z"},
				}
				if tc.toOnly != "undated billed session" {
					messages[1].Role, messages[1].Model, messages[1].TokenUsage = "assistant", "model-a", []byte(`{"output_tokens":30}`)
				}
				if tc.toOnly == "exceptions" {
					// A shared ID with mixed models keeps the undated rows on the
					// exception tier; the dated row stays an ordinary rollup.
					messages[0].SourceUUID, messages[1].SourceUUID = "undated-uuid", "dated-uuid"
					messages = append(messages, db.Message{SessionID: "session-a", Ordinal: 2, Role: "assistant", Content: "undated duplicate", Model: "model-b", TokenUsage: []byte(`{"output_tokens":10}`), SourceUUID: "undated-uuid"})
				}
				require.NoError(t, local.InsertMessages(ctx, messages))
			} else {
				for _, session := range []struct{ id, started string }{
					{"undated", ""},
					{"dated", "2026-01-01T09:00:00.000001Z"},
					{"fallback-a", "2026-01-01T09:00:00Z"},
					{"fallback-b", "2026-01-01T09:00:00.000001Z"},
					{"fraction-a", "2026-01-01T09:00:00Z"},
					{"fraction-b", "2026-01-01T09:00:00.000001Z"},
					{"fractional", "2026-01-01T09:00:00Z"},
					{"reported", ""},
				} {
					var started *string
					if session.started != "" {
						started = new(session.started)
					}
					require.NoError(t, local.UpsertSession(ctx, db.Session{ID: session.id, Project: "project-a", Machine: "test-machine", Agent: "copilot", StartedAt: started}))
				}
				require.NoError(t, local.InsertMessages(ctx, []db.Message{
					{SessionID: "undated", Ordinal: 0, Role: "assistant", Model: "model-a", TokenUsage: []byte(`{"output_tokens":10}`), SourceUUID: "shared-uuid"},
					{SessionID: "dated", Ordinal: 0, Role: "assistant", Model: "model-a", Timestamp: "2026-01-01T09:00:00.000001Z", TokenUsage: []byte(`{"output_tokens":30}`), SourceUUID: "shared-uuid"},
					{SessionID: "fallback-a", Ordinal: 0, Role: "assistant", Model: "model-a", TokenUsage: []byte(`{"output_tokens":10}`), SourceUUID: "fallback-uuid"},
					{SessionID: "fallback-b", Ordinal: 0, Role: "assistant", Model: "model-a", Timestamp: "2026-01-01T09:00:00.000001Z", TokenUsage: []byte(`{"output_tokens":30}`), SourceUUID: "fallback-uuid"},
					{SessionID: "fraction-a", Ordinal: 0, Role: "assistant", Model: "model-a", Timestamp: "2026-01-01T09:00:00Z", TokenUsage: []byte(`{"output_tokens":10}`), SourceUUID: "fraction-uuid"},
					{SessionID: "fraction-b", Ordinal: 0, Role: "assistant", Model: "model-a", Timestamp: "2026-01-01T09:00:00.000001Z", TokenUsage: []byte(`{"output_tokens":30}`), SourceUUID: "fraction-uuid"},
				}))
				require.NoError(t, local.ReplaceSessionUsageEvents(ctx, "fractional", []db.UsageEvent{
					{SessionID: "fractional", Source: "session", Model: "model-a", Cost: new(money.Money{Microdollars: 100}), CostSource: usagedb.CopilotReportedCostSource, OccurredAt: "2026-01-01T09:00:00Z", DedupKey: "first-cost"},
					{SessionID: "fractional", Source: "session", Model: "model-a", Cost: new(money.Money{Microdollars: 200}), CostSource: usagedb.CopilotReportedCostSource, OccurredAt: "2026-01-01T09:00:00.000001Z", DedupKey: "last-cost"},
				}))
				require.NoError(t, local.ReplaceSessionUsageEvents(ctx, "reported", []db.UsageEvent{
					{SessionID: "reported", Source: "message", Model: "model-a", OutputTokens: 10, Cost: new(money.Money{Microdollars: 100}), CostSource: usagedb.CopilotReportedCostSource, DedupKey: "undated"},
					{SessionID: "reported", Source: "message", Model: "model-a", OutputTokens: 30, Cost: new(money.Money{Microdollars: 200}), CostSource: usagedb.CopilotReportedCostSource, OccurredAt: "2026-01-01T09:00:00Z", DedupKey: "dated"},
				}))
			}
			pushed, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			require.Empty(t, pushed.Errors)
			filter := usagedb.UsageFilter{Timezone: "UTC"}
			if tc.toOnly != "" {
				filter.To = "2026-01-01"
			}
			want, err := store.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			if tc.toOnly == "undated billed session" {
				require.Zero(t, want.Totals.OutputTokens)
			}
			attachUsageCacheProbe(t, store, t.TempDir())
			if tc.warm {
				all, err := store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
				require.NoError(t, err)
				require.Equal(t, want.Totals.OutputTokens+10, all.Totals.OutputTokens)
			}
			requireCachedUsageMatchesDirect(t, store, filter)
		})
	}
}

func TestPGUsageCacheUnreadableJournalStopsWarming(t *testing.T) {
	t.Parallel()
	_, syncer, _, _ := keptUsageFixture(t)
	ctx := t.Context()
	roleURL := newUsageJournalRole(t, syncer, `GRANT SELECT ON ALL TABLES IN SCHEMA `+syncer.schema+` TO ROLE; REVOKE SELECT ON usage_session_changes FROM ROLE`)
	reader, err := NewStore(ctx, roleURL, syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	source := &pgUsageCacheSource{Store: reader, target: "read-only-target"}
	var systemID string
	require.NoError(t, reader.pg.QueryRowContext(ctx, `SELECT (pg_control_system()).system_identifier::text`).Scan(&systemID))
	for _, after := range []*int64{nil, new(int64)} {
		_, err := source.CaptureUsage(ctx, usagedb.UsageSourceRequest{Filter: usagedb.UsageFilter{Timezone: "UTC"}, AfterRevision: after})
		require.ErrorIs(t, err, usagedb.ErrUsageSourceUnavailable)
		require.True(t, isInsufficientPrivilege(err))
	}
	require.NoError(t, reader.ConfigureUsageCache(ctx, t.TempDir(), roleURL, syncer.schema))
	t.Cleanup(func() { require.NoError(t, reader.usageCache.Close()) })
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	got, err := reader.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 1250, got.Totals.OutputTokens)
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	require.NoError(t, reader.usageCache.WaitWarm(wait))
}

func TestPGUsageCacheDirectFallbackAndRecovery(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"granted role", "initial denial", "cancelled caller", "extraction failure", "busy sessions", "busy accounts", "pricing mutation", "late journal installation"} {
		t.Run(name, func(t *testing.T) {
			_, syncer, owner, counter := keptUsageFixture(t)
			ctx := t.Context()
			reader, roleURL := owner, testPGURL(t)
			var role string
			if name == "initial denial" || name == "granted role" {
				roleURL = newUsageJournalRole(t, syncer, `GRANT SELECT ON ALL TABLES IN SCHEMA `+syncer.schema+` TO ROLE`)
				var err error
				reader, err = NewStore(ctx, roleURL, syncer.schema, true)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				if name == "initial denial" {
					require.NoError(t, reader.pg.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
					_, err = owner.pg.ExecContext(ctx, `REVOKE SELECT ON usage_session_changes FROM `+role)
					require.NoError(t, err)
				}
			}
			if name == "late journal installation" {
				_, err := owner.pg.ExecContext(ctx, dropUsageChangeJournalSQL)
				require.NoError(t, err)
				_, err = owner.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,input_tokens,output_tokens,charged_microdollars,dedup_key) VALUES (2,'cursor','2026-01-01','paid-a',1,7,77,'old-account-a'), (1000000,'cursor','2026-01-01','paid-a',1,11,111,'old-account-b')`)
				require.NoError(t, err)
			}
			directory := t.TempDir()
			filter := usagedb.UsageFilter{Timezone: "UTC"}
			if name == "cancelled caller" {
				attachUsageCacheProbe(t, reader, directory)
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				counter.mu.Lock()
				before := maps.Clone(counter.queries)
				counter.mu.Unlock()
				_, err := reader.GetUsageSessionCounts(cancelled, filter)
				require.ErrorIs(t, err, context.Canceled)
				counter.mu.Lock()
				after := maps.Clone(counter.queries)
				counter.mu.Unlock()
				require.Equal(t, before, after, "cancelled cache requests must not start direct queries")
				return
			}
			if name == "busy sessions" || name == "busy accounts" || name == "pricing mutation" {
				_, err := reader.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',2,3,'account-one')`)
				require.NoError(t, err)
				probe := attachUsageCacheProbe(t, reader, directory)
				var mutations atomic.Int64
				mutation := func(ctx context.Context) error {
					mutations.Add(1)
					query := `UPDATE usage_events SET output_tokens=output_tokens+1 WHERE session_id='paid-a'`
					if name == "busy accounts" {
						query = `UPDATE cursor_usage_events SET charged_microdollars=charged_microdollars+1 WHERE id=1`
					} else if name == "pricing mutation" {
						query = `UPDATE model_pricing SET output_microdollars_per_mtok=17000000 WHERE model_pattern='paid-a'`
					}
					_, err := reader.pg.ExecContext(ctx, query)
					return err
				}
				if name == "busy accounts" {
					probe.beforeAccounts = mutation
				} else {
					probe.before = func(ctx context.Context, _ []string) error { return mutation(ctx) }
				}
				read := reader.GetDailyUsage
				if name == "pricing mutation" {
					read = reader.usageCache.GetDailyUsage
				}
				got, err := read(ctx, filter)
				require.NoError(t, err)
				require.Positive(t, mutations.Load(), "the source mutation must occur during the read")
				probe.before, probe.beforeAccounts = nil, nil
				want, err := (&Store{pg: reader.pg}).GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				require.Equal(t, want, got)
				if name == "pricing mutation" {
					require.Equal(t, int64(12253), got.Totals.TotalCost.Microdollars)
				}
				return
			}
			if name == "extraction failure" {
				probe := attachUsageCacheProbe(t, reader, directory)
				requireCachedUsageMatchesDirect(t, reader, filter)
				_, err := owner.pg.ExecContext(ctx, `UPDATE usage_events SET output_tokens=5000 WHERE session_id='paid-a'`)
				require.NoError(t, err)
				// A fill can stop while its caller remains active. Classify the caller,
				// rather than the fill error, when deciding whether to read directly.
				var output bytes.Buffer
				reader.usageCache.SetLogger(log.New(&output, "", 0))
				for _, failure := range []error{errors.New("injected remote extraction failure"), context.Canceled, context.DeadlineExceeded} {
					probe.before = func(context.Context, []string) error { return failure }
					_, err := reader.usageCache.GetDailyUsage(ctx, filter)
					require.ErrorIs(t, err, failure)
					cacheErr := err
					output.Reset()
					active := &Store{pg: reader.pg, usageCache: reader.usageCache}
					got, err := active.GetDailyUsage(ctx, filter)
					require.NoError(t, err)
					require.Equal(t, "postgres usage cache: falling back to direct read: "+cacheErr.Error()+"\n", output.String())
					require.Equal(t, 5750, got.Totals.OutputTokens)
					for _, grouped := range []bool{false, true} {
						filter.TopSessionsByGroup = grouped
						require.NoError(t, completeUsageParity(t.Context(), &Store{pg: reader.pg}, active, filter, "paid-a", false))
					}
				}
				probe.before = nil
				requireCachedUsageMatchesDirect(t, reader, filter)
				return
			}
			if name == "granted role" {
				source := &pgUsageCacheSource{Store: reader, target: "read-only-target"}
				snapshot, err := source.CaptureUsage(ctx, usagedb.UsageSourceRequest{Filter: filter})
				require.NoError(t, err)
				var systemID, timeline string
				require.NoError(t, reader.pg.QueryRowContext(ctx, `SELECT (pg_control_system()).system_identifier::text, substring(pg_walfile_name(pg_current_wal_lsn()), 1, 8)`).Scan(&systemID, &timeline))
				require.Contains(t, snapshot.DatabaseID, "|"+systemID+"|"+timeline)
				counter := &usageReadCounter{storeExecutor: reader.pg, queries: map[string]int{}}
				reader.pg = counter
				first, err := reader.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				queries := maps.Clone(counter.queries)
				second, err := reader.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				require.Equal(t, first, second)
				require.Equal(t, queries, counter.queries)
				attachUsageCacheProbe(t, reader, directory)
				requireCachedUsageMatchesDirect(t, reader, filter)
				require.NoError(t, reader.usageCache.Close())
				probe := attachUsageCacheProbe(t, reader, directory)
				requireCachedUsageMatchesDirect(t, reader, filter)
				require.Empty(t, probe.takeExtracted(), "a read-only restart must reuse persisted facts")
				reader.usageCache.DeferWork()
				_, err = owner.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',10,100,'read-only-account')`)
				require.NoError(t, err)
				_, err = reader.usageCache.GetDailyUsage(ctx, filter)
				require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
				want, err := (&Store{pg: reader.pg}).GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				got, err := reader.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				require.Equal(t, want, got)
				require.NoError(t, reader.usageCache.WaitWarm(ctx))
				requireCachedUsageMatchesDirect(t, reader, filter)
				var output bytes.Buffer
				reader.usageCache.SetLogger(log.New(&output, "", 0))
				_, err = owner.pg.ExecContext(ctx, dropUsageChangeJournalSQL)
				require.NoError(t, err)
				filter.From = "2026-01-01"
				got, err = reader.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				want, err = (&Store{pg: reader.pg}).GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				require.Equal(t, want, got)
				assert.NotContains(t, output.String(), "falling back to direct read")
				return
			}
			require.NoError(t, reader.ConfigureUsageCache(ctx, directory, roleURL, syncer.schema))
			require.NotNil(t, reader.usageCache)
			if name == "late journal installation" {
				var output bytes.Buffer
				reader.usageCache.SetLogger(log.New(&output, "", 0))
				want, err := (&Store{pg: reader.pg}).GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				for range 10 {
					got, err := reader.GetDailyUsage(ctx, filter)
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				require.NoError(t, reader.usageCache.WaitWarm(ctx))
				assert.NotContains(t, output.String(), "falling back to direct read")
				assert.NotContains(t, output.String(), "warming usage cache")
			}
			if name == "initial denial" {
				_, err := (&pgUsageCacheSource{Store: reader}).SummarizeUsageChanges(ctx, 0)
				require.ErrorIs(t, err, usagedb.ErrUsageSourceUnavailable)
			} else {
				_, err := reader.usageCache.GetDailyUsage(ctx, filter)
				require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
			}
			for _, grouped := range []bool{false, true} {
				filter.TopSessionsByGroup = grouped
				require.NoError(t, completeUsageParity(t.Context(), &Store{pg: reader.pg}, reader, filter, "paid-a", false))
			}
			if name == "initial denial" {
				_, err := owner.pg.ExecContext(ctx, `GRANT SELECT ON usage_session_changes TO `+role)
				require.NoError(t, err)
				require.NoError(t, reader.usageCache.WaitWarm(ctx))
				readWarmedUsage(t, reader, filter)
				requireCachedUsageMatchesDirect(t, reader, filter)
			}
			if name == "late journal installation" {
				require.NoError(t, EnsureSchema(ctx, syncer.pg, syncer.schema))
				for _, restart := range []bool{false, true} {
					if restart {
						require.NoError(t, reader.usageCache.Close())
						reader.usageCache = nil
						require.NoError(t, reader.ConfigureUsageCache(ctx, directory, roleURL, syncer.schema))
					}
					got := readWarmedUsage(t, reader, filter)
					require.Equal(t, 1268, got.Totals.OutputTokens)
					require.Equal(t, int64(8938), got.Totals.TotalCost.Microdollars)
					requireCachedUsageMatchesDirect(t, reader, filter)
				}
			}
		})
	}
}

func TestPGUsageCacheAccountTotalsMatchDirect(t *testing.T) {
	t.Parallel()
	local, syncer, store := newUsageJournalFixture(t)
	ctx := t.Context()
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "session-a", Project: "project-a", Machine: "test-machine", Agent: "copilot", StartedAt: new("2026-01-01T09:00:00Z")}))
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, "session-a", []db.UsageEvent{{SessionID: "session-a", Source: "provider", Model: "model-a", OutputTokens: 30, Cost: new(money.Money{Microdollars: 300}), CostSource: usagedb.CopilotReportedCostSource, OccurredAt: "2026-01-01T09:00:00Z", DedupKey: "event"}}))
	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "model-a", OutputPerMTok: money.MustParseDollars("10")}, {ModelPattern: "model-b", OutputPerMTok: money.MustParseDollars("5")}}))
	require.NoError(t, local.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{
		{OccurredAt: "2026-01-01T08:00:00Z", Model: "model-a", OutputTokens: 10, Charged: money.Money{Microdollars: 100}, DedupKey: "session-a:provider:event"},
		{OccurredAt: "2026-01-01T10:00:00Z", Model: "model-a", OutputTokens: 20, Charged: money.Money{Microdollars: 200}, DedupKey: "human-a"},
		{OccurredAt: "2026-01-01T10:00:00Z", Model: "model-a", OutputTokens: 25, Charged: money.Money{Microdollars: 250}, DedupKey: "same-time"},
		{OccurredAt: "2026-01-02T10:00:00Z", Model: "model-b", OutputTokens: 40, Charged: money.Money{Microdollars: 400}, IsHeadless: true, DedupKey: "session-b:provider:event"},
		{Agent: "other-account", OccurredAt: "2026-01-02T11:00:00Z", Model: "model-b", OutputTokens: 50, Charged: money.Money{Microdollars: 500}, DedupKey: "other-b"},
		{OccurredAt: "2026-01-03T11:00:00Z", Model: "unpriced", OutputTokens: 60, Charged: money.Money{Microdollars: 600}, DedupKey: "later"},
	}))
	pushed, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Empty(t, pushed.Errors)
	attachUsageCacheProbe(t, store, t.TempDir())
	filters := []usagedb.UsageFilter{
		{Timezone: "UTC"},
		{From: "2026-01-01", To: "2026-01-01", Timezone: "UTC", Breakdowns: true},
		{Timezone: "America/New_York"},
		{From: "2026-01-02", To: "2026-01-02", Timezone: "UTC"},
		{Agent: "cursor", Timezone: "UTC"},
		{ExcludeAgent: "cursor", Timezone: "UTC"},
		{AutomatedScope: "human", Timezone: "UTC"},
		{AutomatedScope: "automated", Timezone: "UTC"},
		{Model: "model-b", Timezone: "UTC"},
		{ExcludeModel: "model-a", Timezone: "UTC"},
	}
	for _, filter := range filters {
		requireCachedUsageMatchesDirect(t, store, filter)
	}
	top, err := store.usageCache.GetTopSessionsByCost(ctx, usagedb.UsageFilter{Timezone: "UTC"}, 20)
	require.NoError(t, err)
	require.Len(t, top, 1)
	require.Equal(t, "session-a", top[0].SessionID)
	require.Equal(t, 30, top[0].OutputTokens)
	require.Equal(t, int64(300), top[0].Cost.Microdollars)
	// A session that later reports an account key moves that account row
	// back to request-time deduplication. The account rows stay unchanged.
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "session-b", Project: "project-a", Machine: "test-machine", Agent: "copilot", StartedAt: new("2026-01-02T09:00:00Z")}))
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, "session-b", []db.UsageEvent{{SessionID: "session-b", Source: "provider", Model: "model-b", OutputTokens: 70, OccurredAt: "2026-01-02T09:00:00Z", DedupKey: "event"}}))
	pushed, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Empty(t, pushed.Errors)
	for _, filter := range filters {
		requireCachedUsageMatchesDirect(t, store, filter)
	}
}

func TestPGUsageCacheRecoversRewoundJournal(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',3,100,'restored-account')`)
	require.NoError(t, err)
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	peer := &Store{pg: store.pg, ownedDB: store.DB()}
	attachUsageCacheProbe(t, peer, directory)
	t.Cleanup(func() { require.NoError(t, peer.usageCache.Close()) })
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	before, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	_, err = peer.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	_, err = peer.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	_, err = peer.GetTopSessionsByCost(ctx, filter, 10)
	require.NoError(t, err)
	held := &heldKeptRevision{storeExecutor: peer.pg, started: make(chan struct{}), release: make(chan struct{})}
	peer.pg = held
	release := sync.OnceFunc(func() { close(held.release) })
	t.Cleanup(release)
	version := make(chan string, 1)
	go func() { version <- peer.keptUsageVersion(ctx, "held") }()
	<-held.started
	var oid uint32
	var revision, marker int64
	var sessionVersion string
	var sessionRevision int64
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT 'usage_session_changes'::regclass::oid, (SELECT value::bigint FROM sync_metadata WHERE key='usage_change_revision'), (SELECT revision FROM usage_session_changes WHERE session_id='')`).Scan(&oid, &revision, &marker))
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT s.xmin::text, c.revision FROM sessions s JOIN usage_session_changes c ON c.session_id=s.id WHERE s.id='paid-a'`).Scan(&sessionVersion, &sessionRevision))
	require.Positive(t, marker)
	_, err = store.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET charged_microdollars=300 WHERE id=1`)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE usage_events SET output_tokens=900 WHERE session_id='paid-a'`)
	require.NoError(t, err)
	restored := marker - 1
	require.Positive(t, restored)
	_, err = store.pg.ExecContext(ctx, `UPDATE usage_session_changes SET revision=$1 WHERE revision>$1`, restored)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE usage_session_changes SET revision=$1 WHERE session_id='paid-a'`, sessionRevision)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE sync_metadata SET value=($1::bigint)::text WHERE key='usage_change_revision'`, restored)
	require.NoError(t, err)
	var restoredOID uint32
	var restoredRevision, restoredMarker int64
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT 'usage_session_changes'::regclass::oid, (SELECT value::bigint FROM sync_metadata WHERE key='usage_change_revision'), (SELECT revision FROM usage_session_changes WHERE session_id='')`).Scan(&restoredOID, &restoredRevision, &restoredMarker))
	require.Equal(t, oid, restoredOID)
	require.Less(t, restoredRevision, revision)
	require.Less(t, restoredMarker, marker)
	t.Logf("journal oid=%d revision=%d->%d marker=%d->%d account=100->300", oid, revision, restoredRevision, marker, restoredMarker)
	want, err := (&Store{pg: store.pg}).GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	var restoredVersion string
	var restoredSessionRevision int64
	require.NoError(t, store.pg.QueryRowContext(ctx, `SELECT s.xmin::text, c.revision FROM sessions s JOIN usage_session_changes c ON c.session_id=s.id WHERE s.id='paid-a'`).Scan(&restoredVersion, &restoredSessionRevision))
	require.Equal(t, sessionVersion, restoredVersion)
	require.Equal(t, sessionRevision, restoredSessionRevision)
	require.Equal(t, 400, want.Totals.OutputTokens-before.Totals.OutputTokens)
	require.Equal(t, int64(4200), want.Totals.TotalCost.Microdollars-before.Totals.TotalCost.Microdollars)
	store.usageCache.DeferWork()
	_, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
	got, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.NoError(t, store.usageCache.WaitWarm(ctx))
	release()
	require.Empty(t, <-version, "a recovery during version capture must disable retained reuse")
	peer.pg = held.storeExecutor
	got, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err, "cache should warm after journal rewind")
	require.Equal(t, want, got)
	_, err = store.pg.ExecContext(ctx, `UPDATE sync_metadata SET value=($1::bigint)::text WHERE key='usage_change_revision'`, revision)
	require.NoError(t, err)
	got, err = peer.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want.Totals, got.Totals)
	top, err := peer.GetTopSessionsByCost(ctx, filter, 10)
	require.NoError(t, err)
	wantTop, err := (&Store{pg: store.pg}).GetTopSessionsByCost(ctx, filter, 10)
	require.NoError(t, err)
	require.Equal(t, wantTop, top)
	got, err = peer.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	probe.takeExtracted()
	got, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Empty(t, probe.takeExtracted(), "rebuilt cache must be reused")
	require.NoError(t, store.usageCache.Close())
	probe = attachUsageCacheProbe(t, store, directory)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	got, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Empty(t, probe.takeExtracted(), "restart must reuse rebuilt cache")
}

func TestPGUsageCacheRewindWithUnclaimedTimezone(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',3,100,'account')`)
	require.NoError(t, err)
	directory := t.TempDir()
	attachUsageCacheProbe(t, store, directory)
	_, err = store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET charged_microdollars=300 WHERE id=1`)
	require.NoError(t, err)
	_, err = store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE sync_metadata SET value=(value::bigint - 100)::text WHERE key IN ('usage_change_revision','usage_account_revision')`)
	require.NoError(t, err)
	store.usageCache.DeferWork()
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	filter := usagedb.UsageFilter{Timezone: "America/Los_Angeles"}
	want, err := (&Store{pg: store.pg}).GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	got, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	require.NoError(t, store.usageCache.WaitWarm(wait))
	got, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestPGUsageCacheNewerClaimDoesNotResetOlderSnapshot(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	directory := t.TempDir()
	probe := attachUsageCacheProbe(t, store, directory)
	peer := &Store{pg: store.pg, ownedDB: store.DB()}
	attachUsageCacheProbe(t, peer, directory)
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	t.Cleanup(func() { require.NoError(t, peer.usageCache.Close()) })
	_, err := store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(directory, "usage-cache-v*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	cached, err := sql.Open("sqlite3", files[0])
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cached.Close()) })
	var before, after int64
	require.NoError(t, cached.QueryRowContext(ctx, `SELECT value FROM usage_cache_metadata WHERE key='reset_epoch'`).Scan(&before))
	started, release := make(chan struct{}), make(chan struct{})
	signal := sync.OnceFunc(func() { close(started) })
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	probe.afterCapture = func(ctx context.Context) error {
		signal()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "America/Los_Angeles"})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "source snapshot did not finish")
	}
	_, err = store.pg.ExecContext(ctx, `UPDATE usage_events SET output_tokens=output_tokens+10 WHERE session_id='paid-a'`)
	require.NoError(t, err)
	_, err = peer.usageCache.GetDailyUsage(ctx, usagedb.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	unblock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "older snapshot did not finish")
	}
	require.NoError(t, cached.QueryRowContext(ctx, `SELECT value FROM usage_cache_metadata WHERE key='reset_epoch'`).Scan(&after))
	require.Equal(t, before, after)
}

func TestPGUsageCacheDefersAccountChange(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	attachUsageCacheProbe(t, store, t.TempDir())
	var output bytes.Buffer
	store.usageCache.SetLogger(log.New(&output, "", 0))
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	requireCachedUsageMatchesDirect(t, store, filter)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	before, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',3,300,'account-two')`)
	require.NoError(t, err)
	_, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
	want, err := (&Store{pg: store.pg}).GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	got, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.NoError(t, store.usageCache.WaitWarm(ctx))
	requireCachedUsageMatchesDirect(t, store, filter)
	cached, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want.Totals.TotalCost, cached.Totals.TotalCost)
	require.Equal(t, int64(300), cached.Totals.TotalCost.Microdollars-before.Totals.TotalCost.Microdollars)
	assert.NotContains(t, output.String(), "postgres usage cache: falling back to direct read")
}

func TestPGUsageCacheKeepsAccountFactsAfterIdentityWrite(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,output_tokens,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',3,300,'account-one')`)
	require.NoError(t, err)
	probe := attachUsageCacheProbe(t, store, t.TempDir())
	t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
	filter := usagedb.UsageFilter{Timezone: "UTC"}
	requireCachedUsageMatchesDirect(t, store, filter)
	require.NoError(t, store.usageCache.LoadReadiness(ctx))
	store.usageCache.DeferWork()
	_, err = store.pg.ExecContext(ctx, `INSERT INTO source_project_identity_observations(source_archive_id,project,machine,observed_at) VALUES('identity-test','project-a','test-machine',now())`)
	require.NoError(t, err)
	accountsRead := false
	probe.beforeAccounts = func(context.Context) error { accountsRead = true; return nil }
	got, err := store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	want, err := (&Store{pg: store.pg}).GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	assert.False(t, accountsRead)
	_, err = store.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET output_tokens=output_tokens WHERE id=1`)
	require.NoError(t, err)
	_, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET charged_microdollars=500 WHERE id=1`)
	require.NoError(t, err)
	_, err = store.usageCache.GetDailyUsage(ctx, filter)
	require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
	got = readWarmedUsage(t, store, filter)
	want, err = (&Store{pg: store.pg}).GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestPGUsageAccountsStreamConversationsAndTrackCommittedChanges(t *testing.T) {
	t.Parallel()
	_, syncer, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	source := &pgUsageCacheSource{Store: store, target: "account-revision-test"}
	_, before, err := source.StreamUsageAccounts(ctx, func(usagedb.UsageSourceAccount) error { return nil })
	require.NoError(t, err)
	tx, err := syncer.pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO cursor_usage_events(id,agent,occurred_at,model,charged_microdollars,dedup_key) VALUES(1,'cursor','2026-01-01','paid-a',100,'one'); SET CONSTRAINTS ALL IMMEDIATE; UPDATE cursor_usage_events SET charged_microdollars=200 WHERE id=1`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	var rows []usagedb.UsageSourceAccount
	collect := func(account usagedb.UsageSourceAccount) error { rows = append(rows, account); return nil }
	_, after, err := source.StreamUsageAccounts(ctx, collect)
	require.NoError(t, err)
	require.Greater(t, after, before)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(200), rows[0].ChargedMicrodollars)
	fingerprint := db.CursorUsageEventDedupKey(db.CursorUsageEvent{OccurredAt: "2026-01-01T00:00:00Z", Model: "paid-a"})
	_, err = syncer.pg.ExecContext(ctx, `INSERT INTO cursor_usage_events(id, agent, occurred_at, model, dedup_key) VALUES(2, 'cursor', '2026-01-01', 'paid-a', $1)`, fingerprint)
	require.NoError(t, err)
	_, legacyRevision, err := source.StreamUsageAccounts(ctx, func(usagedb.UsageSourceAccount) error { return nil })
	require.NoError(t, err)
	_, err = syncer.pg.ExecContext(ctx, `INSERT INTO cursor_usage_conversations(id, occurred_at, model, dedup_key, fingerprint) VALUES(1, '2026-01-01', 'paid-a', $1, $2)`, fingerprint+":conversation-one", fingerprint)
	require.NoError(t, err)
	ids := map[int64]bool{}
	keys := map[string]bool{}
	_, conversationRevision, err := source.StreamUsageAccounts(ctx, func(account usagedb.UsageSourceAccount) error {
		assert.False(t, ids[account.ID])
		ids[account.ID] = true
		keys[account.DedupKey] = true
		return nil
	})
	require.NoError(t, err)
	assert.Greater(t, conversationRevision, legacyRevision)
	assert.Len(t, ids, 2)
	assert.Equal(t, map[string]bool{"one": true, fingerprint + ":conversation-one": true}, keys)
	after = conversationRevision
	_, err = syncer.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET charged_microdollars=charged_microdollars WHERE id=1`)
	require.NoError(t, err)
	_, unchanged, err := source.StreamUsageAccounts(ctx, func(usagedb.UsageSourceAccount) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, after, unchanged)
	_, err = syncer.pg.ExecContext(ctx, `UPDATE cursor_usage_events SET user_email='updated@example.invalid' WHERE id=1`)
	require.NoError(t, err)
	_, unchanged, err = source.StreamUsageAccounts(ctx, func(usagedb.UsageSourceAccount) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, after, unchanged)
	tx, err = syncer.pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM cursor_usage_events WHERE id=1`)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	rows = nil
	_, rolledBack, err := source.StreamUsageAccounts(ctx, collect)
	require.NoError(t, err)
	assert.Equal(t, after, rolledBack)
	require.Len(t, rows, 2)
	_, err = syncer.pg.ExecContext(ctx, `DELETE FROM cursor_usage_events WHERE id=1`)
	require.NoError(t, err)
	_, deleted, err := source.StreamUsageAccounts(ctx, func(usagedb.UsageSourceAccount) error { return nil })
	require.NoError(t, err)
	assert.Greater(t, deleted, after)
}

func TestPGUsageAccountRevisionLeavesNewerJournalUntouched(t *testing.T) {
	t.Parallel()
	// An empty database: this test marks the change journal newer and tests
	// that its installer leaves it alone.
	testPGURL(t)
	_, syncer, _, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := syncer.pg.ExecContext(ctx, `UPDATE sync_metadata SET value='999' WHERE key='usage_change_journal_version';
CREATE OR REPLACE FUNCTION stamp_usage_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$`)
	require.NoError(t, err)
	var before, after string
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT pg_get_functiondef('stamp_usage_change()'::regprocedure)`).Scan(&before))
	ensureUsageChangeJournalPG(ctx, syncer.pg)
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT pg_get_functiondef('stamp_usage_change()'::regprocedure)`).Scan(&after))
	assert.Equal(t, before, after)
}

func TestPGUsageCacheIdentityPermissionUnavailable(t *testing.T) {
	t.Parallel()
	_, syncer, owner, _ := keptUsageFixture(t)
	ctx := t.Context()
	roleURL := newUsageJournalRole(t, syncer, `GRANT SELECT ON ALL TABLES IN SCHEMA `+syncer.schema+` TO ROLE`)
	reader, err := NewStore(ctx, roleURL, syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	var role string
	require.NoError(t, reader.pg.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	tx, err := owner.beginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `REVOKE EXECUTE ON FUNCTION pg_catalog.pg_control_system() FROM PUBLIC`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `SET LOCAL ROLE `+role)
	require.NoError(t, err)
	_, err = (&pgUsageCacheSource{Store: owner}).snapshot(ctx, owner.readView(tx))
	require.ErrorIs(t, err, usagedb.ErrUsageSourceUnavailable)
}

func TestPGUsageCacheRefreshBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		from      string
		count     int
		existing  int
		deferRead bool
	}{
		{"short range", "2026-01-02", 65, 200, true},
		{"one year", "2026-01-01", 80, 240, false},
		{"all history", "", 2048, 6144, false},
		{"small archive", "2025-01-01", 80, 0, true},
		{"many changes", "2025-01-01", 2049, 6150, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, store, _ := keptUsageFixture(t)
			ctx := t.Context()
			probe := attachUsageCacheProbe(t, store, t.TempDir())
			t.Cleanup(func() { require.NoError(t, store.usageCache.Close()) })
			_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at)
SELECT 'existing-' || n,'project','test-machine','codex','2026-01-01'
FROM generate_series(1,$1::int) n`, tc.existing)
			require.NoError(t, err)
			filter := usagedb.UsageFilter{Timezone: "UTC"}
			_, err = store.usageCache.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			require.NoError(t, store.usageCache.LoadReadiness(ctx))
			store.usageCache.DeferWork()
			probe.takeExtracted()
			release := store.usageCache.HoldWarm()
			t.Cleanup(release)
			_, err = store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at)
SELECT 'batch-' || n,'project','test-machine','codex','2026-12-01'
FROM generate_series(1,$1::int) n`, tc.count)
			require.NoError(t, err)
			_, err = store.pg.ExecContext(ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens,occurred_at,dedup_key)
SELECT id,'provider','paid-a',10,'2026-12-01','event' FROM sessions WHERE id LIKE 'batch-%'`)
			require.NoError(t, err)
			if tc.from != "" {
				filter.From, filter.To = tc.from, "2026-12-31"
			}
			got, err := store.usageCache.GetDailyUsage(ctx, filter)
			if tc.deferRead {
				require.ErrorIs(t, err, usagedb.ErrUsageCacheWarming)
				require.Empty(t, probe.takeExtracted())
				return
			}
			require.NoError(t, err)
			require.Len(t, probe.takeExtracted(), tc.count)
			require.Equal(t, 1250+10*tc.count, got.Totals.OutputTokens)
			requireCachedUsageMatchesDirect(t, store, filter)
		})
	}
}

func TestPGUsageCacheRefreshCountsMessagesAndEvents(t *testing.T) {
	t.Parallel()
	_, _, store, _ := keptUsageFixture(t)
	ctx := t.Context()
	_, err := store.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,started_at)
VALUES ('mixed','project','test-machine','codex','2026-12-01')`)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `INSERT INTO messages(session_id,ordinal,role,content)
VALUES ('mixed',0,'assistant','')`)
	require.NoError(t, err)
	_, err = store.pg.ExecContext(ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens,occurred_at,dedup_key)
SELECT 'mixed','provider','paid-a',10,'2026-12-01',n::text FROM generate_series(1,3) n`)
	require.NoError(t, err)
	source := &pgUsageCacheSource{Store: store}
	for limit := 2; limit <= 4; limit++ {
		fits, err := source.UsageRefreshFits(ctx, []string{"mixed"}, limit)
		require.NoError(t, err)
		assert.Equal(t, limit == 4, fits)
	}
}
