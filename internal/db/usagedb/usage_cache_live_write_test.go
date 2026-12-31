//go:build fts5

package usagedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/kit/stacktest"
)

// seedLiveWriteSession inserts one session whose message carries a unique
// Claude identity, so sessions in these tests never share a dedup group.
func seedLiveWriteSession(
	t *testing.T, database *Usage, id, project, timestamp string,
	ordinal, input int,
) {
	t.Helper()
	started := timestamp
	coretest.InsertSession(t, database.DB, id, project, func(session *db.Session) {
		session.StartedAt = &started
		session.Agent = "claude"
	})
	appendLiveWriteMessage(t, database, id, timestamp, ordinal, input)
}

func appendLiveWriteMessage(
	t *testing.T, database *Usage, id, timestamp string, ordinal, input int,
) {
	t.Helper()
	suffix := id + "-" + strconv.Itoa(ordinal)
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: id, Ordinal: ordinal, Role: "assistant",
		Timestamp: timestamp, Model: "model-a",
		TokenUsage: json.RawMessage(
			`{"input_tokens":` + strconv.Itoa(input) + `}`),
		ClaudeMessageID: "message-" + suffix,
		ClaudeRequestID: "request-" + suffix,
	}}))
}

func liveWriteDailyInput(t *testing.T, database *Usage, project string) int {
	t.Helper()
	daily, err := database.GetDailyUsageUncached(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
		Project: project, SkipSessionCounts: true,
	})
	require.NoError(t, err)
	return daily.Totals.InputTokens
}

// A rollup build reads only committed per-session facts, so an archive write
// landing while it runs can never abort it. The rollup coordinator's
// beforeEnsure seam runs on the detached build goroutine, after this request's
// facts are already filled, which is exactly the window that used to fail.
func TestUsageSummarySurvivesArchiveWriteDuringRollupBuild(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		writtenID     string
		wantDuring    []int
		wantAfterFill int
	}{
		{
			// A session the summary does not report cannot influence it at
			// all, so the answer is unchanged in both directions.
			name: "write outside the filter", writtenID: "other-project",
			wantDuring: []int{10}, wantAfterFill: 10,
		},
		{
			// An in-scope append is either invisible to this request or
			// already part of it, but never an error.
			name: "append inside the filter", writtenID: "reported",
			wantDuring: []int{10, 17}, wantAfterFill: 17,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			database := testDB(t)
			seedLiveWriteSession(t, database, "reported", "keep",
				"2026-08-10T09:00:00Z", 0, 10)
			seedLiveWriteSession(t, database, "other-project", "drop",
				"2026-08-10T09:30:00Z", 0, 4)
			require.Equal(t, 10, liveWriteDailyInput(t, database, "keep"))

			snapshot, err := database.CaptureUsageQuery(
				t.Context(), UsageFilter{}, UsageQueryKindToken)
			require.NoError(t, err)
			cache, err := database.UsageCache.Generation(
				t.Context(), snapshot.DatabaseID)
			require.NoError(t, err)
			// Keep the filled facts, but force the next request to build rollups.
			_, err = cache.DB.ExecContext(t.Context(),
				`DELETE FROM usage_rollup_installs WHERE session_id = 'reported'`)
			require.NoError(t, err)
			var written atomic.Bool
			cache.Rollup.observer.beforeEnsure = func() {
				if written.Swap(true) {
					return
				}
				appendLiveWriteMessage(t, database, testCase.writtenID,
					"2026-08-10T09:45:00Z", 1, 7)
			}
			assert.Contains(t, testCase.wantDuring,
				liveWriteDailyInput(t, database, "keep"))
			assert.True(t, written.Load(), "the build seam never ran")

			cache.Rollup.observer.beforeEnsure = nil
			assert.Equal(t, testCase.wantAfterFill,
				liveWriteDailyInput(t, database, "keep"))
		})
	}
}

