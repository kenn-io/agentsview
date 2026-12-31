//go:build fts5

package usagedb

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

func TestUsageJournaledWindowDiscoverySeeksDates(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	// Pin the tiny-table statistics that can make a join prefer an install scan.
	_, err := cache.DB.ExecContext(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
	require.NoError(t, err)
	capture := &coretest.SessionExportQueryCapture{Inner: cache.DB}
	_, err = usageRollupWindowSessions(t.Context(), capture, zone.id, filter)
	require.NoError(t, err)
	for _, query := range capture.Queries {
		rows, err := cache.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query.Query, query.Args...)
		require.NoError(t, err)
		defer rows.Close()
		plan := strings.Join(coretest.ExplainQueryPlanDetails(t, rows), "\n")
		require.NoError(t, rows.Close())
		// A zone-index search still visits every unrelated install. Bounded
		// discovery must seek dates first, then look up matching install IDs.
		assert.NotContains(t, plan, "timezone_id=?", plan)
		assert.NotContains(t, plan, "SCAN i", plan)
		assert.Contains(t, plan, "SEARCH i USING INTEGER PRIMARY KEY (rowid=?)", plan)
		assert.Contains(t, plan, "local_date>? AND local_date<?", plan)
	}
}

func TestUsageJournaledWindowDiscoveryBoundaries(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "inside")
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "inside", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-11T00:30:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":50}`)}}))
	seedUsageSnapshotSession(t, database, "earlier", "project-a", "2026-08-10T09:00:00Z", 0, 10, "model-a")
	seedUsageSnapshotSession(t, database, "later", "project-b", "2026-08-10T10:00:00Z", 0, 20, "model-a")
	coretest.InsertSession(t, database.DB, "undated", "project")
	coretest.InsertSession(t, database.DB, "activity-only", "project")
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "undated", Ordinal: 0, Role: "assistant"},
		{SessionID: "activity-only", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-12T10:00:00Z"},
	}))
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, from, to string
		want           []string
	}{
		{"daily and exceptions", "2026-08-10", "2026-08-10", []string{"inside", "earlier", "later"}},
		{"second day", "2026-08-11", "2026-08-11", []string{"inside"}},
		{"lower bound", "2026-08-11", "", []string{"inside"}},
		{"upper bound", "", "2026-08-10", []string{"inside", "earlier", "later"}},
		{"activity only", "2026-08-12", "2026-08-12", nil},
		{"unbounded", "", "", []string{"inside", "earlier", "later", "activity-only", "undated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter.From, filter.To = tc.from, tc.to
			got, err := usageRollupWindowSessions(t.Context(), cache.DB, zone.id, filter)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, got)
		})
	}
	t.Run("another timezone", func(t *testing.T) {
		otherFilter := UsageFilter{Timezone: "Asia/Tokyo"}
		warmJournaledUsage(t, database, otherFilter)
		otherZone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(otherFilter.Location(), nil).Key)
		require.NoError(t, err)
		require.True(t, otherZone.revision.Valid)
		require.NotEqual(t, zone.id, otherZone.id)
		otherFilter.From, otherFilter.To = "2026-08-10", "2026-08-10"
		got, err := usageRollupWindowSessions(t.Context(), cache.DB, otherZone.id, otherFilter)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"earlier", "later"}, got)
	})
}

func seedJournaledUsage(t *testing.T, database *Usage, id string) {
	t.Helper()
	coretest.InsertSession(t, database.DB, id, "project", func(s *db.Session) { s.Agent = "codex"; s.StartedAt = new("2026-08-10T23:30:00Z") })
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Timestamp: "2026-08-10T23:30:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":100,"output_tokens":20}`)}}))
}

func warmJournaledUsage(t *testing.T, database *Usage, filter UsageFilter) *UsageCache {
	t.Helper()
	_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: filter.Timezone})
	require.NoError(t, err)
	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	// Keep races under the test's control. Request-triggered passes remain enabled.
	database.StopUsageCacheBackfill()
	prepared, err := database.prepareUsageWindow(t.Context(), filter, UsageQueryKindToken, false, true, nil)
	require.NoError(t, err)
	require.True(t, prepared.journaled)
	cache, err := database.UsageCache.Generation(t.Context(), prepared.Snapshot.DatabaseID)
	require.NoError(t, err)
	return cache
}

func assertJournaledDailyUsageLegacy(t *testing.T, database *Usage, filter UsageFilter) {
	t.Helper()
	want, err := database.GetDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	got, err := database.GetDailyUsageUncached(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func assertJournaledUsageLegacy(t *testing.T, database *Usage, filter UsageFilter) {
	t.Helper()
	assertJournaledDailyUsageLegacy(t, database, filter)
	wantTop, err := database.getTopSessionsByCostLegacy(t.Context(), filter, 10)
	require.NoError(t, err)
	gotTop, err := database.GetTopSessionsByCost(t.Context(), filter, 10)
	require.NoError(t, err)
	assert.Equal(t, wantTop, gotTop, "top sessions must match the archive")
	wantCounts, err := database.getUsageSessionCountsLegacy(t.Context(), filter)
	require.NoError(t, err)
	gotCounts, err := database.GetUsageSessionCounts(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, wantCounts, gotCounts, "session counts must match the archive")
}

func TestUsageJournaledFreshness(t *testing.T) {
	for _, name := range []string{"append", "soft delete", "hard delete", "restore", "start date", "message date", "agent", "project", "machine", "branch", "automation", "user messages", "price with filter", "second handle"} {
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC"}
			if name == "agent" {
				filter.Agent = "claude"
			}
			if name == "price with filter" {
				filter.Agent = "codex"
				seedJournaledUsage(t, database, "excluded")
				_, err := database.Writer().ExecContext(t.Context(), `UPDATE sessions SET agent='claude' WHERE id='excluded'`)
				require.NoError(t, err)
			}
			require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}}}))
			if name == "start date" {
				require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", nil))
				require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", []db.UsageEvent{{Source: "session", Model: "journal-model", InputTokens: 100}}))
			}
			if name == "restore" {
				_, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				require.NoError(t, database.SoftDeleteSession(t.Context(), "session"))
			}
			switch name {
			case "project":
				filter.Project = "changed"
			case "machine":
				filter.Machine = "changed"
			case "branch":
				filter.GitBranch = db.EncodeBranchFilterToken("project", "changed")
			case "automation":
				filter.AutomatedScope = "automated"
			case "user messages":
				filter.MinUserMessages = 3
			}
			cache := warmJournaledUsage(t, database, filter)
			assertUsageDayTotals(t, cache)
			switch name {
			case "append":
				require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "session", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-11T01:00:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":50}`)}}))
				var reads []bool
				database.UsageCache.usageWindowObserver.afterRead = func(journaled bool) {
					reads = append(reads, journaled)
				}
				got, err := database.GetDailyUsageUncached(t.Context(), filter)
				require.NoError(t, err)
				assert.Equal(t, 150, got.Totals.InputTokens)
				assert.Equal(t, []bool{true}, reads, "the first read after an append must use the journaled path")
				database.UsageCache.usageWindowObserver.afterRead = nil
			case "soft delete":
				require.NoError(t, database.SoftDeleteSession(t.Context(), "session"))
			case "hard delete":
				require.NoError(t, database.DeleteSession(t.Context(), "session"))
			case "restore":
				_, err := database.RestoreSession(t.Context(), "session")
				require.NoError(t, err)
			case "start date":
				_, err := database.Writer().ExecContext(t.Context(), `UPDATE sessions SET started_at='2026-08-11T01:00:00Z' WHERE id='session'`)
				require.NoError(t, err)
			case "message date":
				require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []db.Message{{SessionID: "session", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-11T01:00:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":100,"output_tokens":20}`)}}))
			case "agent":
				_, err := database.Writer().ExecContext(t.Context(), `UPDATE sessions SET agent='claude' WHERE id='session'`)
				require.NoError(t, err)
			case "project", "machine", "branch", "automation", "user messages":
				column, value := map[string]string{"project": "project", "machine": "machine", "branch": "git_branch", "automation": "is_automated", "user messages": "user_message_count"}[name], any("changed")
				if name == "automation" {
					value = 1
				}
				if name == "user messages" {
					value = 3
				}
				_, err := database.Writer().ExecContext(t.Context(), "UPDATE sessions SET "+column+"=? WHERE id='session'", value)
				require.NoError(t, err)
			case "price with filter":
				require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 2_000_000}}}))
			case "second handle":
				other, err := db.OpenIsolatedContext(t.Context(), database.Path())
				require.NoError(t, err)
				require.NoError(t, other.InsertMessages(t.Context(), []db.Message{{SessionID: "session", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-11T01:00:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":50}`)}}))
				require.NoError(t, other.Close())
			}
			assertJournaledUsageLegacy(t, database, filter)
			assertUsageDayTotals(t, cache)
			if name == "price with filter" {
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 200, got.Totals.TotalCost.Microdollars)
			}
		})
	}
}

func TestUsageJournaledConfiguredAliasChanges(t *testing.T) {
	t.Cleanup(func() { pricingpkg.SetConfiguredAliases(nil) })
	pricingpkg.SetConfiguredAliases(nil)
	assert.Equal(t, "catalog\x00"+pricingpkg.BillingPolicyVersion()+"\x00"+usageSessionPricingIdentityVersion+"\x00"+usageZonePricingIdentityVersion, UsagePricingIdentityWithDigest("catalog"))
	database := testDB(t)
	seedJournaledUsage(t, database, "mapped")
	seedJournaledUsage(t, database, "unrelated")
	_, err := database.Writer().ExecContext(t.Context(), `UPDATE messages SET model='deployment' WHERE session_id='mapped'`)
	require.NoError(t, err)
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
		{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}},
		{ModelPattern: "target-a", InputPerMTok: money.Money{Microdollars: 2_000_000}},
		{ModelPattern: "target-b", InputPerMTok: money.Money{Microdollars: 3_000_000}},
	}))
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	database.usageBackfillMu.Lock()
	database.usageBackfillEnabled = false
	database.usageBackfillMu.Unlock()
	var original int64
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT install_revision FROM usage_rollup_installs WHERE session_id='unrelated'`).Scan(&original))
	var mappedOriginal int64
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT install_revision FROM usage_rollup_installs WHERE session_id='mapped'`).Scan(&mappedOriginal))
	for i, step := range []struct {
		aliases map[string]string
		cost    int64
	}{
		{map[string]string{"deployment": "target-a"}, 300},
		{map[string]string{"deployment": "target-b"}, 400},
		{map[string]string{"deployment": "target-b", "other": "target-a"}, 400},
		{nil, 100},
	} {
		pricingpkg.SetConfiguredAliases(step.aliases)
		custom := make(map[string]config.CustomModelRate, len(step.aliases))
		for name, target := range step.aliases {
			custom[name] = config.CustomModelRate{PriceAs: target}
		}
		database.SetCustomPricing(custom)
		database.usageBackfillMu.Lock()
		database.usageBackfillEnabled = true
		database.usageBackfillMu.Unlock()
		got, err := database.GetDailyUsage(t.Context(), filter)
		require.NoError(t, err)
		assert.Equal(t, step.cost, got.Totals.TotalCost.Microdollars)
		require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
		database.usageBackfillMu.Lock()
		database.usageBackfillEnabled = false
		database.usageBackfillMu.Unlock()
		var revision int64
		require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT install_revision FROM usage_rollup_installs WHERE session_id='unrelated'`).Scan(&revision))
		assert.Equal(t, original, revision)
		if i == 0 {
			require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT install_revision FROM usage_rollup_installs WHERE session_id='mapped'`).Scan(&revision))
			assert.NotEqual(t, mappedOriginal, revision)
		}
	}
}

