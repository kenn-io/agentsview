//go:build fts5

package usagedb

import (
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestSessionUsageBeforeClaudeFastRepair(t *testing.T) {
	t.Parallel()
	store := testDB(t)
	store.SetEffectivePricing(map[string]export.ModelRates{
		"opus":          {InputPerMTok: money.MustParseDollars("4"), Source: export.PricingRowSourceFetched},
		"opus@priority": {InputPerMTok: money.MustParseDollars("8"), Source: export.PricingRowSourceFetched},
	})
	for _, tc := range []struct {
		id, agent, provider string
		want                int64
	}{
		{"fast", "claude", "", 800},
		{"explicit", "cowork", "anthropic", 400},
		{"other", "codex", "", 400},
	} {
		coretest.InsertSession(t, store.DB, tc.id, "project", func(s *db.Session) { s.Agent = tc.agent })
		coretest.InsertMessages(t, store.DB, db.Message{SessionID: tc.id, Role: "assistant", Timestamp: "2026-08-10T08:00:00Z", Model: "opus", ProviderID: tc.provider, TokenUsage: []byte(`{"input_tokens":100,"speed":"fast"}`)})
		got, err := store.GetSessionUsage(t.Context(), tc.id, true)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, tc.want, got.Cost.Microdollars, tc.id)
	}
}

func TestExternalUsageCacheUpgrade(t *testing.T) {
	t.Parallel()
	path, _, id := copyUsageFixture(t, 23)
	for range 2 {
		reader, err := NewUsageCacheReader(filepath.Dir(path), &rollupAccountSource{databaseID: id})
		require.NoError(t, err)
		cache, err := reader.engine.UsageCache.Generation(t.Context(), id)
		require.NoError(t, err)
		assert.False(t, cache.temporary)
		var count int
		require.NoError(t, cache.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM usage_facts").Scan(&count))
		assert.Positive(t, count)
		require.NoError(t, reader.Close())
	}
}

func TestDailyUsageBeforeClaudeFastRepair(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	core, err := db.Open(ctx, path)
	require.NoError(t, err)
	store := New(core)
	rates := map[string]export.ModelRates{
		"opus":          {InputPerMTok: money.MustParseDollars("4"), Source: export.PricingRowSourceFetched},
		"opus@priority": {InputPerMTok: money.MustParseDollars("8"), Source: export.PricingRowSourceFetched},
	}
	store.SetEffectivePricing(rates)
	filter := UsageFilter{Timezone: "UTC"}
	started := "2026-08-10T08:00:00Z"
	coretest.InsertSession(t, core, "claude", "project", func(s *db.Session) { s.Agent = "claude"; s.StartedAt = &started })
	coretest.InsertMessages(t, core, db.Message{SessionID: "claude", Role: "assistant", Timestamp: started, Model: "opus", TokenUsage: []byte(`{"input_tokens":100}`)})
	coretest.InsertSession(t, core, "standard", "project", func(s *db.Session) { s.Agent = "claude"; s.StartedAt = &started })
	coretest.InsertMessages(t, core, db.Message{SessionID: "standard", Role: "assistant", Timestamp: started, Model: "opus", TokenUsage: []byte(`{"output_tokens":10,"speed":"standard"}`)})
	cache := warmJournaledUsage(t, store, filter)
	// The old cache priced this fast request at the standard rate.
	_, err = core.Writer().Exec(ctx, `UPDATE messages SET token_usage='{"input_tokens":100,"speed":"fast"}' WHERE session_id='claude'`)
	require.NoError(t, err)
	require.NoError(t, core.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 273) }))
	id, err := store.GetDatabaseID(ctx)
	require.NoError(t, err)
	var marker, revision, generation string
	require.NoError(t, core.Reader().QueryRow(ctx, `SELECT sync_marker, transcript_revision, usage_generation FROM sessions WHERE id='claude'`).Scan(&marker, &revision, &generation))
	require.NoError(t, store.Close())
	old := UsageCacheGenerationPath(path, 25, id)
	require.NoError(t, os.Rename(cache.path, old))
	raw := openRawUsageCacheTestDB(t, old)
	// Match the archive so only the pricing upgrade can invalidate these facts.
	_, err = raw.ExecContext(ctx, `UPDATE usage_cached_sessions SET source_sync_marker=?, source_transcript_rev=?, source_usage_generation=? WHERE session_id='claude'`, marker, revision, generation)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `UPDATE usage_cache_metadata SET value='25' WHERE key='format_version'`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	core, err = db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	reopened := New(core)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	reopened.SetEffectivePricing(rates)
	upgraded, err := reopened.UsageCache.Generation(ctx, id)
	require.NoError(t, err)
	var extracted []string
	upgraded.Fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		extracted = append(extracted, usageSourceVersionIDs(versions)...)
	}
	got, err := reopened.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.EqualValues(t, 800, got.Totals.TotalCost.Microdollars)
	assert.Equal(t, 10, got.Totals.OutputTokens)
	assert.Equal(t, []string{"claude"}, extracted)
}