// The coverage pass used to restart itself, and then give up, whenever the
// archive moved underneath it. Facts now come from each session's own read
// snapshot, so a pass finishes against a continuously written archive.
func TestUsageCacheBackfillCompletesUnderConcurrentArchiveWrites(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	// Only the backfill should trigger the writes below. A notification
	// can run the same callbacks after WaitUsageCacheBackfill returns.
	database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	for index := range 4 {
		id := "churn-" + strconv.Itoa(index)
		seedLiveWriteSession(t, database, id, "project",
			"2026-08-10T09:00:00Z", 0, 1)
	}
	snapshot, err := database.CaptureUsageQuery(
		t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(
		t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	// Write into the archive from both phases of the pass: while facts are
	// being extracted, and while the rollups are being aggregated.
	var appends atomic.Int32
	churn := func() {
		ordinal := int(appends.Add(1))
		appendLiveWriteMessage(t, database, "churn-0",
			"2026-08-10T09:00:00Z", ordinal, 1)
	}
	cache.Fill.observer.afterExtract = func([]usageSourceVersion) { churn() }
	cache.Rollup.observer.beforeEnsure = churn

	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	written := int(appends.Load())
	require.Positive(t, written)
	assert.Equal(t, 4, usageCacheCount(t, cache, "usage_cached_sessions"))
	assert.Equal(t, 4, usageCacheCount(t, cache, "usage_rollup_installs"))

	cache.Fill.observer.afterExtract = nil
	cache.Rollup.observer.beforeEnsure = nil
	// Every write the pass raced is still accounted for once the next
	// request refills the session it touched.
	assert.Equal(t, 4+written, liveWriteDailyInput(t, database, "project"))
}

func waitUsageNotification(t *testing.T, batches <-chan struct{}) {
	t.Helper()
	select {
	case <-batches:
	case <-time.After(10 * time.Second):
		stacktest.Dump(t)
		require.FailNow(t, "usage notification batch did not finish")
	}
}

func TestUsageCoverageTick(t *testing.T) {
	oldInterval := usageCoverageInterval
	usageCoverageInterval = time.Second
	t.Cleanup(func() { usageCoverageInterval = oldInterval })
	setUsageLocalLocation(t, time.UTC)
	database := testDB(t)
	seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
	seedLiveWriteSession(t, database, "survivor", "project", "2026-08-10T09:00:00Z", 0, 5)
	zones := []string{"UTC", "America/Chicago"}
	var cache *UsageCache
	for _, name := range zones {
		cache = warmJournaledUsage(t, database, UsageFilter{Timezone: name})
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var held atomic.Bool
	database.SetUsageCacheNotificationWork(func() (func(), bool) {
		if !held.Swap(true) {
			close(entered)
			<-release
		}
		return func() {}, true
	})
	waitUsageNotification(t, entered)
	completed := make(chan struct{}, 16)
	cache.Fill.observer.afterCoverage = func() {
		select {
		case completed <- struct{}{}:
		default:
		}
	}
	unblock()
	waitUsageNotification(t, completed)
	appendLiveWriteMessage(t, database, "session", "2026-08-10T10:00:00Z", 1, 7)
	appendLiveWriteMessage(t, database, "survivor", "2026-08-10T10:00:00Z", 1, 8)
	revision, err := database.UsageChangeRevision(t.Context())
	require.NoError(t, err)
	current := false
	for range 10 {
		waitUsageNotification(t, completed)
		current = true
		for _, name := range zones {
			zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor((UsageFilter{Timezone: name}).Location(), nil).Key)
			require.NoError(t, err)
			current = current && zone.revision.Valid && zone.revision.Int64 == revision
		}
		if current {
			break
		}
	}
	require.True(t, current, "coverage did not reach the archive revision")
	var fills, installs atomic.Int32
	cache.Fill.observer.beforeInstall = func([]usageSourceVersion) { fills.Add(1) }
	cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) { installs.Add(1) }
	for _, name := range zones {
		_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: name})
		require.NoError(t, err)
	}
	assert.Zero(t, fills.Load())
	assert.Zero(t, installs.Load())
}

func TestUsageCoverageLeaseOutlivesDetachedWork(t *testing.T) {
	oldInterval := usageCoverageInterval
	usageCoverageInterval = time.Hour
	t.Cleanup(func() { usageCoverageInterval = oldInterval })
	for _, kind := range []string{"fill", "rollup"} {
		t.Run(kind, func(t *testing.T) {
			database := testDB(t)
			seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
			cache := warmJournaledUsage(t, database, UsageFilter{Timezone: "UTC"})
			if kind == "fill" {
				_, err := database.Writer().ExecContext(t.Context(), `UPDATE sessions SET transcript_revision = 'changed' WHERE id = 'session'`)
				require.NoError(t, err)
			} else {
				_, err := cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id = 'session'`)
				require.NoError(t, err)
			}
			synctest.Test(t, func(t *testing.T) {
				entered, release, leaseDone, passDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				var enterOnce, releaseOnce, leaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				defer unblock()
				hold := func() { enterOnce.Do(func() { close(entered) }); <-release }
				if kind == "fill" {
					cache.Fill.observer.beforeExtract = func([]usageSourceVersion) { hold() }
				} else {
					cache.Rollup.observer.beforeEnsure = hold
				}
				database.SetUsageCacheNotificationWork(func() (func(), bool) {
					return func() { leaseOnce.Do(func() { close(leaseDone) }) }, true
				})
				coordinatorCtx, stopCoordinator := context.WithCancel(t.Context())
				defer stopCoordinator()
				coordinator := &UsageFillCoordinator{Archive: database, cache: cache, Ctx: coordinatorCtx}
				ctx, cancel := context.WithCancel(coordinatorCtx)
				defer cancel()
				go func() { defer close(passDone); coordinator.runCoveragePass(ctx) }()
				waitUsageNotification(t, entered)
				cancel()
				synctest.Wait()
				select {
				case <-leaseDone:
					require.FailNow(t, "coverage released its work lease while detached work was running")
				default:
				}
				select {
				case <-passDone:
					require.FailNow(t, "coverage returned while detached work was running")
				default:
				}
				unblock()
				waitUsageNotification(t, leaseDone)
				waitUsageNotification(t, passDone)
			})
		})
	}
}

func TestUsageCoverageTickAllowsNotificationsAndJoinsOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldInterval := usageCoverageInterval
		usageCoverageInterval = time.Second
		t.Cleanup(func() { usageCoverageInterval = oldInterval })
		database := testDB(t)
		seedLiveWriteSession(t, database, "first", "project", "2026-08-10T09:00:00Z", 0, 10)
		seedLiveWriteSession(t, database, "second", "project", "2026-08-10T09:00:00Z", 0, 10)
		cache := warmJournaledUsage(t, database, UsageFilter{Timezone: "UTC"})
		entered, release, extracted := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
		gateEntered, gateRelease := make(chan struct{}), make(chan struct{})
		coverageEntered, coverageRelease, coverageEnded := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once, gateOnce, coverageOnce, coverageReleaseOnce sync.Once
		unblock := func() {
			once.Do(func() { close(release) })
			gateOnce.Do(func() { close(gateRelease) })
			coverageReleaseOnce.Do(func() { close(coverageRelease) })
		}
		t.Cleanup(unblock)
		var gateHeld atomic.Bool
		database.SetUsageCacheNotificationWork(func() (func(), bool) {
			if !gateHeld.Swap(true) {
				close(gateEntered)
				<-gateRelease
			}
			return func() {}, true
		})
		waitUsageNotification(t, gateEntered)
		cache.Fill.observer.afterCoverage = func() {
			coverageOnce.Do(func() {
				close(coverageEntered)
				<-coverageRelease
				close(coverageEnded)
			})
		}
		var held atomic.Bool
		cache.Rollup.observer.beforeEnsure = func() {
			if !held.Swap(true) {
				close(entered)
				<-release
			}
		}
		cache.Fill.observer.afterExtract = func(versions []usageSourceVersion) {
			for _, version := range versions {
				if version.SessionID == "second" {
					select {
					case extracted <- struct{}{}:
					default:
					}
				}
			}
		}
		_, err := cache.DB.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id = 'first'`)
		require.NoError(t, err)
		gateOnce.Do(func() { close(gateRelease) })
		waitUsageNotification(t, entered)
		appendLiveWriteMessage(t, database, "second", "2026-08-10T10:00:00Z", 1, 7)
		waitUsageNotification(t, extracted)
		closed := make(chan struct{})
		go func() { cache.Fill.Close(); close(closed) }()
		waitUsageNotification(t, coverageEntered)
		waitUsageNotification(t, cache.Fill.Ctx.Done())
		waitUsageNotification(t, cache.Fill.done)
		select {
		case <-closed:
			require.FailNow(t, "close returned before coverage was released")
		case <-time.After(100 * time.Millisecond):
		}
		coverageReleaseOnce.Do(func() { close(coverageRelease) })
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			stacktest.Dump(t)
			require.FailNow(t, "coverage worker did not stop")
		}
		select {
		case <-coverageEnded:
		default:
			require.FailNow(t, "close returned before coverage stopped")
		}
	})
}

