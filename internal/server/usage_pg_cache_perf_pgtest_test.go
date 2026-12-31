//go:build fts5 && pgtest

package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/storage"
)

// BenchmarkUsagePGCachePerf compares Usage page loads served by the persistent
// PostgreSQL usage cache against direct PostgreSQL reads. Set TEST_PG_URL to
// run (use -benchtime=1x -v because each iteration runs the full multi-scenario
// suite and logs direct-vs-cached timings); AGENTSVIEW_BENCH_SESSIONS,
// AGENTSVIEW_BENCH_MESSAGES, AGENTSVIEW_BENCH_ACCOUNTS and
// AGENTSVIEW_BENCH_REPEATS size the fixture.
func BenchmarkUsagePGCachePerf(b *testing.B) {
	pgURL := os.Getenv("TEST_PG_URL")
	if pgURL == "" {
		b.Skip("set TEST_PG_URL to measure the PostgreSQL usage cache")
	}
	sessions := perfEnvInt(b, "AGENTSVIEW_BENCH_SESSIONS", 3000)
	messages := perfEnvInt(b, "AGENTSVIEW_BENCH_MESSAGES", 20)
	accounts := perfEnvInt(b, "AGENTSVIEW_BENCH_ACCOUNTS", 100_000)
	repeats := perfEnvInt(b, "AGENTSVIEW_BENCH_REPEATS", 3)
	only := os.Getenv("AGENTSVIEW_USAGE_PG_PERF_ONLY")

	if only == "" || only == "sessions" {
		b.Run("sessions", func(b *testing.B) {
			fixture := newUsagePerfFixture(b, pgURL, sessions, messages, accounts)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				fixture.measureSessions(b, repeats)
			}
		})
	}
	if only == "" || only == "accounts" {
		b.Run("accounts", func(b *testing.B) {
			fixture := newUsagePerfFixture(b, pgURL, 3, messages, accounts)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				fixture.measureAccounts(b, repeats)
			}
		})
	}
}

func perfEnvInt(tb testing.TB, name string, fallback int) int {
	tb.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	require.NoError(tb, err)
	require.Positive(tb, value)
	return value
}

type usagePerfFixture struct {
	pgURL, schema string
	local         *archivedb.DB
	syncer        *postgres.Sync
	sessions      int
	nextAccount   int
	priceStep     int
	pushStep      int
}

