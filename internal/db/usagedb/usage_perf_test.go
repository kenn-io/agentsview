package usagedb

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// BenchmarkRealDBUsagePayload measures the JSON payload the dashboard must
// serialize, transfer, parse, and render — the cost query timing hides.
//
//	REAL_DB=/path/to/protected/sessions.db \
//	  CGO_ENABLED=1 go test -tags fts5 -run '^$' -bench '^BenchmarkRealDBUsagePayload$' \
//	  -benchtime=1x -v -timeout 600s ./internal/db/
func BenchmarkRealDBUsagePayload(b *testing.B) {
	path := os.Getenv("REAL_DB")
	if path == "" {
		b.Skip("set REAL_DB to the sessions.db path to run")
	}
	reader, err := sql.Open(db.SQLiteUsageDriverName, db.MakeDSN(path, true))
	require.NoError(b, err, "open reader")
	reader.SetMaxOpenConns(4)
	defer reader.Close()
	d := New(db.OpenReaderForTest(path, filepath.Join(b.TempDir(), "sessions.db"), reader))
	defer d.UsageCache.Close()
	ctx := b.Context()
	tz := "America/New_York"

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f := UsageFilter{From: "2000-01-01", To: "2035-01-01", Timezone: tz, Breakdowns: true}
		r, err := d.GetDailyUsage(ctx, f)
		require.NoError(b, err, "GetDailyUsage")
		var proj, agent, model int
		for _, day := range r.Daily {
			proj += len(day.ProjectBreakdowns)
			agent += len(day.AgentBreakdowns)
			model += len(day.ModelBreakdowns)
		}
		start := time.Now()
		blob, err := json.Marshal(r.Daily)
		require.NoError(b, err)
		b.Logf("summary .Daily: %d days, breakdown entries: %d project + %d agent + %d model",
			len(r.Daily), proj, agent, model)
		b.Logf("summary .Daily JSON: %.2f MB, marshal=%s",
			float64(len(blob))/1e6, coretest.Round(time.Since(start)))

		ix, err := listingdb.New(d.DB).GetSidebarSessionIndex(ctx, db.SessionFilter{})
		require.NoError(b, err, "sidebar")
		start = time.Now()
		sb, err := json.Marshal(ix)
		require.NoError(b, err)
		b.Logf("sidebar-index: %d rows, JSON %.2f MB, marshal=%s",
			len(ix.Sessions), float64(len(sb))/1e6, coretest.Round(time.Since(start)))
		if out := os.Getenv("DUMP_SIDEBAR"); out != "" {
			require.NoError(b, dumpSidebarJSON(out, path, sb), "dump sidebar")
			b.Logf("wrote sidebar JSON to %s", out)
		}
	}
}