func TestUsageJournaledTrustBoundaries(t *testing.T) {
	for _, name := range []string{"new generation", "revision above archive", "custom pricing"} {
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
			database.usageBackfillMu.Lock()
			database.usageBackfillEnabled = false
			database.usageBackfillMu.Unlock()
			switch name {
			case "new generation":
				require.NoError(t, database.UsageCache.Close())
				database.UsageCache = newUsageCacheManager(database.Path())
				database.UsageCache.attachArchive(database)
				// A different archive identity selects an empty cache generation.
				_, err := database.Writer().ExecContext(t.Context(), `UPDATE archive_metadata SET value='new-generation' WHERE key='database_id'`)
				require.NoError(t, err)
			case "revision above archive":
				_, err := cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones SET change_revision=9223372036854775807`)
				require.NoError(t, err)
			case "custom pricing":
				database.SetCustomPricing(map[string]config.CustomModelRate{"journal-model": {InputMicrodollarsPerMTok: 3_000_000}})
			}
			prepared, err := database.prepareUsageWindow(t.Context(), filter, UsageQueryKindToken, false, true, nil)
			require.NoError(t, err)
			assert.False(t, prepared.journaled)
			assertJournaledUsageLegacy(t, database, filter)
		})
	}
}

func TestUsageBackfillExcludesTrashedSessions(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "live")
	seedJournaledUsage(t, database, "trash")
	filter := UsageFilter{Timezone: "UTC"}
	warmJournaledUsage(t, database, filter)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "trash"))
	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	assertJournaledDailyUsageLegacy(t, database, filter)
	_, err := database.RestoreSession(t.Context(), "trash")
	require.NoError(t, err)
	assertJournaledDailyUsageLegacy(t, database, filter)
}

func TestUsageJournaledLostAndDeleted(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "live")
	seedJournaledUsage(t, database, "deleted")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "deleted"))
	_, err := cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id IN ('live','deleted')`)
	require.NoError(t, err)
	assertJournaledUsageLegacy(t, database, filter)
	assertJournaledUsageLegacy(t, database, filter)
	var remaining int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_cached_sessions WHERE session_id='deleted'`).Scan(&remaining))
	assert.Zero(t, remaining)
}

func TestUsageJournaledRestoreBetweenCaptureAndFill(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "a")
	seedJournaledUsage(t, database, "b")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "a"))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "b", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-11T01:00:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":50}`)}}))

	identity := UsageTimezoneIdentityFor(filter.Location(), nil)
	zone, lost, window, err := cache.captureUsageZoneWindow(t.Context(), identity, filter, UsageQueryKindToken, false)
	require.NoError(t, err)
	databaseID, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	snapshot, refresh, ids, trusted, err := database.captureJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, databaseID, zone, lost, window)
	require.NoError(t, err)
	require.True(t, trusted)
	require.Equal(t, []string{"a", "b"}, ids)
	require.Len(t, refresh.Versions, 1)
	wantSource := refresh.Versions[0]
	require.Equal(t, "b", wantSource.SessionID)

	_, err = database.RestoreSession(t.Context(), "a")
	require.NoError(t, err)
	installs, _, err := cache.refreshJournaledUsageWindow(t.Context(), &snapshot, refresh, ids, func(string) {})
	require.NoError(t, err)
	require.Contains(t, installs, "b")
	var gotSource usageSourceVersion
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `
		SELECT session_id, source_sync_marker, source_transcript_rev, usage_event_fingerprint
		FROM usage_rollup_installs WHERE id = ?`, installs["b"].ID,
	).Scan(&gotSource.SessionID, &gotSource.SyncMarker, &gotSource.TranscriptRevision, &gotSource.UsageEventFingerprint))
	assert.True(t, wantSource.Equal(gotSource), "b's install must use b's captured source version")

	got, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 250, got.Totals.InputTokens, "the next read must include restored session a")
	want, err := database.GetDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestUsageJournaledStaleDeletionAfterPeerRestore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{name: "notification", run: func(t *testing.T) {
			t.Helper()
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			require.NoError(t, database.SoftDeleteSession(t.Context(), "session"))
			versions, revision, err := cache.Fill.RecheckSourceVersions(t.Context(), []usageSourceVersion{{SessionID: "session"}})
			require.NoError(t, err)
			require.Empty(t, versions)

			otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
			require.NoError(t, err)
			other := New(otherCore)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			_, err = other.RestoreSession(t.Context(), "session")
			require.NoError(t, err)
			got, err := other.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			require.Equal(t, 100, got.Totals.InputTokens)
			zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
			require.NoError(t, err)
			require.Greater(t, zone.revision.Int64, revision)
			// Resume the deletion batch after its archive recheck, once the other
			// handle has restored the session and advanced coverage past the restore.
			require.NoError(t, cache.Fill.deleteNotificationSessions([]string{"session"}, revision, 0))
			assert.Zero(t, usageCacheCount(t, cache, "usage_cached_sessions"), "the stale notification must delete cached facts before reads repair them")
			for range 2 {
				got, err = database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.Equal(t, 100, got.Totals.InputTokens)
			}
		}},
		{name: "foreground", run: func(t *testing.T) {
			t.Helper()
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			// A source timestamp ahead of the clock keeps the fingerprint
			// unchanged through trash and restore.
			_, err := database.Writer().ExecContext(t.Context(), `UPDATE sessions SET file_mtime=? WHERE id='session'`, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
			require.NoError(t, err)
			filter := UsageFilter{Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			snapshot, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
			require.NoError(t, err)
			otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
			require.NoError(t, err)
			other := New(otherCore)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			require.NoError(t, database.SoftDeleteSession(t.Context(), "session"))
			cache.Fill.observer.afterExtract = func([]usageSourceVersion) {
				_, err := other.RestoreSession(t.Context(), "session")
				require.NoError(t, err)
				got, err := other.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				require.Equal(t, 100, got.Totals.InputTokens)
			}
			results, err := cache.Fill.fillSessionsDetached(t.Context(), snapshot.Versions)
			cache.Fill.observer.afterExtract = nil
			require.NoError(t, err)
			require.True(t, results["session"].Deleted, "resume the deletion captured before restore")
			assert.Zero(t, usageCacheCount(t, cache, "usage_cached_sessions"), "the foreground fill must apply its captured deletion")
			// The report must recover before any activity scan repairs facts.
			for range 2 {
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.Equal(t, 100, got.Totals.InputTokens)
			}
		}},
		{name: "sweep", run: func(t *testing.T) {
			t.Helper()
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			deleted, err := database.DeleteParserExcludedSessions(t.Context(), []string{"session"})
			require.NoError(t, err)
			require.Equal(t, 1, deleted)
			otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
			require.NoError(t, err)
			other := New(otherCore)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			cache.Fill.observer.beforeDeletionSweep = func() {
				// The sweep has captured the tombstone, but has yet to take the cache
				// writer. Another handle reimports and serves the same source first.
				seedJournaledUsage(t, other, "session")
				got, err := other.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				require.Equal(t, 100, got.Totals.InputTokens)
			}
			require.NoError(t, cache.sweepDeletionJournal(t.Context(), database))
			assert.Zero(t, usageCacheCount(t, cache, "usage_cached_sessions"), "the sweep must apply its captured tombstone")
			for range 2 {
				assertJournaledDailyUsageLegacy(t, database, filter)
			}
		}},
	} {
		t.Run(tc.name, tc.run)
	}
}