func newUsagePerfFixture(tb testing.TB, pgURL string, sessions, messages, accounts int) *usagePerfFixture {
	tb.Helper()
	ctx := tb.Context()
	suffix := make([]byte, 6)
	_, err := rand.Read(suffix)
	require.NoError(tb, err)
	schema := "agentsview_usage_perf_" + hex.EncodeToString(suffix)
	local, err := archivedb.Wrap(db.Open(ctx, filepath.Join(tb.TempDir(), "perf.db")))
	require.NoError(tb, err)
	syncer, err := postgres.New(ctx, pgURL, schema, local, "perf-machine", true, storage.PusherOptions{})
	require.NoError(tb, err)
	tb.Cleanup(func() {
		_ = syncer.Close()
		_ = local.Close()
		admin, err := sql.Open("pgx", pgURL)
		if err == nil {
			_, _ = admin.ExecContext(context.WithoutCancel(ctx), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
			_ = admin.Close()
		}
	})
	require.NoError(tb, syncer.EnsureSchema(ctx))
	f := &usagePerfFixture{pgURL: pgURL, schema: schema, local: local, syncer: syncer, sessions: sessions}
	started := time.Now()
	f.seed(tb, messages, accounts)
	tb.Logf("seeded sessions=%d messages/session=%d accounts=%d in %s", sessions, messages, accounts, time.Since(started).Round(time.Millisecond))
	return f
}

var usagePerfModels = []string{"perf-cheap", "perf-premium", "perf-reported", "perf-unpriced"}

// Sessions spread evenly from 2026-05-01 through 2026-08-10, so the page
// windows cover roughly 7%, 30% and all of them.
func usagePerfDay(i, count int) time.Time {
	start := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	span := 101
	return start.AddDate(0, 0, (i*span)/max(count, 1))
}

func (f *usagePerfFixture) seed(tb testing.TB, messages, accounts int) {
	tb.Helper()
	ctx := tb.Context()
	require.NoError(tb, f.local.UpsertModelPricing([]db.ModelPricing{
		{ModelPattern: "perf-cheap", InputPerMTok: money.Money{Microdollars: 500_000}, OutputPerMTok: money.Money{Microdollars: 1_000_000}},
		{ModelPattern: "perf-premium", InputPerMTok: money.Money{Microdollars: 2_000_000}, OutputPerMTok: money.Money{Microdollars: 3_000_000}},
	}))
	batch := make([]db.Message, 0, 4096)
	flush := func() {
		if len(batch) > 0 {
			require.NoError(tb, f.local.InsertMessages(ctx, batch))
			batch = batch[:0]
		}
	}
	for i := range f.sessions {
		id := "perf-" + strconv.Itoa(i)
		day := usagePerfDay(i, f.sessions)
		started := day.Format(time.RFC3339)
		require.NoError(tb, f.local.UpsertSession(ctx, db.Session{
			ID: id, Project: "project-" + strconv.Itoa(i%12), Machine: "perf-machine",
			Agent: []string{"claude", "codex", "cursor"}[i%3], StartedAt: &started,
			MessageCount: messages, UserMessageCount: 2,
		}))
		for ordinal := range messages {
			batch = append(batch, db.Message{
				SessionID: id, Ordinal: ordinal, Role: "assistant",
				Timestamp: day.Add(time.Duration(ordinal) * time.Minute).Format(time.RFC3339),
				Model:     usagePerfModels[(i+ordinal)%len(usagePerfModels)],
				TokenUsage: json.RawMessage(fmt.Sprintf(
					`{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":300,"cache_read_input_tokens":2400}`,
					1200+i%17+ordinal, 480+i%13+ordinal%11)),
				ClaudeMessageID: fmt.Sprintf("perf-msg-%d-%d", i, ordinal),
				ClaudeRequestID: fmt.Sprintf("perf-req-%d-%d", i, ordinal),
			})
			if len(batch) == cap(batch) {
				flush()
			}
		}
	}
	flush()
	f.addAccounts(tb, accounts)
	f.push(tb)
}

// Account rows carry unique billing identities, the common case for an
// imported Cursor team export.
func (f *usagePerfFixture) addAccounts(tb testing.TB, count int) {
	tb.Helper()
	events := make([]db.CursorUsageEvent, 0, min(count, 5000))
	for range count {
		i := f.nextAccount
		f.nextAccount++
		day := usagePerfDay(i%101, 101).Add(time.Duration(i%1440) * time.Minute)
		events = append(events, db.CursorUsageEvent{
			OccurredAt: day.Format(time.RFC3339), Model: usagePerfModels[i%2],
			Kind: "Included", InputTokens: 900 + i%31, OutputTokens: 300 + i%19,
			CacheReadTokens: 1000, Charged: money.Money{Microdollars: int64(1000 + i%97)},
			IsHeadless: i%9 == 0, DedupKey: "perf-account-" + strconv.Itoa(i),
		})
		if len(events) == cap(events) {
			require.NoError(tb, f.local.InsertCursorUsageEvents(tb.Context(), events))
			events = events[:0]
		}
	}
	require.NoError(tb, f.local.InsertCursorUsageEvents(tb.Context(), events))
}

func (f *usagePerfFixture) push(tb testing.TB) {
	tb.Helper()
	result, err := f.syncer.Push(tb.Context(), false, nil)
	require.NoError(tb, err)
	require.Empty(tb, result.Errors)
}

// smallPush rewrites the newest three sessions' final message.
func (f *usagePerfFixture) smallPush(tb testing.TB) {
	tb.Helper()
	f.pushStep++
	step := f.pushStep
	var batch []db.Message
	for i := f.sessions - 3; i < f.sessions; i++ {
		id := "perf-" + strconv.Itoa(max(i, 0))
		day := usagePerfDay(max(i, 0), f.sessions)
		batch = append(batch, db.Message{
			SessionID: id, Ordinal: 1000 + step, Role: "assistant",
			Timestamp: day.Add(23 * time.Hour).Format(time.RFC3339), Model: "perf-cheap",
			TokenUsage: json.RawMessage(`{"input_tokens":77,"output_tokens":11}`),
		})
	}
	require.NoError(tb, f.local.InsertMessages(tb.Context(), batch))
	f.push(tb)
}

func (f *usagePerfFixture) pricePush(tb testing.TB) {
	tb.Helper()
	f.priceStep++
	require.NoError(tb, f.local.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "perf-premium", InputPerMTok: money.Money{Microdollars: 2_000_000 + int64(f.priceStep)},
		OutputPerMTok: money.Money{Microdollars: 3_000_000},
	}}))
	f.push(tb)
}

func (f *usagePerfFixture) accountPush(tb testing.TB) {
	tb.Helper()
	f.addAccounts(tb, 10)
	f.push(tb)
}

func (f *usagePerfFixture) directServer(tb testing.TB) (*Server, func()) {
	tb.Helper()
	store, err := postgres.NewStore(tb.Context(), f.pgURL, f.schema, true)
	require.NoError(tb, err)
	return &Server{db: store, sessions: service.NewReadOnlyBackend(store)}, func() { require.NoError(tb, store.Close()) }
}

