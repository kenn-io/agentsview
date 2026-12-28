package analyticsdb

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
)

// BenchmarkRealDBUsagePerf times every query the usage dashboard triggers,
// against a real prod DB. Gated behind REAL_DB so it skips in CI.
//
//	REAL_DB=/path/to/protected/sessions.db \
//	  CGO_ENABLED=1 go test -tags fts5 -run '^$' -bench '^BenchmarkRealDBUsagePerf$' \
//	  -benchtime=1x -v -timeout 1200s ./internal/db/
func BenchmarkRealDBUsagePerf(b *testing.B) {
	path := os.Getenv("REAL_DB")
	if path == "" {
		b.Skip("set REAL_DB to the sessions.db path to run")
	}

	// MakeDSN(path, true) sets mode=ro: this connection cannot write.
	// No Open(), so no migrations / drops touch the archive.
	reader, err := sql.Open(db.SQLiteUsageDriverName, db.MakeDSN(path, true))
	require.NoError(b, err, "open reader")
	reader.SetMaxOpenConns(4) // matches production reader pool
	defer reader.Close()

	d := New(usagedb.New(db.OpenReaderForTest(path, filepath.Join(b.TempDir(), "sessions.db"), reader)))
	defer d.UsageCache.Close()
	ctx := b.Context()
	tz := "America/New_York"

	walActive := fileExists(path + "-wal")
	b.Logf("DB=protected-clone  reader_pool=4  wal_active=%v", walActive)

	allHist := usagedb.UsageFilter{From: "2000-01-01", To: "2035-01-01", Timezone: tz}
	win30 := usagedb.UsageFilter{
		From:     time.Now().AddDate(0, 0, -30).Format("2006-01-02"),
		To:       time.Now().Format("2006-01-02"),
		Timezone: tz,
	}

	// Each DB method the dashboard's load fan-out triggers. Two runs
	// per entry: run 1 is cold (disk), run 2 is warm (OS page cache).
	type probe struct {
		name string
		fn   func() (string, error)
	}
	probes := []probe{
		{"stats", func() (string, error) {
			s, err := d.GetStats(ctx, true, true)
			return fmt.Sprintf("%+v", s), err
		}},
		{"projects (GROUP BY sessions)", func() (string, error) {
			p, err := listingdb.New(d.DB).GetProjects(ctx, false, false)
			return fmt.Sprintf("%d projects", len(p)), err
		}},
		{"agents (GROUP BY sessions)", func() (string, error) {
			a, err := listingdb.New(d.DB).GetAgents(ctx, false, false)
			return fmt.Sprintf("%d agents", len(a)), err
		}},
		{"machines (DISTINCT)", func() (string, error) {
			m, err := d.GetMachines(ctx, false, false)
			return fmt.Sprintf("%d machines", len(m)), err
		}},
		{"sidebar-index (all sessions)", func() (string, error) {
			ix, err := listingdb.New(d.DB).GetSidebarSessionIndex(ctx, db.SessionFilter{})
			return fmt.Sprintf("%d rows", len(ix.Sessions)), err
		}},
		{"usage/summary: GetDailyUsage allHist (breakdowns)", func() (string, error) {
			f := allHist
			f.Breakdowns = true
			r, err := d.GetDailyUsage(ctx, f)
			return fmt.Sprintf("%d days, %s", len(r.Daily), money.FormatUSD(r.Totals.TotalCost, money.DisplayCents)), err
		}},
		{"usage/session-counts diagnostic allHist (not live path)", func() (string, error) {
			c, err := d.GetUsageSessionCounts(ctx, allHist)
			return fmt.Sprintf("%d sessions", c.Total), err
		}},
		{"usage/comparison: GetDailyUsage prior-window", func() (string, error) {
			// prior period for an all-history view: empty window far in past
			f := usagedb.UsageFilter{From: "1900-01-01", To: "1999-12-31", Timezone: tz}
			r, err := d.GetDailyUsage(ctx, f)
			return fmt.Sprintf("%d days", len(r.Daily)), err
		}},
		{"usage/top-sessions: GetTopSessionsByCost allHist", func() (string, error) {
			e, err := d.GetTopSessionsByCost(ctx, allHist, 20)
			return fmt.Sprintf("%d rows", len(e)), err
		}},
		{"usage/summary: GetDailyUsage 30d (breakdowns)", func() (string, error) {
			f := win30
			f.Breakdowns = true
			r, err := d.GetDailyUsage(ctx, f)
			return fmt.Sprintf("%d days, %s", len(r.Daily), money.FormatUSD(r.Totals.TotalCost, money.DisplayCents)), err
		}},
		{"usage/top-sessions: GetTopSessionsByCost 30d", func() (string, error) {
			e, err := d.GetTopSessionsByCost(ctx, win30, 20)
			return fmt.Sprintf("%d rows", len(e)), err
		}},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.Logf("%-52s  %10s  %10s  %s", "QUERY (isolated)", "cold", "warm", "result")
		for _, p := range probes {
			var cold, warm time.Duration
			var info string
			for run := range 2 {
				start := time.Now()
				res, err := p.fn()
				dur := time.Since(start)
				require.NoErrorf(b, err, "%s", p.name)
				if run == 0 {
					cold, info = dur, res
				} else {
					warm = dur
				}
			}
			b.Logf("%-52s  %10s  %10s  %s",
				p.name, coretest.Round(cold), coretest.Round(warm), info)
		}

		// Concurrent pattern 1: usage.fetchAll() = summary + comparison +
		// top-sessions firing at once (3 live dashboard endpoints, 4-conn pool).
		b.Logf("")
		timeConcurrent(b, "CONCURRENT fetchAll (summary+comparison+top, allHist)", []func() error{
			func() error { f := allHist; f.Breakdowns = true; _, e := d.GetDailyUsage(ctx, f); return e },
			func() error {
				f := usagedb.UsageFilter{From: "1900-01-01", To: "1999-12-31", Timezone: tz}
				_, e := d.GetDailyUsage(ctx, f)
				return e
			},
			func() error { _, e := d.GetTopSessionsByCost(ctx, allHist, 20); return e },
		})

		// Concurrent pattern 2: the full page-open fan-out (everything the
		// browser fires when you click the Usage tab), through one pool.
		timeConcurrent(b, "CONCURRENT full page-open fan-out (8 endpoints, allHist)", []func() error{
			func() error { _, e := d.GetStats(ctx, true, true); return e },
			func() error { _, e := listingdb.New(d.DB).GetProjects(ctx, false, false); return e },
			func() error { _, e := listingdb.New(d.DB).GetAgents(ctx, false, false); return e },
			func() error { _, e := d.GetMachines(ctx, false, false); return e },
			func() error { _, e := listingdb.New(d.DB).GetSidebarSessionIndex(ctx, db.SessionFilter{}); return e },
			func() error { f := allHist; f.Breakdowns = true; _, e := d.GetDailyUsage(ctx, f); return e },
			func() error {
				f := usagedb.UsageFilter{From: "1900-01-01", To: "1999-12-31", Timezone: tz}
				_, e := d.GetDailyUsage(ctx, f)
				return e
			},
			func() error { _, e := d.GetTopSessionsByCost(ctx, allHist, 20); return e },
		})
	}
}

func timeConcurrent(tb testing.TB, label string, fns []func() error) {
	tb.Helper()
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, len(fns))
	for i, fn := range fns {
		wg.Add(1)
		go func(i int, fn func() error) {
			defer wg.Done()
			errs[i] = fn()
		}(i, fn)
	}
	wg.Wait()
	for _, e := range errs {
		require.NoErrorf(tb, e, "%s", label)
	}
	tb.Logf("%-52s  wall=%s", label, coretest.Round(time.Since(start)))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