func TestUsageCoverageSkipsStalePricingSessionDiscovery(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
	cache := warmJournaledUsage(t, database, UsageFilter{Timezone: "UTC"})
	_, err := cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones SET change_pricing = 'stale'`)
	require.NoError(t, err)
	_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs SET source_pricing = 'stale'`)
	require.NoError(t, err)
	zone, err := readUsageZoneCoverage(t.Context(), cache.DB, UsageTimezoneIdentityFor((UsageFilter{Timezone: "UTC"}).Location(), nil).Key)
	require.NoError(t, err)
	require.True(t, zone.revision.Valid)
	require.Equal(t, "stale", zone.pricing)
	require.False(t, zone.foreignPricing)
	// Keep the fallback pass active so the check cannot race its own rebuild.
	active := make(chan struct{})
	database.usageBackfillMu.Lock()
	database.usageBackfillDone = active
	database.usageBackfillCancel = nil
	database.usageBackfillMu.Unlock()
	var closeActive sync.Once
	finishActive := func() { closeActive.Do(func() { close(active) }) }
	t.Cleanup(finishActive)
	database.RawReader().SetMaxOpenConns(1)
	conn, err := database.Reader().Conn(t.Context())
	require.NoError(t, err)
	var sessionReads atomic.Int32
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(interface {
			RegisterAuthorizer(func(int, string, string, string) int)
		}).RegisterAuthorizer(func(op int, table, _, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "sessions" {
				sessionReads.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	_, err = database.advanceUsageCoverage(t.Context(), cache, false)
	require.NoError(t, err)
	assert.Zero(t, sessionReads.Load(), "stale pricing should defer session discovery to the backfill")
	finishActive()
	var starts atomic.Int32
	database.SetUsageCacheBackfillStarted(func() { starts.Add(1) })
	_, err = database.advanceUsageCoverage(t.Context(), cache, false)
	require.NoError(t, err)
	assert.Positive(t, starts.Load(), "stale pricing must start a backfill")
	database.StopUsageCacheBackfill()
}

func TestUsageCoverageTickNeedsBackfillEnabled(t *testing.T) {
	oldInterval := usageCoverageInterval
	usageCoverageInterval = time.Second
	t.Cleanup(func() { usageCoverageInterval = oldInterval })
	database := testDB(t)
	var leases atomic.Int32
	database.SetUsageCacheNotificationWork(func() (func(), bool) {
		leases.Add(1)
		return nil, false
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		coordinator := &UsageFillCoordinator{Archive: database, Ctx: ctx, coverageDone: make(chan struct{})}
		go coordinator.runCoverage()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Zero(t, leases.Load(), "disabled coverage requested a work lease")
		database.usageBackfillMu.Lock()
		database.usageBackfillEnabled = true
		database.usageBackfillMu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Positive(t, leases.Load(), "enabled coverage did not request a work lease")
		cancel()
		<-coordinator.coverageDone
	})
}

func TestUsageNotificationRefreshesWrittenSession(t *testing.T) {
	for _, daemon := range []bool{false, true} {
		t.Run(strconv.FormatBool(daemon), func(t *testing.T) {
			database := testDB(t)
			seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
			for _, zone := range []string{"UTC", "America/Chicago"} {
				_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: zone})
				require.NoError(t, err)
			}
			snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
			require.NoError(t, err)
			cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
			require.NoError(t, err)
			batches := make(chan struct{}, 16)
			cache.Fill.observer.afterNotificationBatch = func() { batches <- struct{}{} }
			if daemon {
				require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
				require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
			}
			var installs atomic.Int32
			cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) { installs.Add(1) }
			appendLiveWriteMessage(t, database, "session", "2026-08-10T10:00:00Z", 1, 7)
			waitUsageNotification(t, batches)
			background := installs.Load()
			if daemon {
				assert.Positive(t, background)
			} else {
				assert.Zero(t, background)
			}
			for _, zone := range []string{"UTC", "America/Chicago"} {
				daily, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: zone})
				require.NoError(t, err)
				assert.Equal(t, 17, daily.Totals.InputTokens)
			}
			if daemon {
				assert.Equal(t, background, installs.Load(), "requests rebuilt already warmed totals")
			}
		})
	}
}