func TestUsageJournaledClaimSurvivingInstalls(t *testing.T) {
	for _, scenario := range []string{"backfill", "reused-id"} {
		t.Run(scenario, func(t *testing.T) {
			database := testDB(t)
			// Keep installs under test control: notifications can build another
			// timezone first and consume the row ID the replacement must reuse.
			database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			require.NoError(t, database.SoftDeleteSession(t.Context(), "session"))
			versions, revision, err := cache.Fill.RecheckSourceVersions(t.Context(), []usageSourceVersion{{SessionID: "session"}})
			require.NoError(t, err)
			require.Empty(t, versions)
			_, err = database.RestoreSession(t.Context(), "session")
			require.NoError(t, err)
			// Eviction forces fresh installations after the restore.
			_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs`)
			require.NoError(t, err)
			identity := UsageTimezoneIdentityFor(filter.Location(), nil)
			zone, err := readUsageZoneCoverage(t.Context(), cache.DB, identity.Key)
			require.NoError(t, err)
			if scenario == "backfill" {
				// A single batch must retain its own installs for the claim;
				// multiple batches get another complete verification afterward.
				snapshot, err := database.CaptureUsageQuery(t.Context(), filter, usageQueryKindActivity)
				require.NoError(t, err)
				// Publish a separate tombstone while the pass builds. Its final
				// sweep provides the boundary after installation, before claiming.
				var published, resumed atomic.Bool
				cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) {
					if published.CompareAndSwap(false, true) {
						coretest.InsertSession(t, database.DB, "tombstone", "project")
						require.NoError(t, database.DeleteSession(t.Context(), "tombstone"))
					}
				}
				cache.Fill.observer.beforeDeletionSweep = func() {
					if published.Load() && resumed.CompareAndSwap(false, true) {
						require.NoError(t, cache.Fill.deleteNotificationSessions([]string{"session"}, revision, 0))
					}
				}
				require.NoError(t, runCapturedUsageBackfill(t, database, snapshot, zone.installSeq))
				require.True(t, resumed.Load(), "resume the captured deletion after the pass installs restored usage")
				cache.Rollup.observer.beforeInstall = nil
				cache.Fill.observer.beforeDeletionSweep = nil
				after, err := readUsageZoneCoverage(t.Context(), cache.DB, identity.Key)
				require.NoError(t, err)
				require.True(t, after.revision.Valid)
				assert.Less(t, after.revision.Int64, snapshot.ChangeRevision, "a missing single-batch install must prevent the coverage claim")
			} else {
				zone, lost, window, err := cache.captureUsageZoneWindow(t.Context(), identity, filter, UsageQueryKindToken, false)
				require.NoError(t, err)
				databaseID, err := database.GetDatabaseID(t.Context())
				require.NoError(t, err)
				snapshot, refresh, ids, trusted, err := database.captureJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, databaseID, zone, lost, window)
				require.NoError(t, err)
				require.True(t, trusted)
				installs, _, err := cache.refreshJournaledUsageWindow(t.Context(), &snapshot, refresh, ids, func(string) {})
				require.NoError(t, err)
				required := installs["session"]
				require.Positive(t, required.ID)
				require.NoError(t, cache.Fill.deleteNotificationSessions([]string{"session"}, revision, 0))
				// A different session reuses the highest deleted SQLite row ID.
				seedJournaledUsage(t, database, "replacement")
				peer, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
				require.NoError(t, err)
				peer.Sessions = slices.DeleteFunc(peer.Sessions, func(s UsageQuerySession) bool { return s.ID != "replacement" })
				peer.Versions = slices.DeleteFunc(peer.Versions, func(v usageSourceVersion) bool { return v.SessionID != "replacement" })
				fills, err := cache.Fill.Ensure(t.Context(), peer.Versions, 0)
				require.NoError(t, err)
				built, _, err := cache.Rollup.Ensure(t.Context(), peer, fills, export.NewPricingResolver(peer.PricingRows))
				require.NoError(t, err)
				require.Equal(t, required.ID, built["replacement"].ID)
				require.NotEqual(t, required.InstallRevision, built["replacement"].InstallRevision)
				require.NoError(t, cache.claimUsageZone(t.Context(), identity, zone, snapshot.ChangeRevision, snapshot.PricingIdentity, installs))
			}
			wantTokens := 100
			if scenario == "reused-id" {
				wantTokens = 200
			}
			for range 2 {
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.Equal(t, wantTokens, got.Totals.InputTokens)
			}
		})
	}
}

func TestUsageJournaledBackfillClaimChecksEarlierBatch(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	for i := range usageCacheBackfillBatchSize + 1 {
		seedJournaledUsage(t, database, fmt.Sprintf("session-%03d", i))
	}
	require.NoError(t, database.SoftDeleteSession(t.Context(), "session-000"))
	filter := UsageFilter{Timezone: "UTC"}
	databaseID, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), databaseID)
	require.NoError(t, err)
	_, revision, err := cache.Fill.RecheckSourceVersions(t.Context(), []usageSourceVersion{{SessionID: "session-000"}})
	require.NoError(t, err)
	_, err = database.RestoreSession(t.Context(), "session-000")
	require.NoError(t, err)
	snapshot, err := database.CaptureUsageQuery(t.Context(), filter, usageQueryKindActivity)
	require.NoError(t, err)
	identity := UsageTimezoneIdentityFor(filter.Location(), nil)
	zone, err := readUsageZoneCoverage(t.Context(), cache.DB, identity.Key)
	require.NoError(t, err)
	activity, err := database.UsageBackfillActivity(t.Context())
	require.NoError(t, err)
	orderUsageBackfillSnapshot(&snapshot, activity)
	firstID := snapshot.Versions[0].SessionID
	require.Equal(t, "session-000", firstID)
	lastID := fmt.Sprintf("session-%03d", usageCacheBackfillBatchSize)
	var published atomic.Bool
	cache.Rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
		if slices.ContainsFunc(builds, func(build usageRollupBuild) bool { return build.SessionID == lastID }) && published.CompareAndSwap(false, true) {
			coretest.InsertSession(t, database.DB, "tombstone", "project")
			require.NoError(t, database.DeleteSession(t.Context(), "tombstone"))
		}
	}
	var resumed atomic.Bool
	cache.Fill.observer.beforeDeletionSweep = func() {
		var installed int
		err := cache.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs i
			JOIN usage_rollup_timezones z ON z.id = i.timezone_id WHERE z.timezone_key = ?`, identity.Key).Scan(&installed)
		require.NoError(t, err)
		if installed == usageCacheBackfillBatchSize+1 && resumed.CompareAndSwap(false, true) {
			require.NoError(t, cache.Fill.deleteNotificationSessions([]string{firstID}, revision, 0))
		}
	}
	require.NoError(t, runCapturedUsageBackfill(t, database, snapshot, zone.installSeq))
	cache.Rollup.observer.beforeInstall = nil
	cache.Fill.observer.beforeDeletionSweep = nil
	require.True(t, resumed.Load(), "resume the deletion after every batch installs")
	after, err := readUsageZoneCoverage(t.Context(), cache.DB, identity.Key)
	require.NoError(t, err)
	assert.False(t, after.revision.Valid, "a missing first-batch install must prevent the coverage claim")
	got, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 100*(usageCacheBackfillBatchSize+1), got.Totals.InputTokens)
}

// holdUsageCacheWriter keeps the cache locked for writing. The cache's own writer
// gives up on the lock after 50 ms instead of the usual 5 seconds.
func holdUsageCacheWriter(t *testing.T, cache *UsageCache) {
	t.Helper()
	_, err := cache.writer.ExecContext(t.Context(), `PRAGMA busy_timeout=50`)
	require.NoError(t, err)
	conn, err := cache.DB.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `BEGIN IMMEDIATE`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := conn.ExecContext(context.WithoutCancel(t.Context()), `ROLLBACK`)
		require.NoError(t, err)
	})
}

func TestUsageJournaledEmptyNewTimezoneWhileCacheWriterBusy(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	cache := warmJournaledUsage(t, database, UsageFilter{Timezone: "UTC"})
	holdUsageCacheWriter(t, cache)
	got, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "America/New_York", From: "2026-09-01", To: "2026-09-01"})
	require.NoError(t, err, "an empty report in a new timezone needs no cache write")
	assert.Empty(t, got.Daily)
	assert.Zero(t, got.Totals.InputTokens)
}

func TestUsageJournaledClaimFailureWhileCacheWriterBusy(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	seedJournaledUsage(t, database, "unchanged")
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	identity := UsageTimezoneIdentityFor(filter.Location(), nil)
	before, err := readUsageZoneCoverage(t.Context(), cache.DB, identity.Key)
	require.NoError(t, err)
	// Rename and restore the project so the journal advances while the fields
	// baked into daily totals still match. Only the coverage claim needs a write.
	_, err = database.Writer().ExecContext(t.Context(), `UPDATE sessions SET project = 'renamed' WHERE id = 'session'`)
	require.NoError(t, err)
	_, err = database.Writer().ExecContext(t.Context(), `UPDATE sessions SET project = 'project' WHERE id = 'session'`)
	require.NoError(t, err)
	holdUsageCacheWriter(t, cache)
	got, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err, "a failed coverage claim must leave valid report data readable")
	assert.Equal(t, 200, got.Totals.InputTokens)
	counts, err := database.GetUsageSessionCounts(t.Context(), UsageFilter{Timezone: "UTC", Project: "project"})
	require.NoError(t, err)
	assert.Equal(t, 2, counts.Total)
	after, err := readUsageZoneCoverage(t.Context(), cache.DB, identity.Key)
	require.NoError(t, err)
	assert.Equal(t, before.revision, after.revision, "a failed claim must leave coverage unchanged")
}

func TestUsageJournaledRefreshDiagnostics(t *testing.T) {
	database := testDB(t)
	// Leave the row rebuild to the foreground refresh measured below.
	database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{Timezone: "UTC"}
	warmJournaledUsage(t, database, filter)
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "session", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-10T23:31:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":50}`)}}))
	prepared, err := database.prepareUsageWindow(t.Context(), filter, UsageQueryKindToken, false, true, nil)
	require.NoError(t, err)
	require.True(t, prepared.journaled)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	prepared.timings.logIfSlow(time.Now().Add(-usageRollupSlowRequestThreshold))
	assert.Contains(t, output.String(), "1 candidate sessions; built 1 daily rows")
}

func TestUsageJournaledPartialRefresh(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	for i := range usageFillInstallBatchSize + 4 {
		seedJournaledUsage(t, database, fmt.Sprintf("session-%03d", i))
	}
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	_, err := database.Writer().ExecContext(t.Context(), `UPDATE sessions SET local_modified_at=?`, time.Now().UTC().Format(time.RFC3339Nano))
	require.NoError(t, err)
	var extracted atomic.Int64
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		for _, version := range versions {
			assert.Equal(t, "session-000", version.SessionID, "only the appended session needs extraction")
		}
		extracted.Add(int64(len(versions)))
	}
	assertJournaledUsageLegacy(t, database, filter)
	assert.Zero(t, extracted.Load())
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "session-000", Ordinal: 1, Role: "assistant", Model: "journal-model", Timestamp: "2026-08-10T23:31:00Z", TokenUsage: []byte(`{"input_tokens":9}`)}}))
	assertJournaledUsageLegacy(t, database, filter)
	assert.EqualValues(t, 1, extracted.Load())
}

