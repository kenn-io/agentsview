package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostedTestDeadline bounds every blocking step so a lock regression fails
// the test instead of hanging it.
const hostedTestDeadline = 60 * time.Second

func hostedTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hostedTestDeadline)
	t.Cleanup(cancel)
	return ctx
}

func TestOpenEmptyReadOnlyMultiwordSearchReturnsEmpty(t *testing.T) {
	ctx := hostedTestContext(t)
	d, err := OpenEmptyReadOnly(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	requireFTS(t, d)

	page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "alpha beta", Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}

func TestOpenEmptyReadOnlyCompleteExportReturnsEmpty(t *testing.T) {
	ctx := hostedTestContext(t)
	d, err := OpenEmptyReadOnly(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{})
	require.NoError(t, err)
	for _, page := range pages {
		assert.Empty(t, page.Rows)
	}
}

func TestOpenEmptyReadOnlyStaysReadOnly(t *testing.T) {
	ctx := hostedTestContext(t)
	d, err := OpenEmptyReadOnly(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	require.True(t, d.ReadOnly())
	err = d.UpsertSession(ctx, Session{ID: "blocked", Project: "p", Machine: "m", Agent: "claude"})
	require.ErrorIs(t, err, ErrReadOnly)
	page, err := d.ListSessions(ctx, SessionFilter{Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, page.Total)
}

// seedHostedUsage stores sessions for project. Each session holds one Claude
// assistant message. A positive overlap makes the first overlap sessions of
// every project reuse the same Claude message and request identities.
func seedHostedUsage(t *testing.T, d *DB, project string, sessions, overlap int) {
	t.Helper()
	d.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	for i := range sessions {
		id := fmt.Sprintf("%s-session-%04d", project, i)
		started := "2026-08-10T10:00:00Z"
		ended := "2026-08-10T10:01:00Z"
		insertSession(t, d, id, project, func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = &started
			s.EndedAt = &ended
			s.UserMessageCount = 2
		})
		message := Message{
			SessionID: id, Ordinal: 0, Role: "assistant", Model: "model-x",
			Timestamp: started, Content: "answer", ContentLength: 6,
			SourceUUID: fmt.Sprintf("%s-uuid-%04d", project, i),
			TokenUsage: json.RawMessage(`{"input_tokens":10,"output_tokens":5}`),
		}
		if i < overlap {
			message.ClaudeMessageID = fmt.Sprintf("shared-message-%04d", i)
			message.ClaudeRequestID = fmt.Sprintf("shared-request-%04d", i)
		}
		insertMessages(t, d, message)
	}
}

type hostedUsageSeed struct {
	project           string
	sessions, overlap int
}

func hostedUsageDB(t *testing.T, memory bool, seeds ...hostedUsageSeed) *DB {
	t.Helper()
	d := testDB(t)
	if memory {
		d.UseMemoryUsageCache()
	}
	for _, seed := range seeds {
		seedHostedUsage(t, d, seed.project, seed.sessions, seed.overlap)
	}
	return d
}

// dailyUsageJSON reports the rows and totals one report returns. Project keys
// embed a per-archive salt, so only the project-independent figures compare.
func dailyUsageJSON(t *testing.T, ctx context.Context, d *DB, filter UsageFilter) string {
	t.Helper()
	filter.From, filter.To, filter.Timezone = "2026-08-01", "2026-08-31", "UTC"
	result, err := d.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	encoded, err := json.Marshal(struct {
		Daily    []DailyUsageEntry
		Totals   UsageTotals
		Sessions int
	}{result.Daily, result.Totals, result.SessionCounts.Total})
	require.NoError(t, err)
	return string(encoded)
}

func TestMemoryUsageCacheEnforcesForeignKeys(t *testing.T) {
	ctx := hostedTestContext(t)
	seeds := []hostedUsageSeed{{"alpha", 6, 4}, {"beta", 6, 4}}
	memory := hostedUsageDB(t, true, seeds...)
	disk := hostedUsageDB(t, false, seeds...)

	for _, project := range []string{"alpha", "beta", "alpha", ""} {
		filter := UsageFilter{Project: project}
		assert.JSONEq(t,
			dailyUsageJSON(t, ctx, disk, filter),
			dailyUsageJSON(t, ctx, memory, filter), "project %q", project)
	}

	// Every pooled connection needs the pragmas the disk cache gets.
	cache, err := memory.usageCache.Generation(ctx, mustDatabaseID(t, ctx, memory))
	require.NoError(t, err)
	require.True(t, cache.memory)
	const held = 4
	conns := make([]interface{ Close() error }, 0, held)
	for range held {
		conn, err := cache.db.Conn(ctx)
		require.NoError(t, err)
		conns = append(conns, conn)
		var foreignKeys, busyTimeout int
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys))
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout))
		assert.Equal(t, 1, foreignKeys, "foreign_keys on pooled memory cache connection")
		assert.Equal(t, 5000, busyTimeout, "busy_timeout on pooled memory cache connection")
	}
	for _, conn := range conns {
		require.NoError(t, conn.Close())
	}
}

func mustDatabaseID(t *testing.T, ctx context.Context, d *DB) string {
	t.Helper()
	id, err := d.GetOrCreateDatabaseID(ctx)
	require.NoError(t, err)
	return id
}