func (f *usagePerfFixture) cachedServer(tb testing.TB, dir string) (*Server, func()) {
	tb.Helper()
	store, err := postgres.NewStore(tb.Context(), f.pgURL, f.schema, true)
	require.NoError(tb, err)
	require.NoError(tb, store.ConfigureUsageCache(tb.Context(), dir, f.pgURL, f.schema))
	require.NoError(tb, store.WarmUsageCache(tb.Context()))
	return &Server{db: store, sessions: service.NewReadOnlyBackend(store)}, func() { require.NoError(tb, store.Close()) }
}

// waitWarm waits for the background preparation that earlier reads queued
// and reports its duration and peak heap.
func waitWarm(tb testing.TB, s *Server) usagePerfSample {
	tb.Helper()
	store, ok := s.db.(*postgres.Store)
	require.True(tb, ok)
	heap := startHeapPeak()
	started := time.Now()
	require.NoError(tb, store.WaitUsageCacheWarm(tb.Context()))
	elapsed := time.Since(started)
	return usagePerfSample{elapsed: elapsed, heap: heap.finish()}
}

func logUsageWarm(tb testing.TB, scenario, window string, warm usagePerfSample) {
	tb.Helper()
	// Compare PostgreSQL and SQLite process peaks in the page benchmark;
	// this in-process heap sample is diagnostic only.
	tb.Logf("%-26s %-12s background warm=%8s heap=%6.1fMiB", scenario, window,
		warm.elapsed.Round(time.Millisecond), float64(warm.heap)/(1<<20))
}

// heapPeak samples the live heap until stopped and reports the highest value.
type heapPeak struct {
	stop chan struct{}
	done chan struct{}
	peak atomic.Uint64
}