func TestUsageJournaledForeignInstall(t *testing.T) {
	for _, name := range []string{"newer install revision", "lost install"} {
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			if name == "lost install" {
				filter.From = "2026-08-11"
				filter.To = filter.From
			}
			prepared, err := database.prepareUsageWindow(t.Context(), filter, UsageQueryKindToken, false, true, nil)
			require.NoError(t, err)
			require.True(t, prepared.journaled)
			if name == "lost install" {
				_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id='session'`)
				require.NoError(t, err)
			} else {
				_, err = database.Writer().ExecContext(t.Context(), `UPDATE sessions SET project='moved' WHERE id='session'`)
				require.NoError(t, err)
				require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", replacementUsageMessages900Tokens()))
				snapshot, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
				require.NoError(t, err)
				fills, err := cache.Fill.Ensure(t.Context(), snapshot.Versions, 0)
				require.NoError(t, err)
				_, _, err = cache.Rollup.Ensure(t.Context(), snapshot, fills, export.NewPricingResolver(snapshot.PricingRows))
				require.NoError(t, err)
			}
			_, err = cache.UsageRollupQuery(t.Context(), prepared, filter, export.NewPricingResolver(prepared.Snapshot.PricingRows), 0)
			if name == "lost install" {
				var missing *usageCacheMissingSessionError
				require.ErrorAs(t, err, &missing)
				assert.Equal(t, "session", missing.SessionID)
			} else {
				require.ErrorIs(t, err, errUsageCacheSourceChanged)
				assertJournaledUsageLegacy(t, database, filter)
			}
		})
	}
}

func TestUsageJournaledNotificationCapturesNewerMetadata(t *testing.T) {
	for _, kind := range []usageQueryKind{UsageQueryKindToken, usageQueryKindDayTotals} {
		for _, field := range []string{"started_at", "agent"} {
			t.Run(fmt.Sprintf("%d/%s", kind, field), func(t *testing.T) {
				database := testDB(t)
				seedJournaledUsage(t, database, "session")
				// Untimed session usage is assigned to the session's start day.
				require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", []db.UsageEvent{{Source: "session", Model: "session-model", InputTokens: 300}}))
				filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
				cache := warmJournaledUsage(t, database, filter)
				captured, err := database.captureUsageSessions(t.Context(), []string{"session"})
				require.NoError(t, err)
				fills, err := cache.Fill.Ensure(t.Context(), captured.Versions, 0)
				require.NoError(t, err)
				prepared, err := database.prepareUsageWindow(t.Context(), filter, kind, false, true, nil)
				require.NoError(t, err)
				require.True(t, prepared.journaled)
				require.Equal(t, captured.ChangeRevision, prepared.Snapshot.ChangeRevision)
				session, err := database.GetSession(t.Context(), "session")
				require.NoError(t, err)
				require.NotNil(t, session)
				if field == "started_at" {
					session.StartedAt = new("2026-08-11T09:00:00Z")
				} else {
					session.Agent = "claude"
				}
				require.NoError(t, database.UpsertSession(t.Context(), *session))
				metadata, err := database.captureUsageSessions(t.Context(), []string{"session"})
				require.NoError(t, err)
				require.Greater(t, metadata.ChangeRevision, captured.ChangeRevision)
				// Resume a notification after its fact capture, using the newer
				// metadata refreshUsageRollups reads now.
				database.usageBackfillMu.Lock()
				database.usageBackfillEnabled = true
				database.usageBackfillMu.Unlock()
				database.refreshUsageRollups(t.Context(), cache, fills)
				var installedRevision int64
				var agent, startedAt string
				require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT source_change_revision, baked_agent, baked_started_at FROM usage_rollup_installs WHERE session_id='session'`).Scan(&installedRevision, &agent, &startedAt))
				assert.Equal(t, metadata.ChangeRevision, installedRevision)
				require.Equal(t, session.Agent, agent)
				require.Equal(t, *session.StartedAt, startedAt)
				_, err = cache.UsageRollupQuery(t.Context(), prepared, filter, export.NewPricingResolver(prepared.Snapshot.PricingRows), 0)
				require.ErrorIs(t, err, errUsageCacheSourceChanged)
				assertJournaledUsageLegacy(t, database, filter)
			})
		}
	}
}

func TestUsageJournaledOlderRollupRepaired(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	old, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	fills, err := cache.Fill.Ensure(t.Context(), old.Versions, 0)
	require.NoError(t, err)
	held, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var once atomic.Bool
	// Force a rebuild with the old archive metadata.
	_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id='session'`)
	require.NoError(t, err)
	cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) {
		if once.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
	}
	done := make(chan error, 1)
	t.Cleanup(func() { unblock(); <-done })
	go func() {
		_, _, err := cache.Rollup.Ensure(t.Context(), old, fills, export.NewPricingResolver(old.PricingRows))
		done <- err
		close(done)
	}()
	<-held
	otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
	require.NoError(t, err)
	other := New(otherCore)
	session, err := other.GetSession(t.Context(), "session")
	require.NoError(t, err)
	require.NotNil(t, session)
	session.Agent = "claude"
	require.NoError(t, other.UpsertSession(t.Context(), *session))
	// A second handle owns its own coordinator, so its newer build and claim
	// finish before the older build installs.
	_, err = other.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.NoError(t, other.Close())
	var newerInstallID, newerRevision int64
	var newerAgent string
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT id, source_change_revision, baked_agent FROM usage_rollup_installs WHERE session_id='session'`).Scan(&newerInstallID, &newerRevision, &newerAgent))
	require.Greater(t, newerRevision, old.ChangeRevision)
	require.Equal(t, "claude", newerAgent)
	// Replacing this surviving install must rewind coverage too. The delayed
	// peer-invalidation case instead inserts after the old install is evicted.
	unblock()
	require.NoError(t, <-done)
	var replacedInstallID int64
	var replacedAgent string
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT id, baked_agent FROM usage_rollup_installs WHERE session_id='session'`).Scan(&replacedInstallID, &replacedAgent))
	assert.Equal(t, newerInstallID, replacedInstallID)
	assert.Equal(t, "codex", replacedAgent)
	coverage, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
	require.NoError(t, err)
	require.True(t, coverage.revision.Valid)
	assert.LessOrEqual(t, coverage.revision.Int64, old.ChangeRevision, "replay changes after the older snapshot")
	filter.Agent = "claude"
	assertJournaledUsageLegacy(t, database, filter)
}

func TestUsageJournaledPassUsesCapturedPrices(t *testing.T) {
	for _, revert := range []bool{false, true} {
		t.Run(strconv.FormatBool(revert), func(t *testing.T) {
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}}}))
			// The captured catalog predates both updates, including a rate revert.
			_, err := database.Writer().ExecContext(t.Context(), `UPDATE model_pricing SET updated_at='2026-08-01T00:00:00Z' WHERE model_pattern='journal-model'`)
			require.NoError(t, err)
			filter := UsageFilter{Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)
			_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs`)
			require.NoError(t, err)
			snapshot, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
			require.NoError(t, err)
			// The archive now has different prices before the pass starts building.
			require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 2_000_000}}}))
			var once atomic.Bool
			cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) {
				if once.CompareAndSwap(false, true) {
					if revert {
						require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}}}))
					}
				}
			}
			zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
			require.NoError(t, err)
			require.NoError(t, runCapturedUsageBackfill(t, database, snapshot, zone.installSeq))
			require.True(t, once.Load(), "the pass must build before the catalog can revert")
			var capturedCost int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT SUM(d.estimated_cost_microdollars)
                FROM usage_daily_rollups d JOIN usage_rollup_installs i ON i.id=d.rollup_install_id
                WHERE i.session_id='session' AND i.timezone_id=?`, zone.id).Scan(&capturedCost))
			assert.EqualValues(t, 100, capturedCost)
			_, ok, err := database.prepareJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, func(string) {})
			require.NoError(t, err)
			assert.False(t, ok, "a catalog change invalidates the captured pass, even when rates revert")
			require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
			assertJournaledUsageLegacy(t, database, filter)
			got, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			wantCost := int64(200)
			if revert {
				wantCost = 100
			}
			assert.Equal(t, wantCost, got.Totals.TotalCost.Microdollars)
		})
	}
}

func TestUsageJournaledPassRejectsForeignCatalog(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	snapshot, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	// Rebuild an evicted install without advancing the zone claim. The pass
	// captures an install sequence newer than that claim's boundary.
	_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs`)
	require.NoError(t, err)
	fills, err := cache.Fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	_, _, err = cache.Rollup.Ensure(t.Context(), snapshot, fills, export.NewPricingResolver(snapshot.PricingRows))
	require.NoError(t, err)
	zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
	require.NoError(t, err)
	otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
	require.NoError(t, err)
	other := New(otherCore)
	other.SetCustomPricing(map[string]config.CustomModelRate{"journal-model": {InputMicrodollarsPerMTok: 3_000_000}})
	// Install the peer's catalog without making its own zone claim, so the
	// old pass still matches the compare-and-set and must hit the catalog guard.
	foreign, err := other.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	peerCache, err := other.UsageCache.Generation(t.Context(), foreign.DatabaseID)
	require.NoError(t, err)
	peerFills, err := peerCache.Fill.Ensure(t.Context(), foreign.Versions, 0)
	require.NoError(t, err)
	_, _, err = peerCache.Rollup.Ensure(t.Context(), foreign, peerFills, export.NewPricingResolver(foreign.PricingRows))
	require.NoError(t, err)
	require.NoError(t, other.Close())
	// The old pass reuses its captured catalog; a foreign install after its
	// start prevents that pass from recording a catalog claim.
	identity := UsageTimezoneIdentityFor(filter.Location(), nil)
	catalog, err := usagePricingIdentity(snapshot.PricingRows)
	require.NoError(t, err)
	var beforePricing string
	var beforeInstallRevision int64
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT change_pricing, change_install_revision FROM usage_rollup_timezones WHERE timezone_key=?`, identity.Key).Scan(&beforePricing, &beforeInstallRevision))
	require.NotEqual(t, zone.installSeq, beforeInstallRevision, "an old pass would move the claim boundary")
	var foreignInstalls int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE timezone_id=? AND install_revision>=? AND source_pricing<>?`, zone.id, zone.installSeq, catalog).Scan(&foreignInstalls))
	require.Positive(t, foreignInstalls)
	require.NoError(t, cache.claimUsageZone(t.Context(), identity, zone, snapshot.ChangeRevision, catalog, nil))
	var afterPricing string
	var afterInstallRevision int64
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT change_pricing, change_install_revision FROM usage_rollup_timezones WHERE timezone_key=?`, identity.Key).Scan(&afterPricing, &afterInstallRevision))
	assert.Equal(t, beforePricing, afterPricing)
	assert.Equal(t, beforeInstallRevision, afterInstallRevision)
	_, ok, err := database.prepareJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, func(string) {})
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	assertJournaledUsageLegacy(t, database, filter)
}

func TestUsageJournaledMemoSeparatesTotalsFromTop(t *testing.T) {
	t.Run("metadata", func(t *testing.T) {
		database := New(dailyUsageFixture.Open(t))
		filter := UsageFilter{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"}
		warmJournaledUsage(t, database, filter)
		var reads atomic.Int64
		database.UsageCache.usageWindowObserver.afterRead = func(journaled bool) {
			assert.True(t, journaled, "unfiltered rankings must consume the journaled window")
			reads.Add(1)
		}
		want, err := database.getTopSessionsByCostLegacy(t.Context(), filter, 3)
		require.NoError(t, err)
		got, err := database.GetTopSessionsByCost(t.Context(), filter, 3)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.EqualValues(t, 1, reads.Load())
	})
	t.Run("top first", func(t *testing.T) {
		database := New(dailyUsageFixture.Open(t))
		filter := UsageFilter{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC", Agent: "claude"}
		warmJournaledUsage(t, database, filter)
		var prepares, reads atomic.Int64
		database.UsageCache.usageWindowObserver.afterRead = func(journaled bool) {
			assert.True(t, journaled, "rankings and daily totals must use the journaled window")
			reads.Add(1)
		}
		database.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
		ctx := WithUsageWindowMemo(t.Context())
		readTop := func() {
			want, err := database.getTopSessionsByCostLegacy(t.Context(), filter, 3)
			require.NoError(t, err)
			got, err := database.GetTopSessionsByCost(ctx, filter, 3)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
		readTop()
		want, err := database.GetDailyUsageLegacy(t.Context(), filter)
		require.NoError(t, err)
		got, err := database.GetDailyUsageUncached(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		readTop()
		assert.EqualValues(t, 2, prepares.Load(), "totals and Top sessions use separate memo entries")
		assert.EqualValues(t, 3, reads.Load())
	})
}

func TestUsageJournaledDelayedBuildAfterPeerInvalidation(t *testing.T) {
	for _, consumer := range []string{"daily", "matching", "pass"} {
		t.Run(consumer, func(t *testing.T) {
			database := testDB(t)
			// Filling the sibling removes the original's rows and queues their
			// rebuild. On a slow machine, it finishes before the test looks.
			database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
			seedUsageSnapshotSession(t, database, "original", "project-a", "2026-08-10T09:00:00Z", 0, 10, "model-a")
			require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "original", []db.UsageEvent{{Source: "session", Model: "unique-model", InputTokens: 100}}))
			filter := UsageFilter{From: "2026-08-11", To: "2026-08-11", Timezone: "UTC", SkipSessionCounts: true}
			cache := warmJournaledUsage(t, database, filter)
			// A request or pass retains this metadata while newer reads catch up.
			delayed, err := database.CaptureUsageQuery(t.Context(), UsageFilter{Timezone: "UTC"}, UsageQueryKindToken)
			require.NoError(t, err)
			fills, err := cache.Fill.Ensure(t.Context(), delayed.Versions, 0)
			require.NoError(t, err)
			resume := func() {
				_, _, err := cache.Rollup.Ensure(t.Context(), delayed, fills, export.NewPricingResolver(delayed.PricingRows))
				require.NoError(t, err)
			}
			if consumer == "pass" {
				zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(delayed.location, nil).Key)
				require.NoError(t, err)
				_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id='original'`)
				require.NoError(t, err)
				held, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				var once atomic.Bool
				cache.Rollup.observer.beforeEnsure = func() {
					if once.CompareAndSwap(false, true) {
						close(held)
						<-release
					}
				}
				locations, zones := capturedUsageBackfillCoverage(t, database, delayed, zone.installSeq)
				done := make(chan error, 1)
				t.Cleanup(func() { unblock(); <-done })
				go func() {
					done <- database.runUsageCacheBackfillWithCoverage(t.Context(), time.Now(), delayed, zone.installSeq, locations, zones)
					close(done)
				}()
				<-held
				resume = func() { unblock(); require.NoError(t, <-done) }
			}
			_, err = database.Writer().ExecContext(t.Context(), `UPDATE sessions SET started_at='2026-08-11T09:00:00Z' WHERE id='original'`)
			require.NoError(t, err)
			first, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			require.Equal(t, 100, first.Totals.InputTokens)
			seedUsageSnapshotSession(t, database, "sibling", "project-b", "2026-08-10T10:00:00Z", 0, 20, "model-a")
			sibling, err := database.CaptureUsageQuery(t.Context(), UsageFilter{Timezone: "UTC"}, UsageQueryKindToken)
			require.NoError(t, err)
			_, err = cache.Fill.Ensure(t.Context(), sibling.Versions, 0)
			require.NoError(t, err)
			var remaining int
			require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id='original'`).Scan(&remaining))
			require.Zero(t, remaining)
			resume()
			coverage, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
			require.NoError(t, err)
			require.True(t, coverage.revision.Valid)
			assert.LessOrEqual(t, coverage.revision.Int64, delayed.ChangeRevision, "replay changes after the delayed snapshot")
			// Each consumer must repair the date without another consumer warming it.
			for range 2 {
				switch consumer {
				case "daily", "pass":
					got, err := database.GetDailyUsage(t.Context(), filter)
					require.NoError(t, err)
					assert.Equal(t, 100, got.Totals.InputTokens)
				case "matching":
					prepared, err := database.prepareUsageWindow(t.Context(), filter, UsageQueryKindToken, false, true, nil)
					require.NoError(t, err)
					require.True(t, prepared.journaled)
					facts, err := cache.UsageRollupQuery(t.Context(), prepared, filter, export.NewPricingResolver(prepared.Snapshot.PricingRows), 0)
					require.NoError(t, err)
					require.Len(t, facts.Groups, 1)
					assert.EqualValues(t, 100, facts.Groups[0].InputTokens)
					got, err := database.GetUsageMatchingSessionCount(t.Context(), filter)
					require.NoError(t, err)
					assert.Equal(t, 1, got)
				}
			}
		})
	}
}

func TestUsageJournaledConcurrentWriter(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", SkipSessionCounts: true}
	cache := warmJournaledUsage(t, database, filter)
	other, err := db.OpenIsolatedContext(t.Context(), database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	var journaled atomic.Int64
	database.UsageCache.usageWindowObserver.afterRead = func(fast bool) {
		if fast {
			journaled.Add(1)
		}
	}
	writes, results, done := make(chan int), make(chan error), make(chan struct{})
	go func() {
		defer close(done)
		for ordinal := range writes {
			err := other.InsertMessages(t.Context(), []db.Message{{SessionID: "session", Ordinal: ordinal, Role: "assistant", Timestamp: "2026-08-10T23:31:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":1}`)}})
			if err == nil {
				// Exercise the daemon's normal notification fill and rollup
				// refresh while the foreground request prepares and reads.
				cache.Fill.processNotificationBatch(map[string]bool{"session": true}, false)
			}
			results <- err
		}
	}()
	t.Cleanup(func() { close(writes); <-done })
	for ordinal := 1; ordinal <= 10; ordinal++ {
		writes <- ordinal
		got, err := database.GetDailyUsageUncached(t.Context(), filter)
		writeErr := <-results
		require.NoError(t, err)
		require.NoError(t, writeErr)
		assert.GreaterOrEqual(t, got.Totals.InputTokens, 99+ordinal)
		assert.LessOrEqual(t, got.Totals.InputTokens, 100+ordinal)
		before := journaled.Load()
		warm, err := database.GetDailyUsageUncached(t.Context(), filter)
		require.NoError(t, err)
		assert.Equal(t, 100+ordinal, warm.Totals.InputTokens)
		assert.Equal(t, before+1, journaled.Load(), "a completed notification must leave a journaled warm read")
	}
	got, err := database.GetDailyUsageUncached(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 110, got.Totals.InputTokens)
}