// BenchmarkRealDBUsageRollupOracle compares the rollup path with the legacy
// wide-row implementation on a protected archive clone. It never opens the
// archive for writing, and its cache generation always lives in the temporary
// directory.
//
//	REAL_DB=/path/to/protected/sessions.db \
//	  CGO_ENABLED=1 go test -tags fts5 -run '^$' -bench '^BenchmarkRealDBUsageRollupOracle$' \
//	  -benchtime=1x -v -timeout 1200s ./internal/db/
func BenchmarkRealDBUsageRollupOracle(b *testing.B) {
	path := os.Getenv("REAL_DB")
	if path == "" {
		b.Skip("set REAL_DB to a protected sessions.db clone")
	}
	reader, err := sql.Open(db.SQLiteUsageDriverName, db.MakeDSN(path, true))
	require.NoError(b, err, "open protected reader")
	reader.SetMaxOpenConns(4)
	b.Cleanup(func() { require.NoError(b, reader.Close()) })

	database := New(db.OpenReaderForTest(path, filepath.Join(b.TempDir(), "sessions.db"), reader))
	b.Cleanup(func() { require.NoError(b, database.UsageCache.Close()) })

	now := time.Now()
	filters := []struct {
		name   string
		filter UsageFilter
	}{
		{
			"7d", UsageFilter{
				From: now.AddDate(0, 0, -6).Format("2006-01-02"),
				To:   now.Format("2006-01-02"), Timezone: "America/New_York",
				Breakdowns: true,
			},
		},
		{
			"30d", UsageFilter{
				From: now.AddDate(0, 0, -29).Format("2006-01-02"),
				To:   now.Format("2006-01-02"), Timezone: "America/New_York",
				Breakdowns: true,
			},
		},
		{"all", UsageFilter{Timezone: "America/New_York", Breakdowns: true}},
	}
	ctx := b.Context()
	for _, tc := range filters {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				discoveryStart := time.Now()
				snapshot, captureErr := database.CaptureUsageQuery(
					ctx, tc.filter, UsageQueryKindToken)
				require.NoError(b, captureErr, "candidate discovery")
				discoveryElapsed := time.Since(discoveryStart)

				legacyStart := time.Now()
				legacy, legacyErr := database.GetDailyUsageLegacy(ctx, tc.filter)
				require.NoError(b, legacyErr, "legacy usage")
				legacyElapsed := time.Since(legacyStart)

				cache, cacheErr := database.UsageCache.Generation(
					ctx, snapshot.DatabaseID)
				require.NoError(b, cacheErr, "open usage cache")
				clearUsageFactsBenchmarkCache(b, cache)
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				coldStart := time.Now()
				rollup, rollupErr := database.GetDailyUsageUncached(ctx, tc.filter)
				require.NoError(b, rollupErr, "rollup usage")
				coldElapsed := time.Since(coldStart)
				runtime.ReadMemStats(&after)

				legacyJSON, marshalErr := json.Marshal(legacy)
				require.NoError(b, marshalErr, "marshal legacy result")
				rollupJSON, marshalErr := json.Marshal(rollup)
				require.NoError(b, marshalErr, "marshal rollup result")
				require.Equal(b, legacyJSON, rollupJSON,
					"rollup and legacy results must be byte-equivalent")

				warmStart := time.Now()
				warm, warmErr := database.GetDailyUsageUncached(ctx, tc.filter)
				require.NoError(b, warmErr, "warm rollup usage")
				warmElapsed := time.Since(warmStart)
				warmJSON, marshalErr := json.Marshal(warm)
				require.NoError(b, marshalErr, "marshal warm facts result")
				require.Equal(b, rollupJSON, warmJSON,
					"cold and warm rollup results must be byte-equivalent")

				b.Logf(
					"%s: candidates=%d discovery=%s legacy=%s cold=%s warm=%s cache=%.1fMB alloc=%.1fMB heap-inuse-delta=%.1fMB",
					tc.name, len(snapshot.Sessions), coretest.Round(discoveryElapsed),
					coretest.Round(legacyElapsed), coretest.Round(coldElapsed), coretest.Round(warmElapsed),
					float64(usageCacheDiskBytes(cache.path))/(1<<20),
					float64(after.TotalAlloc-before.TotalAlloc)/(1<<20),
					float64(signedUint64Delta(after.HeapInuse, before.HeapInuse))/(1<<20),
				)
			}
		})
	}
}

func signedUint64Delta(after, before uint64) int64 {
	if after >= before {
		return int64(after - before)
	}
	return -int64(before - after)
}

func TestDumpSidebarJSONRejectsDBAndSidecars(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	require.NoError(t, os.WriteFile(dbPath, []byte("db"), 0o644))

	for _, out := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		t.Run(filepath.Base(out), func(t *testing.T) {
			err := dumpSidebarJSON(out, dbPath, []byte(`{"sessions":[]}`))
			require.Error(t, err)

			got, readErr := os.ReadFile(dbPath)
			require.NoError(t, readErr)
			assert.Equal(t, "db", string(got))
		})
	}
}

func TestDumpSidebarJSONDoesNotClobberExistingFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	outPath := filepath.Join(dir, "sidebar.json")
	require.NoError(t, os.WriteFile(dbPath, []byte("db"), 0o644))
	require.NoError(t, os.WriteFile(outPath, []byte("existing"), 0o644))

	err := dumpSidebarJSON(outPath, dbPath, []byte(`{"sessions":[]}`))
	require.Error(t, err)

	got, readErr := os.ReadFile(outPath)
	require.NoError(t, readErr)
	assert.Equal(t, "existing", string(got))
}

func TestDumpSidebarJSONCreatesNewFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	outPath := filepath.Join(dir, "sidebar.json")
	payload := []byte(`{"sessions":[]}`)
	require.NoError(t, os.WriteFile(dbPath, []byte("db"), 0o644))

	require.NoError(t, dumpSidebarJSON(outPath, dbPath, payload))

	got, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}

func dumpSidebarJSON(out, dbPath string, payload []byte) error {
	if err := rejectSidebarDumpPath(out, dbPath); err != nil {
		return err
	}

	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create sidebar dump %q: %w", out, err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return fmt.Errorf("write sidebar dump %q: %w", out, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close sidebar dump %q: %w", out, err)
	}
	return nil
}

func rejectSidebarDumpPath(out, dbPath string) error {
	outPath, err := cleanAbsPath(out)
	if err != nil {
		return fmt.Errorf("resolve sidebar dump path: %w", err)
	}
	for _, forbidden := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		forbiddenPath, err := cleanAbsPath(forbidden)
		if err != nil {
			return fmt.Errorf("resolve protected DB path %q: %w", forbidden, err)
		}
		if outPath == forbiddenPath {
			return fmt.Errorf("refusing to write sidebar dump over protected DB path %q", out)
		}
	}
	return nil
}

func cleanAbsPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}