func TestMemoryUsageCacheLargeWindowBuildsAcrossBatches(t *testing.T) {
	ctx := hostedTestContext(t)
	const sessions = 6*usageFillInstallBatchSize + 17
	seeds := []hostedUsageSeed{{"large", sessions, 0}}
	memory := hostedUsageDB(t, true, seeds...)
	disk := hostedUsageDB(t, false, seeds...)

	assert.JSONEq(t,
		dailyUsageJSON(t, ctx, disk, UsageFilter{Project: "large"}),
		dailyUsageJSON(t, ctx, memory, UsageFilter{Project: "large"}))

	// The report went through the memory cache and built several batches.
	cache, err := memory.usageCache.Generation(ctx, mustDatabaseID(t, ctx, memory))
	require.NoError(t, err)
	require.True(t, cache.memory)
	assert.Equal(t, sessions, usageCacheCount(t, cache, "usage_cached_sessions"))
	assert.GreaterOrEqual(t, usageCacheCount(t, cache, "usage_rollup_installs"), sessions/usageFillInstallBatchSize)
}

func TestMemoryUsageCacheConcurrentReports(t *testing.T) {
	ctx := hostedTestContext(t)
	seeds := []hostedUsageSeed{{"alpha", 3*usageFillInstallBatchSize + 20, 8}, {"beta", 3*usageFillInstallBatchSize + 20, 8}}
	disk := hostedUsageDB(t, false, seeds...)
	want := map[string]string{
		"":      dailyUsageJSON(t, ctx, disk, UsageFilter{}),
		"alpha": dailyUsageJSON(t, ctx, disk, UsageFilter{Project: "alpha"}),
		"beta":  dailyUsageJSON(t, ctx, disk, UsageFilter{Project: "beta"}),
	}

	dataDir := t.TempDir()
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	memory, err := Open(ctx, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, memory.Close()) })
	memory.UseMemoryUsageCache()
	for _, seed := range seeds {
		seedHostedUsage(t, memory, seed.project, seed.sessions, seed.overlap)
	}

	projects := []string{"", "alpha", "beta", "", "alpha", "beta", "", "alpha", "beta", "", "alpha", "beta"}
	errs := make(chan error, len(projects))
	got := make([]string, len(projects))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, project := range projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// Alternate windows so overlapping reports build distinct rollups.
			from, to := "2026-08-01", "2026-08-31"
			if i%2 == 1 {
				from, to = "2026-07-01", "2026-09-30"
			}
			filter := UsageFilter{Project: project, From: from, To: to, Timezone: "UTC"}
			result, err := memory.GetDailyUsage(ctx, filter)
			if err != nil {
				errs <- fmt.Errorf("project %q: %w", project, err)
				return
			}
			encoded, err := json.Marshal(struct {
				Daily    []DailyUsageEntry
				Totals   UsageTotals
				Sessions int
			}{result.Daily, result.Totals, result.SessionCounts.Total})
			if err != nil {
				errs <- err
				return
			}
			got[i] = string(encoded)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for i, project := range projects {
		assert.JSONEq(t, want[project], got[i], "project %q", project)
	}

	for _, dir := range []string{dataDir, tempDir} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, entry := range entries {
			assert.NotContains(t, entry.Name(), "usage-cache", "memory cache left %s in %s", entry.Name(), dir)
		}
	}
}

// A cache reader that outlives a cold report's first writes must make the
// writer wait, not fail. Shared-cache mode reports such a conflict as
// SQLITE_LOCKED, which the busy timeout does not wait on.
func TestMemoryUsageCacheReportWaitsForHeldReadSnapshot(t *testing.T) {
	ctx := hostedTestContext(t)
	seeds := []hostedUsageSeed{{"held", 2*usageFillInstallBatchSize + 5, 0}}
	memory := hostedUsageDB(t, true, seeds...)
	disk := hostedUsageDB(t, false, seeds...)
	want := dailyUsageJSON(t, ctx, disk, UsageFilter{Project: "held"})

	cache, err := memory.usageCache.Generation(ctx, mustDatabaseID(t, ctx, memory))
	require.NoError(t, err)
	require.True(t, cache.memory)
	snapshot, err := cache.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	released := sync.OnceValue(func() error { return snapshot.Rollback() })
	t.Cleanup(func() { _ = released() })
	for _, table := range []string{"usage_rollup_timezones", "usage_cached_sessions", "usage_rollup_installs"} {
		var count int
		require.NoError(t, snapshot.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
	}
	// Release promptly, well inside the cache's busy timeout.
	time.AfterFunc(300*time.Millisecond, func() { _ = released() })

	assert.JSONEq(t, want, dailyUsageJSON(t, ctx, memory, UsageFilter{Project: "held"}))
	require.NoError(t, released())
}

// Only hosted archives opt into the memory cache. An ordinary archive keeps
// its persistent cache file, with the same pragmas as before.
func TestOrdinaryArchiveKeepsPersistentUsageCache(t *testing.T) {
	ctx := hostedTestContext(t)
	d := hostedUsageDB(t, false, hostedUsageSeed{"disk", 3, 0})
	dailyUsageJSON(t, ctx, d, UsageFilter{Project: "disk"})

	cache, err := d.usageCache.Generation(ctx, mustDatabaseID(t, ctx, d))
	require.NoError(t, err)
	require.False(t, cache.memory)
	files, err := filepath.Glob(filepath.Join(filepath.Dir(d.path), "usage-cache-*"))
	require.NoError(t, err)
	assert.NotEmpty(t, files)
	var foreignKeys int
	require.NoError(t, cache.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys))
	assert.Equal(t, 1, foreignKeys)
}