func TestUsageJournaledConcurrentWriterInstallConflicts(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	for i := range 29 {
		seedJournaledUsage(t, database, fmt.Sprintf("session-%02d", i))
	}
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", SkipSessionCounts: true}
	warmJournaledUsage(t, database, filter)
	otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
	require.NoError(t, err)
	other := New(otherCore)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	// Hold three readers on the warm revision before any write. A fill
	// started after the first write can extract the second write's facts
	// under the first revision. A reader prepared at that revision then
	// sees a matching install and needn't retry.
	var ready, readers sync.WaitGroup
	ready.Add(3)
	installed := make(chan struct{})
	for reader := range 7 {
		readers.Go(func() {
			filter := filter
			reads := 0
			if reader < 3 {
				signal := sync.OnceFunc(ready.Done)
				defer signal() // Release the writer if preparation fails.
				filter.Progress = func(phase string) {
					if phase == "Reading cached daily totals" {
						reads++
						signal()
						<-installed
					}
				}
			}
			for i := range 10 {
				got, err := database.GetDailyUsageUncached(t.Context(), filter)
				if err != nil {
					assert.Failf(t, "usage read failed", "reader %d: %v", reader, err)
					return
				}
				if reader < 3 && i == 0 {
					assert.GreaterOrEqual(t, reads, 2, "reader %d must recapture its displaced install", reader)
					assert.Equal(t, 3003, got.Totals.InputTokens, "reader %d must see all three writes", reader)
					continue
				}
				assert.GreaterOrEqual(t, got.Totals.InputTokens, 3000)
				assert.LessOrEqual(t, got.Totals.InputTokens, 3003)
			}
		})
	}
	ready.Wait()
	for ordinal := 1; ordinal <= 3; ordinal++ {
		err := other.InsertMessages(t.Context(), []db.Message{{SessionID: "session", Ordinal: ordinal, Role: "assistant", Timestamp: "2026-08-10T23:31:00Z", Model: "journal-model", TokenUsage: []byte(`{"input_tokens":1}`)}})
		if err != nil {
			assert.Failf(t, "message insert failed", "ordinal %d: %v", ordinal, err)
			break
		}
		_, err = other.GetDailyUsageUncached(t.Context(), UsageFilter{Timezone: "UTC", SkipSessionCounts: true})
		if err != nil {
			assert.Failf(t, "usage install failed", "ordinal %d: %v", ordinal, err)
			break
		}
	}
	close(installed)
	readers.Wait()
	got, err := database.GetDailyUsageUncached(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 3003, got.Totals.InputTokens)
}

func TestUsageJournaledUntrustedReadsSharePass(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	_, err := cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones SET change_revision=NULL`)
	require.NoError(t, err)
	_, err = cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs`)
	require.NoError(t, err)
	held, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var once atomic.Bool
	cache.Rollup.observer.beforeEnsure = func() {
		if once.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
	}
	var starts atomic.Int64
	database.SetUsageCacheBackfillStarted(func() { starts.Add(1) })
	t.Cleanup(func() { unblock(); database.StopUsageCacheBackfill() })
	_, trusted, err := database.prepareJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, func(string) {})
	require.NoError(t, err)
	assert.False(t, trusted)
	require.EqualValues(t, 1, starts.Load())
	<-held
	for range 10 {
		_, trusted, err := database.prepareJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, func(string) {})
		require.NoError(t, err)
		assert.False(t, trusted)
	}
	unblock()
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	for range 2 {
		prepared, trusted, err := database.prepareJournaledUsageWindow(t.Context(), filter, UsageQueryKindToken, false, func(string) {})
		require.NoError(t, err)
		assert.True(t, trusted)
		assert.True(t, prepared.journaled)
	}
	assert.EqualValues(t, 1, starts.Load())
}