func TestUsageCacheUpgradeRechecksTrashedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	databaseCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	database := New(databaseCore)
	seedJournaledUsage(t, database, "live")
	seedJournaledUsage(t, database, "trash")
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	require.NoError(t, database.SoftDeleteSession(ctx, "trash"))
	revision, err := database.UsageChangeRevision(ctx)
	require.NoError(t, err)
	id, err := database.GetDatabaseID(ctx)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	// Version 25 could claim the deletion revision while retaining both installs.
	old := UsageCacheGenerationPath(path, 25, id)
	require.NoError(t, os.Rename(cache.path, old))
	raw := openRawUsageCacheTestDB(t, old)
	_, err = raw.ExecContext(ctx, `UPDATE usage_cache_metadata SET value='25' WHERE key='format_version';
		UPDATE usage_rollup_timezones SET change_revision=?`, revision)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	core, err := db.Open(ctx, path)
	require.NoError(t, err)
	reopened := New(core)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	assertJournaledDailyUsageLegacy(t, reopened, filter)
	warmJournaledUsage(t, reopened, filter)
	assertJournaledDailyUsageLegacy(t, reopened, filter)
}

func TestUsageCacheUpgradePreservesWarmFacts(t *testing.T) {
	t.Parallel()
	path, old, id := copyUsageFixture(t, 23)
	oldDB := openRawUsageCacheTestDB(t, old)
	factsQuery := `SELECT 0, cached_session_id, fact_index, input_tokens, output_tokens FROM usage_facts ORDER BY cached_session_id, fact_index`
	revisionsQuery := `SELECT 0, session_id, install_revision FROM usage_cached_sessions ORDER BY session_id`
	facts := usageSpoolFactValues(t, oldDB, factsQuery)
	revisions := usageSpoolFactValues(t, oldDB, revisionsQuery)
	require.NotEmpty(t, facts)
	require.NoError(t, oldDB.Close())
	databaseCore, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	database := New(databaseCore)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	cache, err := database.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	var extracted []usageSourceVersion
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) { extracted = append(extracted, versions...) }
	var installed int
	cache.Rollup.observer.beforeInstall = func(builds []usageRollupBuild) { installed += len(builds) }
	freshPath, freshOld, _ := copyUsageFixture(t, 23)
	require.NoError(t, os.Remove(freshOld))
	freshCore, err := db.Open(t.Context(), freshPath)
	require.NoError(t, err)
	fresh := New(freshCore)
	t.Cleanup(func() { require.NoError(t, fresh.Close()) })
	assertUsageMatchesFresh(t, fresh, database)
	assert.Empty(t, extracted)
	assert.Zero(t, installed)
	assert.Equal(t, facts, usageSpoolFactValues(t, cache.DB, factsQuery))
	assert.Equal(t, revisions, usageSpoolFactValues(t, cache.DB, revisionsQuery))
	probe := ProbeUsageCache(t.Context(), cache.path)
	require.NoError(t, probe.Err)
	assert.True(t, probe.Compatible)
	var vacuum int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `PRAGMA auto_vacuum`).Scan(&vacuum))
	assert.Equal(t, 2, vacuum)
	assert.NoFileExists(t, old)
	freshCache, err := fresh.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	assertUsageCacheSchema(t, freshCache.DB, cache.DB)
	for _, store := range []*Usage{database, fresh} {
		require.NoError(t, store.InsertMessages(t.Context(), []db.Message{{SessionID: "one", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-10T23:40:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":50}`)}}))
		require.NoError(t, store.SoftDeleteSession(t.Context(), "two"))
		seedUsageSnapshotSession(t, store, "new-peer", "project-c", "2026-08-10T11:30:00Z", 0, 30, "model-a")
		store.SetCustomPricing(map[string]config.CustomModelRate{"journal-model": {InputMicrodollarsPerMTok: 1000000}})
	}
	assertUsageMatchesFresh(t, fresh, database)
	var ids []string
	for _, version := range extracted {
		ids = append(ids, version.SessionID)
	}
	assert.ElementsMatch(t, []string{"one", "new-peer"}, ids)
}

func assertUsageCacheSchema(t *testing.T, fresh, upgraded *sql.DB) {
	t.Helper()
	objects := `SELECT 0, type, name, tbl_name, CASE WHEN type='index' THEN sql END FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`
	freshObjects := usageSpoolFactValues(t, fresh, objects)
	assert.Equal(t, freshObjects, usageSpoolFactValues(t, upgraded, objects))
	for _, object := range freshObjects {
		if object[0] != "table" {
			continue
		}
		for _, query := range []string{
			`SELECT 0, name, type, "notnull", CASE WHEN name='cost_status' THEN NULL ELSE dflt_value END, pk FROM pragma_table_info(?) ORDER BY name`,
			`SELECT 0, id, seq, "table", "from", "to", on_update, on_delete, match FROM pragma_foreign_key_list(?) ORDER BY id, seq`,
			`SELECT 0, name, "unique", origin, partial FROM pragma_index_list(?) ORDER BY name`,
		} {
			assert.Equal(t, usageSpoolFactValues(t, fresh, query, object[1]), usageSpoolFactValues(t, upgraded, query, object[1]), object[1])
		}
	}
}

func assertUsageMatchesFresh(t *testing.T, fresh, upgraded *Usage) DailyUsageResult {
	t.Helper()
	filter := UsageFilter{Timezone: "UTC", Breakdowns: true, PairwiseSides: true}
	want, err := fresh.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	got, err := upgraded.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	wantTop, err := fresh.GetTopSessionsByCost(t.Context(), filter, 10)
	require.NoError(t, err)
	gotTop, err := upgraded.GetTopSessionsByCost(t.Context(), filter, 10)
	require.NoError(t, err)
	assert.Equal(t, wantTop, gotTop)
	wantCounts, err := fresh.GetUsageSessionCounts(t.Context(), filter)
	require.NoError(t, err)
	gotCounts, err := upgraded.GetUsageSessionCounts(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, wantCounts, gotCounts)
	return got
}

func TestUsageCacheUpgradeRejectsInvalidCandidate(t *testing.T) {
	for _, variant := range []string{"source", "conversion error", "cancelled"} {
		t.Run(variant, func(t *testing.T) {
			archive, old, id := copyUsageFixture(t, 23)
			var err error
			conn := openRawUsageCacheTestDB(t, old)
			switch variant {
			case "source":
				_, err = conn.ExecContext(t.Context(), `UPDATE usage_cache_metadata SET value='other' WHERE key='source_database_id'`)
			case "conversion error":
				_, err = conn.ExecContext(t.Context(), `DROP TABLE usage_facts`)
			}
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			ctx := t.Context()
			if variant == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			candidate := filepath.Join(filepath.Dir(archive), "candidate.db")
			seeded, err := seedUpgradedUsageCache(ctx, archive, candidate, id)
			assert.False(t, seeded)
			if variant == "cancelled" {
				require.ErrorIs(t, err, context.Canceled)
				_, _, err = publishUsageCache(ctx, archive, UsageCacheGenerationPath(archive, UsageCacheFormatVersion, id), id)
				require.ErrorIs(t, err, context.Canceled)
				candidates, err := filepath.Glob(filepath.Join(filepath.Dir(archive), ".usage-cache-init-*"))
				require.NoError(t, err)
				assert.Empty(t, candidates)
			} else {
				require.NoError(t, err)
				manager := newUsageCacheManager(archive)
				t.Cleanup(func() { require.NoError(t, manager.Close()) })
				opened, err := manager.Generation(t.Context(), id)
				require.NoError(t, err)
				assert.False(t, opened.temporary)
				assert.True(t, ProbeUsageCache(t.Context(), opened.path).Compatible)
			}
		})
	}
}

func copyUsageFixture(t *testing.T, format int) (string, string, string) {
	t.Helper()
	return copyUsageFixtureNamed(t, format, "")
}

func copyUsageFixtureNamed(t *testing.T, format int, prefix string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"archive.db", "cache.db"} {
		input, err := os.Open(filepath.Join(fmt.Sprintf("testdata/usage-cache-v%d", format), prefix+name+".gz"))
		require.NoError(t, err)
		reader, err := gzip.NewReader(input)
		require.NoError(t, err)
		output, err := os.Create(filepath.Join(dir, name))
		require.NoError(t, err)
		_, err = io.Copy(output, reader)
		require.NoError(t, err)
		require.NoError(t, output.Close())
		require.NoError(t, reader.Close())
		require.NoError(t, input.Close())
	}
	archive := filepath.Join(dir, "archive.db")
	cache := filepath.Join(dir, "cache.db")
	conn := openRawUsageCacheTestDB(t, cache)
	id := readUsageCacheMetadata(t, conn)[UsageCacheMetadataSourceDatabaseID]
	require.NotEmpty(t, id)
	require.NoError(t, conn.Close())
	old := UsageCacheGenerationPath(archive, format, id)
	require.NoError(t, os.Rename(cache, old))
	return archive, old, id
}

func TestUsageCacheUpgradeSkipsCorruptNewer(t *testing.T) {
	t.Parallel()
	archive, old21, id := copyUsageFixture(t, 21)
	prior := openRawUsageCacheTestDB(t, old21)
	var facts int
	require.NoError(t, prior.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_facts`).Scan(&facts))
	require.Positive(t, facts)
	require.NoError(t, prior.Close())

	_, old23, _ := copyUsageFixture(t, 23)
	newer := openRawUsageCacheTestDB(t, old23)
	_, err := newer.ExecContext(t.Context(), `UPDATE usage_cache_metadata SET value = ? WHERE key = ?`, id, UsageCacheMetadataSourceDatabaseID)
	require.NoError(t, err)
	var root, pageSize int64
	require.NoError(t, newer.QueryRowContext(t.Context(), `SELECT rootpage FROM sqlite_schema WHERE name='usage_facts'`).Scan(&root))
	require.NoError(t, newer.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&pageSize))
	require.NoError(t, newer.Close())
	newerPath := UsageCacheGenerationPath(archive, 23, id)
	require.NoError(t, os.Rename(old23, newerPath))
	file, err := os.OpenFile(newerPath, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte{0xff, 0xff, 0xff, 0xff}, (root-1)*pageSize)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	probe := ProbeUsageCache(t.Context(), newerPath)
	require.NoError(t, probe.Err)
	require.True(t, probe.Recognized)

	databaseCore, err := db.Open(t.Context(), archive)
	require.NoError(t, err)
	database := New(databaseCore)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	cache, err := database.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	assert.False(t, cache.temporary)
	var got int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_facts`).Scan(&got))
	assert.Equal(t, facts, got)
	var extracted []usageSourceVersion
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) { extracted = append(extracted, versions...) }
	_, err = database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	assert.Empty(t, extracted)
}

