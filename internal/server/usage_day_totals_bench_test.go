//go:build fts5

package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/db/usagedb/testdata/usagefixture"
	"go.kenn.io/agentsview/internal/service"
)

var usageDayTotalsPageWindows = []struct {
	name string
	from string
}{
	{"7-days", "2026-08-04"},
	{"30-days", "2026-07-12"},
	{"90-days", "2026-05-13"},
	{"all-history", "2026-05-01"},
}

// The browser starts these three requests together. Pairwise owns its ranking
// and default side reads; Comparison owns the prior-period range.
func readUsageDayTotalsPage(ctx context.Context, s *Server, from string) ([3][]byte, error) {
	input := UsageFilterInput{From: from, To: "2026-08-10", Timezone: "UTC", IncludeOneShot: true, Breakdowns: true, SessionCounts: true}
	var results [3][]byte
	var errs [3]error
	var wg sync.WaitGroup
	wg.Go(func() {
		out, err := s.humaUsageSummary(ctx, &usagePartialSummaryInput{UsageFilterInput: input})
		if err != nil {
			errs[0] = err
			return
		}
		results[0], errs[0] = json.Marshal(out.Body)
	})
	wg.Go(func() {
		out, err := s.humaUsagePairwiseComparison(ctx, &usagePairwiseComparisonInput{UsageFilterInput: input})
		if err != nil {
			errs[1] = err
			return
		}
		results[1], errs[1] = json.Marshal(out.Body)
	})
	wg.Go(func() {
		out, err := s.humaUsageComparison(ctx, &usageComparisonInput{UsageFilterInput: input, CurrentMicrodollars: 0})
		if err != nil {
			errs[2] = err
			return
		}
		results[2], errs[2] = json.Marshal(out.Body)
	})
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return results, err
		}
	}
	return results, nil
}

// Page reads measure timing; filter parity belongs to the database tests.
func checkUsageDayTotalsPage(tb testing.TB, name string, got [3][]byte) {
	tb.Helper()
	for i := range got {
		file := fmt.Sprintf("%s-%d.json", name, i)
		if dir := os.Getenv("AGENTSVIEW_USAGE_BASE_RESULTS_DIR"); dir != "" {
			base, err := os.ReadFile(filepath.Join(dir, file))
			require.NoError(tb, err)
			require.Equal(tb, string(base), string(got[i]), "base/head %s", file)
		}
		if dir := os.Getenv("AGENTSVIEW_USAGE_RESULTS_DIR"); dir != "" {
			require.NoError(tb, os.WriteFile(filepath.Join(dir, file), got[i], 0o600))
		}
		tb.Logf("%s response-%d sha256=%x", name, i, sha256.Sum256(got[i]))
	}
}