func TestUsageJournaledDefaultZoneRewarmOutsideRetained(t *testing.T) {
	// Model a platform whose resolved report zone differs from time.Local.
	local, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	if UsageTimezoneIdentityFor(local, nil).Key == UsageTimezoneIdentityFor(nil, nil).Key {
		local, err = time.LoadLocation("Europe/Berlin")
		require.NoError(t, err)
	}
	setUsageLocalLocation(t, local)
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	require.NoError(t, database.UpsertModelPricingContext(t.Context(), []db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}}}))
	got, err := database.GetDailyUsage(t.Context(), UsageFilter{})
	require.NoError(t, err)
	require.EqualValues(t, 100, got.Totals.TotalCost.Microdollars)
	// Nine newer explicit zones push the default outside the retention limit.
	for _, zone := range []string{"Pacific/Honolulu", "America/Anchorage", "America/Los_Angeles", "America/Denver", "America/Chicago", "America/New_York", "Europe/London", "Europe/Paris", "Asia/Tokyo"} {
		_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: zone})
		require.NoError(t, err)
	}
	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	t.Cleanup(database.StopUsageCacheBackfill)
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	var starts atomic.Int64
	database.SetUsageCacheBackfillStarted(func() { starts.Add(1) })
	otherCore, err := db.OpenIsolatedContext(t.Context(), database.Path())
	require.NoError(t, err)
	other := New(otherCore)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	require.NoError(t, other.UpsertModelPricingContext(t.Context(), []db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 2_000_000}}}))
	got, err = database.GetDailyUsage(t.Context(), UsageFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 200, got.Totals.TotalCost.Microdollars)
	require.EqualValues(t, 1, starts.Load(), "the default zone always belongs to the coverage pass")
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	_, trusted, err := database.prepareJournaledUsageWindow(t.Context(), UsageFilter{}, UsageQueryKindToken, false, nil)
	require.NoError(t, err)
	assert.True(t, trusted, "the next default-zone read must reuse journaled coverage")
}

func TestUsageJournaledUnretainedZoneBoundsPasses(t *testing.T) {
	setUsageLocalLocation(t, time.UTC)
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	zones := []string{"Pacific/Honolulu", "America/Anchorage", "America/Los_Angeles", "America/Denver", "America/Chicago", "America/New_York", "Europe/London", "Europe/Paris", "Asia/Tokyo", "Australia/Sydney"}
	for _, zone := range zones {
		got, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: zone})
		require.NoError(t, err)
		require.Equal(t, 100, got.Totals.InputTokens)
	}
	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	t.Cleanup(database.StopUsageCacheBackfill)
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	var starts atomic.Int64
	database.SetUsageCacheBackfillStarted(func() { starts.Add(1) })
	// This zone is older than the eight explicit zones retained by a pass.
	// Preparation itself doesn't refresh recency; serving the fallback does.
	for range 3 {
		_, trusted, err := database.prepareJournaledUsageWindow(t.Context(), UsageFilter{Timezone: zones[0]}, UsageQueryKindToken, false, func(string) {})
		require.NoError(t, err)
		assert.False(t, trusted)
		require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	}
	assert.Zero(t, starts.Load(), "an unretained zone cannot gain coverage from a pass")
}

func TestUsageJournaledWarmSevenDaysReuseInstalledTotals(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-05", To: "2026-08-11", Timezone: "UTC", SkipSessionCounts: true}
	cache := warmJournaledUsage(t, database, filter)
	want, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, 100, want.Totals.InputTokens)
	var fills, builds, reads atomic.Int64
	cache.Fill.observer.beforeInstall = func([]usageSourceVersion) { fills.Add(1) }
	cache.Rollup.observer.beforeEnsure = func() { builds.Add(1) }
	database.UsageCache.usageWindowObserver.afterRead = func(journaled bool) {
		assert.True(t, journaled, "warm reads must skip archive discovery and fact checks")
		reads.Add(1)
	}
	holdUsageCacheWriter(t, cache)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for range 5 {
		got, err := database.GetDailyUsageUncached(ctx, filter)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	assert.EqualValues(t, 5, reads.Load(), "every warm report must read the journaled window")
	assert.Zero(t, fills.Load(), "warm reads must reuse cached facts")
	assert.Zero(t, builds.Load(), "warm reads must reuse installed daily totals")
}

// TestUsageJournaledRepricesSavedZeroCostGemini4AfterUpgrade proves that saved
// zero-cost SQLite rollups written under the previous zone pricing identity for
// bare gemini-4-neon and decorated Gemini 4 display names reprice with an
// unchanged catalog during both usage reads and startup backfill, even when
// GenAI Prices lacks matching rates, without rebuilding unrelated sessions.
func TestUsageJournaledRepricesSavedZeroCostGemini4AfterUpgrade(t *testing.T) {
	for _, mode := range []string{"usage read", "startup backfill"} {
		t.Run(mode, func(t *testing.T) {
			database := testDB(t)
			// Seed a GenAI Prices document that lacks Gemini 4, alongside
			// competing provider-qualified LiteLLM rows for gemini-4-neon.
			noGemini4GenAI := []byte(`[{
				"id": "openai",
				"name": "OpenAI",
				"api_pattern": "https://example.invalid",
				"model_match": {"starts_with": "gpt-"},
				"models": [{
					"id": "gpt-placeholder",
					"match": {"equals": "gpt-placeholder"},
					"prices": {"input_mtok": 1, "output_mtok": 2}
				}]
			}]`)
			parsedGenAI, err := pricingpkg.ParseGenAIPrices(noGemini4GenAI)
			require.NoError(t, err)
			require.NoError(t, database.UpsertGenAIPricing(t.Context(), db.GenAIPricingDocument{
				Version: parsedGenAI.Version(),
				Source:  GenAIPricingSourceFetched,
				Data:    noGemini4GenAI,
			}))
			require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
				{ModelPattern: "unrelated-model", InputPerMTok: money.MustParseDollars("1")},
				{ModelPattern: "gemini/gemini-4-neon", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"), CacheReadPerMTok: money.MustParseDollars("0.15")},
				{ModelPattern: "vertex_ai/gemini-4-neon", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"), CacheReadPerMTok: money.MustParseDollars("0.15")},
				{ModelPattern: "github_copilot/gemini-4-neon", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"), CacheReadPerMTok: money.MustParseDollars("0.15")},
			}))

			coretest.InsertSession(t, database.DB, "unrelated", "project", func(s *db.Session) {
				s.Agent = "codex"
				s.StartedAt = new("2026-11-20T11:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "unrelated",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-11-20T11:00:00Z",
				Model:      "unrelated-model",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			coretest.InsertSession(t, database.DB, "bare-gemini4", "project", func(s *db.Session) {
				s.Agent = "gemini"
				s.StartedAt = new("2026-11-20T12:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "bare-gemini4",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-11-20T12:00:00Z",
				Model:      "gemini-4-neon",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			coretest.InsertSession(t, database.DB, "display-gemini4", "project", func(s *db.Session) {
				s.Agent = "antigravity-cli"
				s.StartedAt = new("2026-11-20T13:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "display-gemini4",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-11-20T13:00:00Z",
				Model:      "Gemini 4 Neon (High)",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			filter := UsageFilter{From: "2026-11-20", To: "2026-11-20", Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)

			var unrelatedRevision int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT install_revision FROM usage_rollup_installs WHERE session_id = 'unrelated'`,
			).Scan(&unrelatedRevision))

			// Compute the exact pre-upgrade per-session pricing hashes when
			// neither gemini-4-neon nor Gemini 4 Neon (High) resolved to any rate.
			unpricedIdentities := NewUsagePricingIdentities(export.NewPricingResolver([]export.EffectivePricingRow{{
				GenAI: parsedGenAI, GenAISource: export.PricingRowSourceFetched,
			}}))
			bareInputs, bareOldHash, err := unpricedIdentities.forInputs([]usagePricingInput{{
				ReportedModel: "gemini-4-neon", CanonicalModel: "gemini-4-neon",
			}})
			require.NoError(t, err)
			displayInputs, displayOldHash, err := unpricedIdentities.forInputs([]usagePricingInput{{
				ReportedModel: "Gemini 4 Neon (High)", CanonicalModel: "Gemini 4 Neon (High)",
			}})
			require.NoError(t, err)

			// Rewrite the warmed cache to the pre-upgrade state: same catalog
			// digest under the old zone pricing identity, real unpriced v1
			// per-session hashes, and saved $0 daily totals for both Gemini 4
			// sessions while keeping the unrelated session intact.
			currentPricing, err := database.UsagePricingDigest(t.Context())
			require.NoError(t, err)
			oldPricing := strings.TrimSuffix(currentPricing, "\x00"+usageZonePricingIdentityVersion)
			require.NotEqual(t, currentPricing, oldPricing)

			_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones SET change_pricing = ?`, oldPricing)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs SET source_pricing = ?`, oldPricing)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_rollup_installs
				SET pricing_inputs = ?, pricing_hash = ?
				WHERE session_id = 'bare-gemini4'`, bareInputs, bareOldHash)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_rollup_installs
				SET pricing_inputs = ?, pricing_hash = ?
				WHERE session_id = 'display-gemini4'`, displayInputs, displayOldHash)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_daily_rollups
				SET priced_model = reported_model,
				    matched_pattern = '',
				    rate_ok = 0,
				    estimated_cost_microdollars = 0,
				    savings_microdollars = 0
				WHERE reported_model IN ('gemini-4-neon', 'Gemini 4 Neon (High)')`)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_day_totals
				SET priced_model = reported_model,
				    estimated_cost_microdollars = 0,
				    savings_microdollars = 0
				WHERE reported_model IN ('gemini-4-neon', 'Gemini 4 Neon (High)')`)
			require.NoError(t, err)

			if mode == "usage read" {
				database.usageBackfillMu.Lock()
				database.usageBackfillEnabled = false
				database.usageBackfillMu.Unlock()
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 7_000_000, got.Totals.TotalCost.Microdollars)
			} else {
				require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
				t.Cleanup(database.StopUsageCacheBackfill)
				require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
				database.StopUsageCacheBackfill()
				zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
				require.NoError(t, err)
				assert.Equal(t, currentPricing, zone.pricing)
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 7_000_000, got.Totals.TotalCost.Microdollars)
			}

			var gotUnrelatedRevision int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT install_revision FROM usage_rollup_installs WHERE session_id = 'unrelated'`,
			).Scan(&gotUnrelatedRevision))
			assert.Equal(t, unrelatedRevision, gotUnrelatedRevision, "unrelated session must not rebuild")

			var storedInputs string
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT pricing_inputs FROM usage_rollup_installs WHERE session_id = 'bare-gemini4'`,
			).Scan(&storedInputs))
			assert.Contains(t, storedInputs, `"gemini/gemini-4-neon"`)
		})
	}
}

// TestUsageJournaledRepricesSavedZeroCostGemini31ProAfterUpgrade proves that
// saved zero-cost SQLite rollups written under the previous zone pricing
// identity for bare gemini-3.1-pro and Gemini 3.1 Pro display names reprice
// against gemini-3.1-pro-preview with an unchanged catalog during both usage
// reads and startup backfill, without rebuilding unrelated sessions.
func TestUsageJournaledRepricesSavedZeroCostGemini31ProAfterUpgrade(t *testing.T) {
	for _, mode := range []string{"usage read", "startup backfill"} {
		t.Run(mode, func(t *testing.T) {
			database := testDB(t)
			previewGenAI := []byte(`[{
				"id": "google",
				"name": "Google",
				"api_pattern": "https://example.invalid",
				"model_match": {"contains": "gemini"},
				"provider_match": {"or": [{"contains": "google"}, {"contains": "gemini"}]},
				"models": [{
					"id": "gemini-3.1-pro-preview",
					"match": {"starts_with": "gemini-3.1-pro-preview"},
					"prices": {"input_mtok": 2, "cache_read_mtok": 0.2, "output_mtok": 12}
				}]
			}]`)
			parsedGenAI, err := pricingpkg.ParseGenAIPrices(previewGenAI)
			require.NoError(t, err)
			require.NoError(t, database.UpsertGenAIPricing(t.Context(), db.GenAIPricingDocument{
				Version: parsedGenAI.Version(),
				Source:  GenAIPricingSourceFetched,
				Data:    previewGenAI,
			}))
			require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
				{ModelPattern: "unrelated-model", InputPerMTok: money.MustParseDollars("1")},
				{ModelPattern: "gemini-3.1-pro-preview", InputPerMTok: money.MustParseDollars("2"), OutputPerMTok: money.MustParseDollars("12"), CacheReadPerMTok: money.MustParseDollars("0.2")},
				{ModelPattern: "deepinfra/google/gemini-3.1-pro", InputPerMTok: money.MustParseDollars("2"), OutputPerMTok: money.MustParseDollars("12")},
			}))

			coretest.InsertSession(t, database.DB, "unrelated", "project", func(s *db.Session) {
				s.Agent = "codex"
				s.StartedAt = new("2026-11-20T11:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "unrelated",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-11-20T11:00:00Z",
				Model:      "unrelated-model",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			coretest.InsertSession(t, database.DB, "bare-gemini31", "project", func(s *db.Session) {
				s.Agent = "gemini"
				s.StartedAt = new("2026-11-20T12:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "bare-gemini31",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-11-20T12:00:00Z",
				Model:      "gemini-3.1-pro",
				TokenUsage: []byte(`{"input_tokens":1000000,"output_tokens":1000000}`),
			}}))

			coretest.InsertSession(t, database.DB, "display-gemini31", "project", func(s *db.Session) {
				s.Agent = "antigravity-cli"
				s.StartedAt = new("2026-11-20T13:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "display-gemini31",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-11-20T13:00:00Z",
				Model:      "Gemini 3.1 Pro (High)",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			filter := UsageFilter{From: "2026-11-20", To: "2026-11-20", Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)

			var unrelatedRevision int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT install_revision FROM usage_rollup_installs WHERE session_id = 'unrelated'`,
			).Scan(&unrelatedRevision))

			// Simulate saved v2 unpriced rollups for bare gemini-3.1-pro and
			// Gemini 3.1 Pro (High) against an empty catalog digest match.
			unpricedIdentities := NewUsagePricingIdentities(export.NewPricingResolver(nil))
			bareInputs, bareOldHash, err := unpricedIdentities.forInputs([]usagePricingInput{{
				ReportedModel: "gemini-3.1-pro", CanonicalModel: "gemini-3.1-pro",
			}})
			require.NoError(t, err)
			displayInputs, displayOldHash, err := unpricedIdentities.forInputs([]usagePricingInput{{
				ReportedModel: "Gemini 3.1 Pro (High)", CanonicalModel: "Gemini 3.1 Pro (High)",
			}})
			require.NoError(t, err)

			currentPricing, err := database.UsagePricingDigest(t.Context())
			require.NoError(t, err)
			oldPricing := strings.TrimSuffix(currentPricing, usageZonePricingIdentityVersion) + "usage-zone-pricing-v2"
			require.NotEqual(t, currentPricing, oldPricing)

			_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones SET change_pricing = ?`, oldPricing)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs SET source_pricing = ?`, oldPricing)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_rollup_installs
				SET pricing_inputs = ?, pricing_hash = ?
				WHERE session_id = 'bare-gemini31'`, bareInputs, bareOldHash)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_rollup_installs
				SET pricing_inputs = ?, pricing_hash = ?
				WHERE session_id = 'display-gemini31'`, displayInputs, displayOldHash)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_daily_rollups
				SET priced_model = reported_model,
				    matched_pattern = '',
				    rate_ok = 0,
				    estimated_cost_microdollars = 0,
				    savings_microdollars = 0
				WHERE reported_model IN ('gemini-3.1-pro', 'Gemini 3.1 Pro (High)')`)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_day_totals
				SET priced_model = reported_model,
				    estimated_cost_microdollars = 0,
				    savings_microdollars = 0
				WHERE reported_model IN ('gemini-3.1-pro', 'Gemini 3.1 Pro (High)')`)
			require.NoError(t, err)

			if mode == "usage read" {
				database.usageBackfillMu.Lock()
				database.usageBackfillEnabled = false
				database.usageBackfillMu.Unlock()
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 17_000_000, got.Totals.TotalCost.Microdollars)
			} else {
				require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
				t.Cleanup(database.StopUsageCacheBackfill)
				require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
				database.StopUsageCacheBackfill()
				zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
				require.NoError(t, err)
				assert.Equal(t, currentPricing, zone.pricing)
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 17_000_000, got.Totals.TotalCost.Microdollars)
			}

			var gotUnrelatedRevision int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT install_revision FROM usage_rollup_installs WHERE session_id = 'unrelated'`,
			).Scan(&gotUnrelatedRevision))
			assert.Equal(t, unrelatedRevision, gotUnrelatedRevision, "unrelated session must not rebuild")

			var rateOK int
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT rate_ok FROM usage_daily_rollups WHERE reported_model = 'gemini-3.1-pro'`,
			).Scan(&rateOK))
			assert.Equal(t, 1, rateOK)
		})
	}
}