func startHeapPeak() *heapPeak {
	runtime.GC()
	h := &heapPeak{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		var stats runtime.MemStats
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			runtime.ReadMemStats(&stats)
			if stats.HeapAlloc > h.peak.Load() {
				h.peak.Store(stats.HeapAlloc)
			}
			select {
			case <-h.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return h
}

func (h *heapPeak) finish() uint64 {
	close(h.stop)
	<-h.done
	return h.peak.Load()
}

type usagePerfSample struct {
	elapsed time.Duration
	heap    uint64
}

func measurePage(tb testing.TB, s *Server, from string, concurrent int) (usagePerfSample, [3][]byte) {
	tb.Helper()
	heap := startHeapPeak()
	started := time.Now()
	var wg sync.WaitGroup
	results := make([][3][]byte, concurrent)
	errs := make([]error, concurrent)
	for i := range concurrent {
		wg.Go(func() { results[i], errs[i] = readUsageDayTotalsPage(tb.Context(), s, from) })
	}
	wg.Wait()
	elapsed := time.Since(started)
	peak := heap.finish()
	for _, err := range errs {
		require.NoError(tb, err)
	}
	for _, result := range results[1:] {
		requireSamePage(tb, "concurrent page", results[0], result)
	}
	return usagePerfSample{elapsed: elapsed, heap: peak}, results[0]
}

func medianSample(samples []usagePerfSample) usagePerfSample {
	slices.SortFunc(samples, func(a, b usagePerfSample) int { return int(a.elapsed - b.elapsed) })
	heap := uint64(0)
	for _, s := range samples {
		heap = max(heap, s.heap)
	}
	return usagePerfSample{elapsed: samples[len(samples)/2].elapsed, heap: heap}
}

func logUsagePerf(tb testing.TB, scenario, window string, direct, cached usagePerfSample) {
	tb.Helper()
	ratio := float64(direct.elapsed) / float64(max(cached.elapsed, time.Microsecond))
	verdict := "ok"
	if cached.elapsed > direct.elapsed+direct.elapsed/10 {
		verdict = "SLOWER"
	}
	tb.Logf("%-26s %-12s direct=%8s cached=%8s speedup=%5.2fx heap direct=%6.1fMiB cached=%6.1fMiB %s",
		scenario, window, direct.elapsed.Round(time.Millisecond), cached.elapsed.Round(time.Millisecond), ratio,
		float64(direct.heap)/(1<<20), float64(cached.heap)/(1<<20), verdict)
}

// directSample measures a fresh direct store, the cost every restart, push or
// price change pays on main.
func (f *usagePerfFixture) directSample(tb testing.TB, from string, concurrent int) (usagePerfSample, [3][]byte) {
	tb.Helper()
	s, closeStore := f.directServer(tb)
	defer closeStore()
	return measurePage(tb, s, from, concurrent)
}

func requireSamePage(tb testing.TB, scenario string, want, got [3][]byte) {
	tb.Helper()
	for i := range want {
		require.JSONEq(tb, string(want[i]), string(got[i]), "%s response %d", scenario, i)
	}
}

func (f *usagePerfFixture) measureSessions(tb testing.TB, repeats int) {
	for _, window := range []struct{ name, from string }{
		{"all-history", "2026-05-01"}, {"30-days", "2026-07-12"}, {"7-days", "2026-08-04"},
	} {
		if only := os.Getenv("AGENTSVIEW_USAGE_PG_PERF_WINDOW"); only != "" && only != window.name {
			continue
		}
		var cold, restart, repeat, push, price, account, directs []usagePerfSample
		var coldWarm, pushWarm, priceWarm, accountWarm []usagePerfSample
		for range repeats {
			d, want := f.directSample(tb, window.from, 1)
			directs = append(directs, d)

			dir := tb.TempDir()
			s, closeStore := f.cachedServer(tb, dir)
			sample, got := measurePage(tb, s, window.from, 1)
			cold = append(cold, sample)
			requireSamePage(tb, "cold", want, got)
			coldWarm = append(coldWarm, waitWarm(tb, s))
			sample, got = measurePage(tb, s, window.from, 1)
			repeat = append(repeat, sample)
			requireSamePage(tb, "repeat", want, got)
			closeStore()

			s, closeStore = f.cachedServer(tb, dir)
			waitWarm(tb, s)
			sample, got = measurePage(tb, s, window.from, 1)
			restart = append(restart, sample)
			requireSamePage(tb, "restart", want, got)
			waitWarm(tb, s)

			f.smallPush(tb)
			sample, got = measurePage(tb, s, window.from, 1)
			push = append(push, sample)
			_, want = f.directSample(tb, window.from, 1)
			requireSamePage(tb, "push", want, got)
			pushWarm = append(pushWarm, waitWarm(tb, s))

			f.pricePush(tb)
			sample, got = measurePage(tb, s, window.from, 1)
			price = append(price, sample)
			_, want = f.directSample(tb, window.from, 1)
			requireSamePage(tb, "price", want, got)
			priceWarm = append(priceWarm, waitWarm(tb, s))

			f.accountPush(tb)
			sample, got = measurePage(tb, s, window.from, 1)
			account = append(account, sample)
			_, want = f.directSample(tb, window.from, 1)
			requireSamePage(tb, "account", want, got)
			accountWarm = append(accountWarm, waitWarm(tb, s))
			sample, got = measurePage(tb, s, window.from, 1)
			requireSamePage(tb, "account warmed", want, got)
			closeStore()
		}
		direct := medianSample(directs)
		logUsagePerf(tb, "empty cache", window.name, direct, medianSample(cold))
		logUsageWarm(tb, "empty cache", window.name, medianSample(coldWarm))
		logUsagePerf(tb, "after restart", window.name, direct, medianSample(restart))
		logUsagePerf(tb, "repeat visit", window.name, direct, medianSample(repeat))
		logUsagePerf(tb, "after small push", window.name, direct, medianSample(push))
		logUsageWarm(tb, "after small push", window.name, medianSample(pushWarm))
		logUsagePerf(tb, "after price change", window.name, direct, medianSample(price))
		logUsageWarm(tb, "after price change", window.name, medianSample(priceWarm))
		logUsagePerf(tb, "after account push", window.name, direct, medianSample(account))
		logUsageWarm(tb, "after account push", window.name, medianSample(accountWarm))
	}
}

// measureAccounts reproduces the account-heavy archive: few sessions, many
// account rows, four concurrent page loads after each kind of push.
func (f *usagePerfFixture) measureAccounts(tb testing.TB, repeats int) {
	const concurrent = 4
	from := "2026-05-01"
	dir := tb.TempDir()
	s, closeStore := f.cachedServer(tb, dir)
	defer closeStore()
	_, _ = measurePage(tb, s, from, 1)
	waitWarm(tb, s)
	for _, push := range []struct {
		name string
		run  func(testing.TB)
	}{
		{"after price change", f.pricePush},
		{"after account push", f.accountPush},
		{"after small push", f.smallPush},
	} {
		var directs, cached, warmed, warms []usagePerfSample
		for range repeats {
			push.run(tb)
			sample, got := measurePage(tb, s, from, concurrent)
			cached = append(cached, sample)
			d, want := f.directSample(tb, from, concurrent)
			directs = append(directs, d)
			requireSamePage(tb, push.name, want, got)
			warms = append(warms, waitWarm(tb, s))
			sample, got = measurePage(tb, s, from, concurrent)
			warmed = append(warmed, sample)
			requireSamePage(tb, push.name+" warmed", want, got)
		}
		logUsagePerf(tb, "accounts "+push.name, "all-history", medianSample(directs), medianSample(cached))
		logUsageWarm(tb, "accounts "+push.name, "all-history", medianSample(warms))
		logUsagePerf(tb, "accounts warmed "+push.name, "all-history", medianSample(directs), medianSample(warmed))
	}
}