func TestUsageNotificationLeavesCursorRollupForRequest(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
	_, cache := usageCursorBatchFailureFixture(t, database)
	database.usageBackfillMu.Lock()
	database.usageBackfillEnabled = true
	database.usageBackfillMu.Unlock()
	var rollupAttempts int
	cache.Rollup.observer.beforeEnsure = func() {
		rollupAttempts++
		assert.Equal(t, usageCursorCopyBatchSize, usageCacheCount(t, cache, "cursor_usage_facts"), "rollup refresh delayed Cursor fact progress")
	}
	cache.Fill.processNotificationBatch(map[string]bool{"session": true}, true)
	assert.Positive(t, rollupAttempts)
	cache.Rollup.observer.beforeEnsure = nil
	var cursorInstalls int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&cursorInstalls))
	assert.Zero(t, cursorInstalls, "session refresh stamped incomplete Cursor facts as current")
	_, err := cache.DB.ExecContext(t.Context(), `DROP TRIGGER reject_late_cursor_fact`)
	require.NoError(t, err)
	daily, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 1011, daily.Totals.InputTokens)
}

func TestUsageNotificationDeletesSessionAfterReset(t *testing.T) {
	t.Parallel()
	database, cache := usageSpoolExtractionFixture(t, 2)
	require.NoError(t, cache.resetRewoundUsage(t.Context(), 0))
	snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	_, err = cache.Fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	require.Equal(t, 1, usageCacheCount(t, cache, "usage_cached_sessions"))
	require.NoError(t, database.SoftDeleteSession(t.Context(), "session"))
	cache.Fill.processNotificationBatch(map[string]bool{"session": true}, false)
	require.Zero(t, usageCacheCount(t, cache, "usage_cached_sessions"))
}

func TestUsageNotificationRequeuesPeersWhenChannelFull(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	for _, id := range []string{"peer-a", "peer-b"} {
		seedUsageSnapshotSession(t, database, id, "project", "2026-08-10T09:00:00Z", 0, 10, "model-a")
	}
	_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	blocked, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	batches := make(chan struct{}, 16)
	var paused atomic.Bool
	cache.Fill.observer.afterNotificationBatch = func() {
		if !paused.Swap(true) {
			close(blocked)
			<-release
		}
		batches <- struct{}{}
	}
	require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	database.UsageCache.NotifySessions([]string{"missing"})
	waitUsageNotification(t, blocked)
	ids := make([]string, cap(cache.Fill.notify))
	for i := range ids {
		ids[i] = "missing"
	}
	database.UsageCache.NotifySessions(ids)
	seedUsageSnapshotSession(t, database, "sibling", "project", "2026-08-10T10:00:00Z", 0, 10, "model-a")
	snapshot, err = database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	_, err = cache.Fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	var installs atomic.Int32
	cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) { installs.Add(1) }
	release <- struct{}{}
	for {
		waitUsageNotification(t, batches)
		var warmed int
		require.NoError(t, cache.DB.QueryRowContext(t.Context(), `SELECT COUNT(*)
			FROM usage_rollup_installs i JOIN usage_rollup_timezones z ON z.id = i.timezone_id
			WHERE z.timezone_name = 'UTC' AND i.session_id IN ('peer-a', 'peer-b', 'sibling')`).Scan(&warmed))
		if warmed == 3 {
			break
		}
	}
	background := installs.Load()
	daily, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 10, daily.Totals.OutputTokens)
	assert.Equal(t, background, installs.Load(), "request rebuilt peers lost from the full queue")
}