// TestUsageJournaledRepricesSavedZeroCostVersionlessGeminiAfterUpgrade proves
// that saved zero-cost SQLite rollups written under usage-zone-pricing-v3 for
// versionless Gemini element ids (gemini-neon) and bare gemini-helium reprice
// with an unchanged catalog during both usage reads and startup backfill,
// without rebuilding unrelated sessions.
func TestUsageJournaledRepricesSavedZeroCostVersionlessGeminiAfterUpgrade(t *testing.T) {
	for _, mode := range []string{"usage read", "startup backfill"} {
		t.Run(mode, func(t *testing.T) {
			database := testDB(t)
			noGeminiGenAI := []byte(`[{
				"id": "openai",
				"name": "OpenAI",
				"api_pattern": "https://example.invalid",
				"model_match": {"starts_with": "gpt-"},
				"models": [{
					"id": "gpt-placeholder",
					"match": {"equals": "gpt-placeholder"},
					"prices": {"input_mtok": 1, "output_mtok": 2}
				}]
			}]`)
			parsedGenAI, err := pricingpkg.ParseGenAIPrices(noGeminiGenAI)
			require.NoError(t, err)
			require.NoError(t, database.UpsertGenAIPricing(t.Context(), db.GenAIPricingDocument{
				Version: parsedGenAI.Version(),
				Source:  GenAIPricingSourceFetched,
				Data:    noGeminiGenAI,
			}))
			require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
				{ModelPattern: "unrelated-model", InputPerMTok: money.MustParseDollars("1")},
				{ModelPattern: "gemini/gemini-4-neon", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"), CacheReadPerMTok: money.MustParseDollars("0.15")},
				{ModelPattern: "vertex_ai/gemini-4-neon", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"), CacheReadPerMTok: money.MustParseDollars("0.15")},
				{ModelPattern: "gemini/gemini-helium", InputPerMTok: money.MustParseDollars("1.5"), OutputPerMTok: money.MustParseDollars("7.5"), CacheReadPerMTok: money.MustParseDollars("0.075")},
				{ModelPattern: "vertex_ai/gemini-helium", InputPerMTok: money.MustParseDollars("1.5"), OutputPerMTok: money.MustParseDollars("7.5"), CacheReadPerMTok: money.MustParseDollars("0.075")},
			}))

			coretest.InsertSession(t, database.DB, "unrelated", "project", func(s *db.Session) {
				s.Agent = "codex"
				s.StartedAt = new("2026-12-19T11:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "unrelated",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-12-19T11:00:00Z",
				Model:      "unrelated-model",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			coretest.InsertSession(t, database.DB, "versionless-neon", "project", func(s *db.Session) {
				s.Agent = "antigravity-cli"
				s.StartedAt = new("2026-12-19T12:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "versionless-neon",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-12-19T12:00:00Z",
				Model:      "gemini-neon",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			coretest.InsertSession(t, database.DB, "bare-helium", "project", func(s *db.Session) {
				s.Agent = "antigravity-cli"
				s.StartedAt = new("2026-12-19T13:00:00Z")
			})
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "bare-helium",
				Ordinal:    0,
				Role:       "assistant",
				Timestamp:  "2026-12-19T13:00:00Z",
				Model:      "gemini-helium",
				TokenUsage: []byte(`{"input_tokens":1000000}`),
			}}))

			filter := UsageFilter{From: "2026-12-19", To: "2026-12-19", Timezone: "UTC"}
			cache := warmJournaledUsage(t, database, filter)

			var unrelatedRevision int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT install_revision FROM usage_rollup_installs WHERE session_id = 'unrelated'`,
			).Scan(&unrelatedRevision))

			unpricedIdentities := NewUsagePricingIdentities(export.NewPricingResolver([]export.EffectivePricingRow{{
				GenAI: parsedGenAI, GenAISource: export.PricingRowSourceFetched,
			}}))
			neonInputs, neonOldHash, err := unpricedIdentities.forInputs([]usagePricingInput{{
				ReportedModel: "gemini-neon", CanonicalModel: "gemini-neon",
			}})
			require.NoError(t, err)
			heliumInputs, heliumOldHash, err := unpricedIdentities.forInputs([]usagePricingInput{{
				ReportedModel: "gemini-helium", CanonicalModel: "gemini-helium",
			}})
			require.NoError(t, err)

			currentPricing, err := database.UsagePricingDigest(t.Context())
			require.NoError(t, err)
			oldPricing := strings.Replace(currentPricing, "\x00"+usageZonePricingIdentityVersion, "\x00usage-zone-pricing-v3", 1)
			require.NotEqual(t, currentPricing, oldPricing)

			_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones SET change_pricing = ?`, oldPricing)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs SET source_pricing = ?`, oldPricing)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_rollup_installs
				SET pricing_inputs = ?, pricing_hash = ?
				WHERE session_id = 'versionless-neon'`, neonInputs, neonOldHash)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_rollup_installs
				SET pricing_inputs = ?, pricing_hash = ?
				WHERE session_id = 'bare-helium'`, heliumInputs, heliumOldHash)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_daily_rollups
				SET priced_model = reported_model,
				    matched_pattern = '',
				    rate_ok = 0,
				    estimated_cost_microdollars = 0,
				    savings_microdollars = 0
				WHERE reported_model IN ('gemini-neon', 'gemini-helium')`)
			require.NoError(t, err)
			_, err = cache.DB.ExecContext(t.Context(), `
				UPDATE usage_day_totals
				SET priced_model = reported_model,
				    estimated_cost_microdollars = 0,
				    savings_microdollars = 0
				WHERE reported_model IN ('gemini-neon', 'gemini-helium')`)
			require.NoError(t, err)

			// Expected total: $1 (unrelated) + $3 (gemini-neon) + $1.50 (gemini-helium) = $5.50.
			if mode == "usage read" {
				database.usageBackfillMu.Lock()
				database.usageBackfillEnabled = false
				database.usageBackfillMu.Unlock()
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 5_500_000, got.Totals.TotalCost.Microdollars)
			} else {
				require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
				t.Cleanup(database.StopUsageCacheBackfill)
				require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
				database.StopUsageCacheBackfill()
				zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor(filter.Location(), nil).Key)
				require.NoError(t, err)
				assert.Equal(t, currentPricing, zone.pricing)
				got, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.EqualValues(t, 5_500_000, got.Totals.TotalCost.Microdollars)
			}

			var gotUnrelatedRevision int64
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT install_revision FROM usage_rollup_installs WHERE session_id = 'unrelated'`,
			).Scan(&gotUnrelatedRevision))
			assert.Equal(t, unrelatedRevision, gotUnrelatedRevision, "unrelated session must not rebuild")

			var storedInputs string
			require.NoError(t, cache.DB.QueryRowContext(t.Context(),
				`SELECT pricing_inputs FROM usage_rollup_installs WHERE session_id = 'versionless-neon'`,
			).Scan(&storedInputs))
			assert.Contains(t, storedInputs, `"gemini/gemini-4-neon"`)
		})
	}
}

func replacementUsageMessages900Tokens() []db.Message {
	return []db.Message{{
		SessionID:  "session",
		Ordinal:    0,
		Role:       "assistant",
		Model:      "journal-model",
		Timestamp:  "2026-08-10T23:30:00Z",
		TokenUsage: []byte(`{"input_tokens":900}`),
	}}
}

func TestUsageJournaledPartialReads(t *testing.T) {
	changedMessages := replacementUsageMessages900Tokens()
	for _, tc := range []struct {
		name             string
		from             string
		activeSince      string
		want             int
		catchingUp       bool
		warm             bool
		messages         []db.Message
		cursorEvents     []db.CursorUsageEvent
		lostInstall      bool
		pricing          []db.ModelPricing
		checkExact       bool
		checkPricingScan bool
		exactTokens      int
	}{
		{
			name:             "changed session",
			from:             "2026-08-10",
			want:             100,
			catchingUp:       true,
			warm:             true,
			messages:         changedMessages,
			checkExact:       true,
			checkPricingScan: true,
			exactTokens:      900,
		},
		{
			name:        "recent sessions",
			from:        "2026-08-10",
			activeSince: "2026-08-01T00:00:00Z",
			want:        100,
			catchingUp:  true,
			messages:    changedMessages,
		},
		{
			name:        "sessions outside active-since filter",
			from:        "2026-08-10",
			activeSince: "2026-09-01T00:00:00Z",
			want:        0,
			catchingUp:  true,
			messages:    changedMessages,
		},
		{
			name:     "pricing change",
			from:     "2026-08-10",
			want:     900,
			messages: changedMessages,
			pricing:  []db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 2_000_000}}},
		},
		{
			name:         "cursor gap",
			from:         "2026-08-03",
			want:         100,
			catchingUp:   true,
			cursorEvents: []db.CursorUsageEvent{{OccurredAt: "2026-08-04T09:00:00Z", Model: "journal-model", InputTokens: 11, Charged: money.MustParseDollars("0.10"), DedupKey: "interactive"}},
			checkExact:   true,
			exactTokens:  111,
		},
		{
			name:        "lost install",
			from:        "2026-08-10",
			want:        0,
			catchingUp:  true,
			lostInstall: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testDB(t)
			// Keep background rebuilds from changing totals or using the reader while the test replaces it.
			database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{From: tc.from, To: "2026-08-10", Timezone: "UTC", ActiveSince: tc.activeSince}
			cache := warmJournaledUsage(t, database, filter)
			if tc.warm {
				filter.Partial = true
				warm, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.False(t, warm.CatchingUp)
				assert.Equal(t, 100, warm.Totals.InputTokens)
			}
			if tc.messages != nil {
				require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", tc.messages))
			}
			if len(tc.cursorEvents) > 0 {
				require.NoError(t, database.InsertCursorUsageEvents(t.Context(), tc.cursorEvents))
			}
			if tc.lostInstall {
				_, err := cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id = 'session'`)
				require.NoError(t, err)
			}
			if tc.pricing != nil {
				require.NoError(t, database.UpsertModelPricing(tc.pricing))
			}
			var pricingRecorder *usagePlanConnector
			if tc.checkPricingScan {
				original := cache.DB
				pricingRecorder = &usagePlanConnector{base: original.Driver(), dsn: db.MakeDSN(cache.path, false)}
				cache.DB = sql.OpenDB(pricingRecorder)
				cache.DB.SetMaxOpenConns(1)
				defer func() {
					require.NoError(t, cache.DB.Close())
					cache.DB = original
				}()
			}
			filter.Partial = true
			partial, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, tc.catchingUp, partial.CatchingUp)
			assert.Equal(t, tc.want, partial.Totals.InputTokens)
			if pricingRecorder != nil {
				assert.Zero(t, pricingRecorder.foreignQueries, "provisional reads must not scan installed pricing")
			}
			if tc.checkExact {
				filter.Partial = false
				exact, err := database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				assert.False(t, exact.CatchingUp)
				assert.Equal(t, tc.exactTokens, exact.Totals.InputTokens)
				if pricingRecorder != nil {
					assert.Positive(t, pricingRecorder.foreignQueries, "exact reads must check installed pricing")
				}
			}
		})
	}
}