func TestUsageCacheUpgradeReleasedFacts(t *testing.T) {
	t.Parallel()
	path, old, id := copyUsageFixture(t, 21)
	prior := openRawUsageCacheTestDB(t, old)
	var facts int
	require.NoError(t, prior.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_facts`).Scan(&facts))
	require.Positive(t, facts)
	require.NoError(t, prior.Close())
	databaseCore, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	database := New(databaseCore)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	cache, err := database.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	var got int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_facts`).Scan(&got))
	assert.Equal(t, facts, got)
	var zones int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_rollup_timezones`).Scan(&zones))
	assert.Zero(t, zones)
	assert.Empty(t, readUsageCacheMetadata(t, cache.DB)[usageCacheMetadataBackfillCompletedAt])
	var extracted []string
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		for _, version := range versions {
			extracted = append(extracted, version.SessionID)
		}
	}
	freshPath, freshOld, _ := copyUsageFixture(t, 21)
	require.NoError(t, os.Remove(freshOld))
	freshCore, err := db.Open(t.Context(), freshPath)
	require.NoError(t, err)
	fresh := New(freshCore)
	t.Cleanup(func() { require.NoError(t, fresh.Close()) })
	for _, store := range []*Usage{database, fresh} {
		store.SetCustomPricing(map[string]config.CustomModelRate{"journal-model": {InputMicrodollarsPerMTok: 1_000_000}})
	}
	result := assertUsageMatchesFresh(t, fresh, database)
	assert.Equal(t, 330, result.Totals.InputTokens)
	assert.Equal(t, 100, result.Totals.OutputTokens)
	assert.EqualValues(t, 300, result.Totals.TotalCost.Microdollars)
	assert.Empty(t, extracted)
	freshCache, err := fresh.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	assertUsageCacheSchema(t, freshCache.DB, cache.DB)
}

func TestUsageCacheUpgradeRecordedCosts(t *testing.T) {
	for _, format := range []int{21, 22} {
		t.Run(strconv.Itoa(format), func(t *testing.T) {
			path, old, id := copyUsageFixtureNamed(t, 21, "costs-")
			if format == 22 {
				conn := openRawUsageCacheTestDB(t, old)
				_, err := conn.ExecContext(t.Context(), `DROP INDEX usage_facts_claude_identity; `+usageCacheClaudeIdentityIndexSQL+` UPDATE usage_cache_metadata SET value='22' WHERE key='format_version'`)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				require.NoError(t, os.Rename(old, UsageCacheGenerationPath(path, 22, id)))
			}
			freshPath, freshOld, _ := copyUsageFixtureNamed(t, 21, "costs-")
			require.NoError(t, os.Remove(freshOld))
			databaseCore, err := db.Open(t.Context(), path)
			require.NoError(t, err)
			database := New(databaseCore)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			freshCore, err := db.Open(t.Context(), freshPath)
			require.NoError(t, err)
			fresh := New(freshCore)
			t.Cleanup(func() { require.NoError(t, fresh.Close()) })
			for _, store := range []*Usage{database, fresh} {
				store.SetCustomPricing(map[string]config.CustomModelRate{"test-priced-model": {InputMicrodollarsPerMTok: 1_000_000}})
			}
			// v0.47.0 parsers never wrote recorded message costs; a newer parser's
			// rewrite gives those sessions a new generation.
			for _, message := range []db.Message{
				{SessionID: "recorded-message", Role: "assistant", Timestamp: "2026-08-10T09:00:00Z", Model: "test-priced-model", TokenUsage: []byte(`{"input_tokens":100,"recorded_cost_microdollars":9001}`)},
				{SessionID: "unpriced-message", Role: "assistant", Timestamp: "2026-08-10T09:00:00Z", Model: "unpriced-cost-model", TokenUsage: []byte(`{"input_tokens":100,"recorded_cost_microdollars":11001}`)},
			} {
				for _, store := range []*Usage{database, fresh} {
					require.NoError(t, store.ReplaceSessionMessages(t.Context(), message.SessionID, []db.Message{message}))
				}
			}
			cache, err := database.UsageCache.Generation(t.Context(), id)
			require.NoError(t, err)
			var extracted []string
			cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) {
				for _, version := range versions {
					extracted = append(extracted, version.SessionID)
				}
			}
			got := assertUsageMatchesFresh(t, fresh, database)
			assert.EqualValues(t, 19201, got.Totals.TotalCost.Microdollars)
			assert.ElementsMatch(t, []string{"recorded-event", "exact-event", "recorded-message", "unpriced-message"}, extracted)
			rows := usageSpoolFactValues(t, cache.DB, `SELECT 0, s.session_id, f.cost_status FROM usage_facts f JOIN usage_cached_sessions s ON s.id=f.cached_session_id WHERE s.session_id IN ('recorded-event', 'exact-event', 'recorded-message', 'unpriced-message') ORDER BY s.session_id`)
			assert.Equal(t, [][]any{{"exact-event", "exact"}, {"recorded-event", "recorded"}, {"recorded-message", "recorded"}, {"unpriced-message", "recorded"}}, rows)
		})
	}
}

func TestRelabelCopiedUsageRollupsSupportsOldFormats(t *testing.T) {
	for _, format := range []int{21, 23} {
		t.Run(strconv.Itoa(format), func(t *testing.T) {
			archivePath, cachePath, id := copyUsageFixture(t, format)
			raw := openRawUsageCacheTestDB(t, cachePath)
			var installs int
			require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_rollup_installs`).Scan(&installs))
			require.Positive(t, installs)
			require.NoError(t, raw.Close())
			usable, err := UsableCopiedUsageCache(t.Context(), cachePath, id)
			require.NoError(t, err)
			require.True(t, usable)
			require.NoError(t, RelabelCopiedUsageRollups(t.Context(), cachePath, archivePath))
			raw = openRawUsageCacheTestDB(t, cachePath)
			var kept int
			require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_rollup_installs`).Scan(&kept))
			assert.Equal(t, installs, kept)
			require.NoError(t, raw.Close())
		})
	}
}

func TestUsableCopiedUsageCache(t *testing.T) {
	for _, kind := range []string{"wrong archive", "missing schema", "unrelated"} {
		t.Run(kind, func(t *testing.T) {
			archivePath := filepath.Join(t.TempDir(), "sessions.db")
			databaseCore, err := db.Open(t.Context(), archivePath)
			require.NoError(t, err)
			database := New(databaseCore)
			_, err = database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "UTC"})
			require.NoError(t, err)
			id, err := database.GetDatabaseID(t.Context())
			require.NoError(t, err)
			require.NoError(t, database.Close())
			cachePath := UsageCacheGenerationPath(archivePath, UsageCacheFormatVersion, id)
			if kind == "unrelated" {
				require.NoError(t, os.Remove(cachePath))
			}
			raw := openRawUsageCacheTestDB(t, cachePath)
			switch kind {
			case "wrong archive":
				_, err = raw.ExecContext(t.Context(), `UPDATE usage_cache_metadata SET value='other-archive' WHERE key='source_database_id'`)
			case "missing schema":
				_, err = raw.ExecContext(t.Context(), `DROP TABLE usage_facts`)
			case "unrelated":
				_, err = raw.ExecContext(t.Context(), `CREATE TABLE unrelated(id INTEGER)`)
			}
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			usable, err := UsableCopiedUsageCache(t.Context(), cachePath, id)
			require.NoError(t, err)
			assert.False(t, usable)
		})
	}
}

func TestUsageCacheUpgradeV24ToV25AddsAuthoritativeIndexWithoutRebuild(t *testing.T) {
	t.Parallel()
	archivePath := filepath.Join(t.TempDir(), "sessions.db")
	databaseCore, err := db.Open(t.Context(), archivePath)
	require.NoError(t, err)
	database := New(databaseCore)
	seedJournaledUsage(t, database, "session-one")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
	want, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	id, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	require.NoError(t, database.Close())

	v25Path := UsageCacheGenerationPath(archivePath, UsageCacheFormatVersion, id)
	v24Path := UsageCacheGenerationPath(archivePath, 24, id)
	require.NoError(t, os.Rename(v25Path, v24Path))
	raw := openRawUsageCacheTestDB(t, v24Path)
	_, err = raw.ExecContext(t.Context(), `DROP INDEX usage_rollup_installs_authoritative; DROP INDEX cursor_usage_facts_timestamp; UPDATE usage_cache_metadata SET value='24' WHERE key='format_version'`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	reopenedCore, err := db.Open(t.Context(), archivePath)
	require.NoError(t, err)
	reopened := New(reopenedCore)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	cache, err := reopened.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	var extracted int
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) { extracted += len(versions) }
	var installed int
	cache.Rollup.observer.beforeInstall = func(builds []usageRollupBuild) { installed += len(builds) }

	got, err := reopened.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Zero(t, extracted, "v24 -> v25 upgrade must not re-extract usage facts")
	assert.Zero(t, installed, "v24 -> v25 upgrade must not rebuild rollups")
	for _, idx := range []string{"usage_rollup_installs_authoritative", "cursor_usage_facts_timestamp"} {
		var hasIndex bool
		require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name=?)`, idx).Scan(&hasIndex))
		assert.True(t, hasIndex, "expected upgraded index %s", idx)
	}
}