func TestUsageNotificationRefreshChunks(t *testing.T) {
	size := usageCacheBackfillBatchSize
	for _, testCase := range []struct {
		name         string
		sessions     int
		failFirst    bool
		wantSizes    []int
		wantInstalls int
	}{
		{name: "chunks", sessions: 2*size + 5, wantSizes: []int{size, size, 5}, wantInstalls: 2*size + 5},
		{name: "continues after chunk failure", sessions: size + 1, failFirst: true, wantSizes: []int{size, 1}, wantInstalls: 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			database := testDB(t)
			for index := range testCase.sessions {
				seedLiveWriteSession(t, database, "session-"+strconv.Itoa(index), "project", "2026-08-10T09:00:00Z", 0, 1)
			}
			snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
			require.NoError(t, err)
			cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
			require.NoError(t, err)
			fills, err := cache.Fill.Ensure(t.Context(), snapshot.Versions, 0)
			require.NoError(t, err)
			database.usageBackfillMu.Lock()
			database.usageBackfillEnabled = true
			database.usageBackfillMu.Unlock()
			var sizes []int
			cache.Rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
				sizes = append(sizes, len(builds))
				if testCase.failFirst {
					switch len(sizes) {
					case 1:
						_, err := cache.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_rollup_chunk
							BEFORE INSERT ON usage_rollup_installs BEGIN SELECT RAISE(ABORT, 'rollup install failed'); END`)
						require.NoError(t, err)
					case 2:
						_, err := cache.DB.ExecContext(t.Context(), `DROP TRIGGER reject_rollup_chunk`)
						require.NoError(t, err)
					}
				}
			}
			var fillSizes []int
			cache.Rollup.observer.beforeAttempt = func(fills map[string]usageFillResult) { fillSizes = append(fillSizes, len(fills)) }
			database.refreshUsageRollups(t.Context(), cache, fills)
			assert.Len(t, sizes, len(testCase.wantSizes), "failed chunk prevented the later chunk from running")
			assert.Equal(t, testCase.wantSizes, fillSizes, "rollup attempts received fills outside their notification chunk")
			assert.Equal(t, testCase.wantInstalls, usageCacheCount(t, cache, "usage_rollup_installs"))
		})
	}
}

func TestUsageNotificationLargeBurstBoundsOverflow(t *testing.T) {
	for _, count := range []int{4 * usageFillNotificationCapacity, 20 * usageFillNotificationCapacity} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			database := testDB(t)
			seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
			require.Equal(t, 10, liveWriteDailyInput(t, database, "project"))
			snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
			require.NoError(t, err)
			cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
			require.NoError(t, err)
			blocked, release, drained := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(release)
			var leases atomic.Int32
			database.SetUsageCacheNotificationWork(func() (func(), bool) {
				leases.Add(1)
				return func() { close(drained) }, true
			})
			var paused atomic.Bool
			cache.Fill.observer.afterNotificationBatch = func() {
				if !paused.Swap(true) {
					close(blocked)
					<-release
				}
			}
			database.UsageCache.NotifySessions([]string{"missing"})
			waitUsageNotification(t, blocked)
			ids := make([]string, count)
			for i := range ids {
				ids[i] = "missing-" + strconv.Itoa(i)
			}
			database.UsageCache.NotifySessions(ids)
			appendLiveWriteMessage(t, database, "session", "2026-08-10T10:00:00Z", 1, 7)
			cache.Fill.mu.Lock()
			assert.Len(t, cache.Fill.Overflow, usageFillNotificationCapacity, "burst retained an unbounded overflow")
			cache.Fill.mu.Unlock()
			assert.EqualValues(t, 1, leases.Load(), "overflow acquired a second lease while a batch was in flight")
			release <- struct{}{}
			waitUsageNotification(t, drained)
			assert.Equal(t, 17, liveWriteDailyInput(t, database, "project"), "request lost usage dropped beyond the overflow cap")
		})
	}
}

func TestUsageTimezoneRecencyFollowsRequests(t *testing.T) {
	setUsageLocalLocation(t, time.UTC)
	database := testDB(t)
	seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
	for _, zone := range []string{"Asia/Tokyo", "Europe/Paris", "Pacific/Auckland"} {
		_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: zone})
		require.NoError(t, err)
	}
	snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	recentZones := func() []string {
		locations, err := usageBackfillLocations(t.Context(), cache, snapshot.location)
		require.NoError(t, err)
		names := make([]string, 0, len(locations))
		for _, location := range locations[1:] {
			names = append(names, location.String())
		}
		return names
	}
	requestStamps := func() map[string]string {
		rows, err := cache.DB.QueryContext(t.Context(), `SELECT timezone_name, last_requested_at
			FROM usage_rollup_timezones`)
		require.NoError(t, err)
		defer rows.Close()
		stamps := map[string]string{}
		for rows.Next() {
			var name, stamp string
			require.NoError(t, rows.Scan(&name, &stamp))
			stamps[name] = stamp
		}
		require.NoError(t, rows.Err())
		return stamps
	}
	requested := requestStamps()
	database.usageBackfillMu.Lock()
	database.usageBackfillEnabled = true
	database.usageBackfillMu.Unlock()
	var installs atomic.Int32
	cache.Rollup.observer.beforeInstall = func([]usageRollupBuild) { installs.Add(1) }
	appendLiveWriteMessage(t, database, "session", "2026-08-10T10:00:00Z", 1, 7)
	written, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	fills, err := cache.Fill.Ensure(t.Context(), written.Versions, 0)
	require.NoError(t, err)
	database.refreshUsageRollups(t.Context(), cache, fills)
	require.Positive(t, installs.Load())
	assert.Equal(t, []string{"Pacific/Auckland", "Europe/Paris", "Asia/Tokyo"}, recentZones(),
		"background rebuilds reordered request recency")
	rebuilt := requestStamps()
	for zone, stamp := range requested {
		assert.Equal(t, stamp, rebuilt[zone], "background rebuild restamped %s", zone)
	}

	for zone, stamp := range map[string]string{
		"Asia/Tokyo": "2026-01-01T01:00:00Z", "Europe/Paris": "2026-01-01T02:00:00Z",
		"Pacific/Auckland": "2026-01-01T03:00:00Z",
	} {
		_, err := cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones
			SET last_requested_at = ? WHERE timezone_name = ?`, stamp, zone)
		require.NoError(t, err)
	}
	built := installs.Load()
	_, err = database.GetDailyUsage(t.Context(), UsageFilter{Timezone: "Asia/Tokyo"})
	require.NoError(t, err)
	require.Equal(t, built, installs.Load(), "request rebuilt totals the background had warmed")
	assert.Equal(t, []string{"Asia/Tokyo", "Pacific/Auckland", "Europe/Paris"}, recentZones(),
		"a warm request did not record its timezone")
}

func TestUsageTimezoneRecencyOrder(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		stamps map[string]string
	}{
		{"all zones tied", map[string]string{
			"Asia/Tokyo": "2026-01-01T01:00:00Z", "Europe/Paris": "2026-01-01T01:00:00Z",
			"Pacific/Auckland": "2026-01-01T01:00:00Z",
		}},
		{"two newest tied", map[string]string{
			"Asia/Tokyo": "2026-01-01T01:00:00Z", "Europe/Paris": "2026-01-01T02:00:00Z",
			"Pacific/Auckland": "2026-01-01T02:00:00Z",
		}},
		{"different fractional precision", map[string]string{
			"Asia/Tokyo": "2026-01-01T01:00:00Z", "Europe/Paris": "2026-01-01T01:00:00.1Z",
			"Pacific/Auckland": "2026-01-01T01:00:00.11Z",
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			setUsageLocalLocation(t, time.UTC)
			database := testDB(t)
			seedLiveWriteSession(t, database, "session", "project", "2026-08-10T09:00:00Z", 0, 10)
			for _, zone := range []string{"Asia/Tokyo", "Europe/Paris", "Pacific/Auckland"} {
				_, err := database.GetDailyUsage(t.Context(), UsageFilter{Timezone: zone})
				require.NoError(t, err)
			}
			snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{}, UsageQueryKindToken)
			require.NoError(t, err)
			cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
			require.NoError(t, err)
			for zone, stamp := range testCase.stamps {
				_, err := cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_timezones
					SET last_requested_at = ? WHERE timezone_name = ?`, stamp, zone)
				require.NoError(t, err)
			}
			locations, err := usageBackfillLocations(t.Context(), cache, snapshot.location)
			require.NoError(t, err)
			names := make([]string, 0, len(locations))
			for _, location := range locations[1:] {
				names = append(names, location.String())
			}
			assert.Equal(t, []string{"Pacific/Auckland", "Europe/Paris", "Asia/Tokyo"}, names)
		})
	}
}

// A resync bulk load suspends the usage generation insert trigger. Usage
// cached before the load must not let a message inserted before the cached
// tail during the load be skipped as an append, and the restored trigger must
// keep catching such inserts afterwards.
func TestBulkImportRestoresUsageGenerationInvalidation(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	const day = "2026-08-10T09:00:00Z"
	seedLiveWriteSession(t, database, "session", "project", day, 0, 10)
	appendLiveWriteMessage(t, database, "session", day, 4, 7)
	require.Equal(t, 17, liveWriteDailyInput(t, database, "project"))

	require.NoError(t, database.DropBulkImportIndexes(t.Context()))
	appendLiveWriteMessage(t, database, "session", day, 2, 5)
	seedLiveWriteSession(t, database, "loaded", "project", day, 0, 3)
	require.NoError(t, database.RebuildBulkImportIndexes(t.Context()))

	// Append reuse needs a generation; a session created during the load has
	// none until the rebuild assigns one. Check before any later insert, whose
	// restored trigger would assign one itself.
	var missing int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM sessions WHERE usage_generation IS NULL`,
	).Scan(&missing))
	assert.Zero(t, missing)

	assert.Equal(t, 25, liveWriteDailyInput(t, database, "project"))

	appendLiveWriteMessage(t, database, "session", day, 1, 11)
	assert.Equal(t, 36, liveWriteDailyInput(t, database, "project"))
	appendLiveWriteMessage(t, database, "loaded", day, 1, 13)
	assert.Equal(t, 49, liveWriteDailyInput(t, database, "project"))
}

// Reproduces concurrent usage cache write lock contention without sleeps:
// holding the cache write lock with busy_timeout=0 makes a concurrent fill fail
// immediately with "locking usage cache for fill: database is locked" unless
// in-process cache writes serialize through a dedicated single-writer pool.
func TestUsageCacheFillSerializesBehindHeldCacheWriter(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()
	const day = "2026-08-10T09:00:00Z"
	seedLiveWriteSession(t, database, "warm", "project", day, 0, 10)
	seedLiveWriteSession(t, database, "pending", "project", day, 0, 20)
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
		SkipSessionCounts: true,
	}
	warm, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 30, warm.Totals.InputTokens)

	databaseID, err := database.GetDatabaseID(ctx)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(ctx, databaseID)
	require.NoError(t, err)

	// Append a message so the next GetDailyUsage must run installSpoolBatch.
	// Disable background notification work so the foreground request owns the fill.
	database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	appendLiveWriteMessage(t, database, "pending", "2026-08-10T10:00:00Z", 1, 7)

	// Set busy_timeout=0 on every connection in the pool holding writes so any
	// unserialized concurrent BEGIN IMMEDIATE fails immediately instead of
	// masking contention behind a 5-second wall-clock timeout.
	writePool := cache.writeDB()
	conns := make([]*sql.Conn, 0, writePool.Stats().MaxOpenConnections)
	for range max(1, writePool.Stats().MaxOpenConnections) {
		conn, err := writePool.Conn(ctx)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, `PRAGMA busy_timeout=0`)
		require.NoError(t, err)
		conns = append(conns, conn)
	}
	held := conns[0]
	for _, conn := range conns[1:] {
		require.NoError(t, conn.Close())
	}
	_, err = held.ExecContext(ctx, `BEGIN IMMEDIATE`)
	require.NoError(t, err)
	released := false
	t.Cleanup(func() {
		if !released {
			_, _ = held.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
			_ = held.Close()
		}
	})

	beforeInstall := make(chan struct{}, 1)
	cache.Fill.observer.beforeInstall = func([]usageSourceVersion) {
		select {
		case beforeInstall <- struct{}{}:
		default:
		}
	}

	type dailyOutcome struct {
		result DailyUsageResult
		err    error
	}
	done := make(chan dailyOutcome, 1)
	go func() {
		result, err := database.GetDailyUsageUncached(ctx, filter)
		done <- dailyOutcome{result: result, err: err}
	}()

	select {
	case <-beforeInstall:
	case <-time.After(10 * time.Second):
		stacktest.Dump(t)
		require.FailNow(t, "fill did not reach beforeInstall")
	}

	// Wait until the fill goroutine either blocks on the writer pool or fails.
	require.Eventually(t, func() bool {
		if len(done) > 0 {
			return true
		}
		return writePool.Stats().WaitCount > 0
	}, 5*time.Second, time.Millisecond, "fill neither waited on writer pool nor returned")

	// While the writer is held, reader queries on cache.db must remain unblocked.
	var cachedCount int
	require.NoError(t, cache.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_cached_sessions`).Scan(&cachedCount))
	assert.Equal(t, 2, cachedCount)

	_, err = held.ExecContext(ctx, `COMMIT`)
	require.NoError(t, err)
	require.NoError(t, held.Close())
	released = true

	outcome := <-done
	require.NoError(t, outcome.err)
	assert.Equal(t, 37, outcome.result.Totals.InputTokens)
}

// Reproduces continuous live Codex sync updating a session's rollup between
// prepareUsageWindow and UsageRollupQuery on every attempt.
func TestUsageSummarySurvivesContinuousLiveSyncBeforeRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		journal bool
	}{
		{name: "non-journaled unclaimed timezone", journal: false},
		{name: "warm journaled timezone", journal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testDB(t)
			ctx := t.Context()
			const day = "2026-08-10T09:00:00Z"
			started := day
			for _, id := range []string{"codex:live", "codex:stable"} {
				coretest.InsertSession(t, database.DB, id, "project", func(session *db.Session) {
					session.StartedAt = &started
					session.Agent = "codex"
				})
				require.NoError(t, database.InsertMessages(ctx, []db.Message{{
					SessionID: id, Ordinal: 0, Role: "assistant",
					Timestamp: day, Model: "model-a",
					TokenUsage: json.RawMessage(`{"input_tokens":10}`),
				}}))
			}

			filter := UsageFilter{
				From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
				Agent: "codex", Breakdowns: true,
			}
			var cache *UsageCache
			if tc.journal {
				cache = warmJournaledUsage(t, database, filter)
			} else {
				_, err := database.GetDailyUsageUncached(ctx, filter)
				require.NoError(t, err)
				databaseID, err := database.GetDatabaseID(ctx)
				require.NoError(t, err)
				cache, err = database.UsageCache.Generation(ctx, databaseID)
				require.NoError(t, err)
				_, err = cache.DB.ExecContext(ctx, `UPDATE usage_rollup_timezones SET change_revision = NULL`)
				require.NoError(t, err)
			}

			// Drive notification fills + rollup refreshes synchronously right
			// before every UsageRollupQuery read, simulating continuous
			// incremental sync on codex:live across every retry attempt.
			database.usageBackfillMu.Lock()
			database.usageBackfillEnabled = true
			database.usageBackfillMu.Unlock()

			var writes atomic.Int32
			filter.Progress = func(phase string) {
				if phase != "Reading cached daily totals" {
					return
				}
				ordinal := int(writes.Add(1))
				require.NoError(t, database.InsertMessages(ctx, []db.Message{{
					SessionID: "codex:live", Ordinal: ordinal, Role: "assistant",
					Timestamp: "2026-08-10T10:00:00Z", Model: "model-a",
					TokenUsage: json.RawMessage(`{"input_tokens":5}`),
				}}))
				cache.Fill.processNotificationBatch(map[string]bool{"codex:live": true}, false)
			}
			var journaledRead atomic.Bool
			database.UsageCache.usageWindowObserver.afterRead = func(journaled bool) {
				journaledRead.Store(journaled)
			}

			got, err := database.GetDailyUsageUncached(ctx, filter)
			require.NoError(t, err)
			totalWrites := int(writes.Load())
			require.GreaterOrEqual(t, totalWrites, 3, "strict attempts should recapture before forward-install fallback")
			if tc.journal {
				// The first forward-tolerant attempt must succeed on the fast
				// journaled path instead of falling back to a full-window scan.
				assert.Equal(t, 3, totalWrites)
				assert.True(t, journaledRead.Load(), "warm read should stay journaled")
			}
			assert.Equal(t, 20+5*totalWrites, got.Totals.InputTokens)
		})
	}
}

// Forward-install tolerance on retry must still reject delayed installs from
// older archive snapshots and installs built under a different pricing catalog,
// and must apply refreshed baked metadata/filter membership from accepted
// forward installs.
func TestUsageRollupForwardInstallSafety(t *testing.T) {
	t.Run("rejects older revision and foreign pricing", func(t *testing.T) {
		database := testDB(t)
		ctx := t.Context()
		const day = "2026-08-10T09:00:00Z"
		seedLiveWriteSession(t, database, "session-a", "keep", day, 0, 10)
		filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
		snapshot, err := database.CaptureUsageQuery(ctx, filter, UsageQueryKindToken)
		require.NoError(t, err)
		cache, err := database.UsageCache.Generation(ctx, snapshot.DatabaseID)
		require.NoError(t, err)
		fills, err := cache.Fill.Ensure(ctx, snapshot.Versions, 0)
		require.NoError(t, err)
		resolver := export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest)
		installs, _, err := cache.Rollup.Ensure(ctx, snapshot, fills, resolver)
		require.NoError(t, err)
		required := installs["session-a"]

		prepared := UsagePreparedWindow{
			Snapshot:             snapshot,
			Installs:             installs,
			allowForwardInstalls: true,
		}

		// A delayed install from an older archive revision must be rejected.
		_, err = cache.DB.ExecContext(ctx, `UPDATE usage_rollup_installs
			SET install_revision = install_revision + 1, source_change_revision = ?
			WHERE id = ?`, snapshot.ChangeRevision-1, required.ID)
		require.NoError(t, err)
		_, err = cache.UsageRollupQuery(ctx, prepared, filter, resolver, 0)
		require.ErrorIs(t, err, errUsageCacheSourceChanged)

		// A forward install under a different pricing catalog must be rejected.
		_, err = cache.DB.ExecContext(ctx, `UPDATE usage_rollup_installs
			SET source_change_revision = ?, source_pricing = 'other-catalog'
			WHERE id = ?`, snapshot.ChangeRevision+1, required.ID)
		require.NoError(t, err)
		_, err = cache.UsageRollupQuery(ctx, prepared, filter, resolver, 0)
		require.ErrorIs(t, err, errUsageCacheSourceChanged)

		// A forward install with a mismatched pricing hash must be rejected.
		_, err = cache.DB.ExecContext(ctx, `UPDATE usage_rollup_installs
			SET source_pricing = ?, pricing_hash = 'stale-hash'
			WHERE id = ?`, snapshot.PricingIdentity, required.ID)
		require.NoError(t, err)
		_, err = cache.UsageRollupQuery(ctx, prepared, filter, resolver, 0)
		require.ErrorIs(t, err, errUsageCacheSourceChanged)
	})

	t.Run("refreshes baked project filter on forward install", func(t *testing.T) {
		database := testDB(t)
		ctx := t.Context()
		const day = "2026-08-10T09:00:00Z"
		seedLiveWriteSession(t, database, "moving", "keep", day, 0, 10)
		seedLiveWriteSession(t, database, "steady", "keep", day, 0, 20)
		filter := UsageFilter{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			Project: "keep", SkipSessionCounts: true,
		}
		snapshot, err := database.CaptureUsageQuery(ctx, filter, UsageQueryKindToken)
		require.NoError(t, err)
		cache, err := database.UsageCache.Generation(ctx, snapshot.DatabaseID)
		require.NoError(t, err)
		fills, err := cache.Fill.Ensure(ctx, snapshot.Versions, 0)
		require.NoError(t, err)
		resolver := export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest)
		installs, _, err := cache.Rollup.Ensure(ctx, snapshot, fills, resolver)
		require.NoError(t, err)

		// Move "moving" out of project "keep" and rebuild its rollup at a newer revision.
		_, err = database.Writer().ExecContext(ctx, `UPDATE sessions SET project = 'other' WHERE id = 'moving'`)
		require.NoError(t, err)
		database.usageBackfillMu.Lock()
		database.usageBackfillEnabled = true
		database.usageBackfillMu.Unlock()
		cache.Fill.processNotificationBatch(map[string]bool{"moving": true}, false)

		prepared := UsagePreparedWindow{
			Snapshot:             snapshot,
			Installs:             installs,
			allowForwardInstalls: true,
		}
		facts, err := cache.UsageRollupQuery(ctx, prepared, filter, resolver, 0)
		require.NoError(t, err)
		daily, err := database.AssembleDailyUsageFacts(ctx, filter, facts, resolver)
		require.NoError(t, err)
		assert.Equal(t, 20, daily.Totals.InputTokens)
	})
}