func TestUsageJournaledSmallReadsWhileBulkBusy(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"daily", "partial", "top", "cursor", "coverage", "notification"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			seedJournaledUsage(t, d, "session")
			filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
			cache := warmJournaledUsage(t, d, filter)
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "session", replacementUsageMessages900Tokens()))
			for range db.BulkReadSlots {
				release, err := d.AcquireBulkRead(t.Context())
				require.NoError(t, err)
				defer release()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			want := 900
			switch name {
			case "partial":
				filter.Partial = true
				want = 100
			case "top":
				top, err := d.GetTopSessionsByCost(ctx, filter, 1)
				require.NoError(t, err)
				require.Len(t, top, 1)
				assert.Equal(t, want, top[0].InputTokens)
				return
			case "cursor":
				require.NoError(t, d.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{{OccurredAt: "2026-08-10T09:00:00Z", Model: "cursor-model", InputTokens: 7, DedupKey: "cursor"}}))
				want += 7
			case "coverage":
				covered, err := d.advanceUsageCoverage(ctx, cache, true)
				require.NoError(t, err)
				require.True(t, covered)
			case "notification":
				versions, revision, err := cache.Fill.RecheckSourceVersions(ctx, []usageSourceVersion{{SessionID: "session"}})
				require.NoError(t, err)
				fills, err := cache.Fill.Ensure(ctx, []usageSourceVersion{versions["session"]}, 0)
				require.NoError(t, err)
				d.usageBackfillMu.Lock()
				d.usageBackfillEnabled = true
				d.usageBackfillMu.Unlock()
				d.refreshUsageRollups(ctx, cache, fills)
				var installed int64
				require.NoError(t, cache.DB.QueryRowContext(ctx, `SELECT source_change_revision FROM usage_rollup_installs WHERE session_id='session'`).Scan(&installed))
				assert.Equal(t, revision, installed)
			}
			got, err := d.GetDailyUsageUncached(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, filter.Partial, got.CatchingUp)
			assert.Equal(t, want, got.Totals.InputTokens)
		})
	}
}

func TestUsageDayTotalsEmptyPricedReply(t *testing.T) {
	for _, usage := range []string{`{"input_tokens":0}`, `{"input_tokens":0,"recorded_cost_microdollars":7}`} {
		t.Run(usage, func(t *testing.T) {
			d := testDB(t)
			seedJournaledUsage(t, d, "session")
			require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}}}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "session", []db.Message{{SessionID: "session", Role: "assistant", Timestamp: "2026-08-10T23:30:00Z", Model: "journal-model", TokenUsage: []byte(usage)}}))
			filter := UsageFilter{Timezone: "UTC"}
			warmJournaledUsage(t, d, filter)
			var prepares atomic.Int32
			d.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
			got, err := d.GetDailyUsageUncached(t.Context(), filter)
			require.NoError(t, err)
			assert.Empty(t, got.UnpricedModels)
			assert.EqualValues(t, 1, prepares.Load())
		})
	}
}

func TestUsageJournaledLargeReadsWaitForBulkSlot(t *testing.T) {
	for _, name := range []string{"many changes", "new prices"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := testDB(t)
				seedJournaledUsage(t, d, "session")
				filter := UsageFilter{Timezone: "UTC"}
				warmJournaledUsage(t, d, filter)
				want := 100
				if name == "new prices" {
					require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 1_000_000}}}))
				} else {
					for i := range usageDeferredRefreshLimit + 1 {
						seedJournaledUsage(t, d, fmt.Sprintf("new-%d", i))
						want += 100
					}
				}
				for range db.BulkReadSlots - 1 {
					release, err := d.AcquireBulkRead(t.Context())
					require.NoError(t, err)
					defer release()
				}
				release, err := d.AcquireBulkRead(t.Context())
				require.NoError(t, err)
				done := make(chan error, 1)
				var got DailyUsageResult
				go func() {
					var err error
					got, err = d.GetDailyUsageUncached(t.Context(), filter)
					done <- err
				}()
				synctest.Wait()
				assert.Empty(t, done, "the read should wait for a bulk slot")
				release()
				require.NoError(t, <-done)
				assert.Equal(t, want, got.Totals.InputTokens)
			})
		})
	}
}