func BenchmarkUsageDayTotalsPage(b *testing.B) {
	count := 300
	if raw := os.Getenv("AGENTSVIEW_BENCH_SESSIONS"); raw != "" {
		var err error
		count, err = strconv.Atoi(raw)
		require.NoError(b, err)
		require.Positive(b, count)
	}
	database, err := archivedb.Wrap(usagefixture.Open(b), nil)
	require.NoError(b, err)
	usagefixture.SeedPage(b, database.Usage, count)
	s := &Server{db: database, sessions: service.NewReadOnlyBackend(database)}
	for _, window := range usageDayTotalsPageWindows {
		name := window.name
		b.Run(name, func(b *testing.B) {
			_, err := readUsageDayTotalsPage(b.Context(), s, window.from)
			require.NoError(b, err)
			runtime.GC()
			b.ResetTimer()
			for range b.N {
				got, err := readUsageDayTotalsPage(b.Context(), s, window.from)
				b.StopTimer()
				require.NoError(b, err)
				checkUsageDayTotalsPage(b, name, got)
				b.StartTimer()
			}
		})
	}
	ordinal := 3
	b.Run("first-totals-read-after-append", func(b *testing.B) {
		b.StopTimer()
		filter := usagedb.UsageFilter{From: "2026-08-04", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
		before, err := database.GetDailyUsage(b.Context(), filter)
		require.NoError(b, err)
		b.ResetTimer()
		for i := range b.N {
			require.NoError(b, database.InsertMessages(b.Context(), []db.Message{{SessionID: "journal-00000", Ordinal: ordinal, Role: "assistant", Timestamp: "2026-08-04T12:03:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":9}`)}}))
			ordinal++
			b.StartTimer()
			got, err := database.GetDailyUsage(b.Context(), filter)
			b.StopTimer()
			require.NoError(b, err)
			require.Equal(b, before.Totals.InputTokens+9*(i+1), got.Totals.InputTokens)
		}
	})
}

func BenchmarkUsageDayTotalsPageBudget(b *testing.B) {
	database, err := archivedb.Wrap(usagefixture.Open(b), nil)
	require.NoError(b, err)
	usagefixture.SeedPage(b, database.Usage, 30000)
	s := &Server{db: database, sessions: service.NewReadOnlyBackend(database)}
	for _, window := range usageDayTotalsPageWindows {
		name := window.name
		b.Run(name, func(b *testing.B) {
			_, err := readUsageDayTotalsPage(b.Context(), s, window.from)
			require.NoError(b, err)
			runtime.GC()
			b.ResetTimer()
			for range b.N {
				got, err := readUsageDayTotalsPage(b.Context(), s, window.from)
				b.StopTimer()
				require.NoError(b, err)
				checkUsageDayTotalsPage(b, name, got)
				b.StartTimer()
			}
		})
	}
}

func BenchmarkUsageTopSessionsBudget(b *testing.B) {
	database, err := archivedb.Wrap(usagefixture.Open(b), nil)
	require.NoError(b, err)
	usagefixture.SeedPage(b, database.Usage, 30000)
	conn, err := sql.Open("sqlite3", database.Path())
	require.NoError(b, err)
	_, err = conn.ExecContext(b.Context(), `UPDATE sessions SET group_key='cron:'||agent||':'||substr(id,9,2), session_name='Daily report · run' WHERE id LIKE 'journal-%' AND CAST(substr(id,9) AS INTEGER)%3=0`)
	require.NoError(b, err)
	require.NoError(b, conn.Close())
	require.NoError(b, database.StartUsageCacheBackfill(b.Context()))
	require.NoError(b, database.WaitUsageCacheBackfill(b.Context()))
	database.StopUsageCacheBackfill()
	s := &Server{db: database, sessions: service.NewReadOnlyBackend(database)}
	for _, tc := range []struct {
		name, sort, project, group string
		limit                      int
	}{
		{"top-cost", "cost", "", "", 20},
		{"top-tokens", "tokens", "", "", 20},
		{"zoom", "cost", "project-0", "group", 100},
	} {
		b.Run(tc.name, func(b *testing.B) {
			input := usageTopSessionsInput{From: "2026-08-04", To: "2026-08-10", Timezone: "UTC", IncludeOneShot: true, Project: tc.project, Limit: tc.limit, Sort: tc.sort, GroupBy: tc.group}
			_, err := s.humaUsageTopSessions(b.Context(), &input)
			require.NoError(b, err)
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			var raw []byte
			for range b.N {
				out, err := s.humaUsageTopSessions(b.Context(), &input)
				b.StopTimer()
				require.NoError(b, err)
				payload, err := json.Marshal(out.Body)
				require.NoError(b, err)
				raw = payload
				b.StartTimer()
			}
			b.StopTimer()
			file := tc.name + ".json"
			if dir := os.Getenv("AGENTSVIEW_USAGE_BASE_RESULTS_DIR"); dir != "" {
				base, err := os.ReadFile(filepath.Join(dir, file))
				require.NoError(b, err)
				require.Equal(b, string(base), string(raw), "base/head %s", file)
			}
			if dir := os.Getenv("AGENTSVIEW_USAGE_RESULTS_DIR"); dir != "" {
				require.NoError(b, os.WriteFile(filepath.Join(dir, file), raw, 0o600))
			}
			b.Logf("%s sha256=%x", tc.name, sha256.Sum256(raw))
		})
	}
}

func BenchmarkUsageHourly(b *testing.B) {
	count := 300
	if raw := os.Getenv("AGENTSVIEW_BENCH_SESSIONS"); raw != "" {
		var err error
		count, err = strconv.Atoi(raw)
		require.NoError(b, err)
		require.Positive(b, count)
	}
	database, err := archivedb.Wrap(usagefixture.Open(b), nil)
	require.NoError(b, err)
	usagefixture.SeedPage(b, database.Usage, count)
	s := &Server{db: database, sessions: service.NewReadOnlyBackend(database)}
	for _, tc := range []struct {
		name     string
		from, to string
	}{
		{"1-day", "2026-08-04", "2026-08-04"},
		{"7-days", "2026-08-04", "2026-08-10"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			input := UsageHourlyInput{From: tc.from, To: tc.to, Timezone: "UTC", IncludeOneShot: true, IncludeAutomated: true}
			out, err := s.humaUsageHourly(b.Context(), &input)
			require.NoError(b, err)
			require.Positive(b, out.Body.Totals.InputTokens)
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				out, err := s.humaUsageHourly(b.Context(), &input)
				b.StopTimer()
				require.NoError(b, err)
				require.NotNil(b, out)
				b.StartTimer()
			}
		})
	}
}

func TestUsagePageWhileBulkBusy(t *testing.T) {
	d, err := archivedb.Wrap(usagefixture.Open(t), nil)
	require.NoError(t, err)
	usagefixture.SeedPage(t, d.Usage, 10)
	s := &Server{db: d, sessions: service.NewReadOnlyBackend(d)}
	_, err = d.WriteSessionBatch([]db.SessionBatchWrite{{
		Session:   db.Session{ID: "plan", Project: "project", Agent: "codex-cloud", StartedAt: new("2026-08-10T09:00:00Z"), UserMessageCount: 2},
		PlanUsage: coretest.RootPlanUsage(), ReplaceMessages: true, DataVersion: 1,
	}})
	require.NoError(t, err)
	var got [3][]byte
	t.Run("busy", func(t *testing.T) {
		for range db.BulkReadSlots {
			release, err := d.AcquireBulkRead(t.Context())
			require.NoError(t, err)
			defer release()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		got, err = readUsageDayTotalsPage(ctx, s, "2026-08-04")
		require.NoError(t, err)
	})
	want, err := readUsageDayTotalsPage(t.Context(), s, "2026-08-04")
	require.NoError(t, err)
	for i := range want {
		require.JSONEq(t, string(want[i]), string(got[i]))
	}
}
