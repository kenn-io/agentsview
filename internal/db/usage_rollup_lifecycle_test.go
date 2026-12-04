//go:build fts5

package db

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestUsageQueryIntervals(t *testing.T) {
	day := usageQueryInterval{
		FromMillis:    time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC).UnixMilli(),
		ToMillis:      time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC).UnixMilli(),
		FromLocalDate: "2026-09-06", ToLocalDate: "2026-09-06",
	}
	assert.Equal(t, []usageQueryInterval{day}, usageQueryIntervals(UsageFilter{From: "2026-09-06", To: "2026-09-06", Timezone: "America/Santiago"}))
	fromOnly := day
	fromOnly.ToMillis, fromOnly.ToLocalDate = math.MaxInt64, ""
	assert.Equal(t, []usageQueryInterval{fromOnly}, usageQueryIntervals(UsageFilter{From: "2026-09-06", Timezone: "America/Santiago"}))
	toOnly := day
	toOnly.FromMillis, toOnly.FromLocalDate = math.MinInt64, "0000-01-01"
	assert.Equal(t, []usageQueryInterval{toOnly}, usageQueryIntervals(UsageFilter{To: "2026-09-06", Timezone: "America/Santiago"}))
}

func TestUsageTimezoneIdentityUsesNamedZone(t *testing.T) {
	loc, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	intervals := usageQueryIntervals(UsageFilter{
		From: "2026-03-07", To: "2026-03-09", Timezone: "America/Chicago",
	})

	got := usageTimezoneIdentityFor(loc, intervals)

	assert.Equal(t, "America/Chicago", got.Name)
	assert.NotEmpty(t, got.IntervalFingerprint)
	assert.Equal(t, "America/Chicago:"+got.IntervalFingerprint, got.Key)
}

func TestUsageTimezoneRuleFingerprintTracksNamedZoneRules(t *testing.T) {
	left := usageTimezoneRuleFingerprint(
		"Named/Zone", time.FixedZone("Named/Zone", -6*60*60))
	right := usageTimezoneRuleFingerprint(
		"Named/Zone", time.FixedZone("Named/Zone", 9*60*60))

	assert.NotEqual(t, left, right,
		"changed named-zone rules must select a new rollup generation")
}

// testTZifSingleTransition builds a TZif v1 zone that switches from UTC+0
// "AAA" to UTC+1 "BBB" at the given Unix instant.
func testTZifSingleTransition(t *testing.T, transition int64) *time.Location {
	t.Helper()

	var buf bytes.Buffer
	buf.WriteString("TZif")
	buf.Write(make([]byte, 16))
	for _, count := range []uint32{0, 0, 0, 1, 2, 8} {
		require.NoError(t, binary.Write(&buf, binary.BigEndian, count))
	}
	require.NoError(t, binary.Write(&buf, binary.BigEndian, int32(transition)))
	buf.WriteByte(1)
	require.NoError(t, binary.Write(&buf, binary.BigEndian, int32(0)))
	buf.Write([]byte{0, 0})
	require.NoError(t, binary.Write(&buf, binary.BigEndian, int32(3600)))
	buf.Write([]byte{1, 4})
	buf.WriteString("AAA\x00BBB\x00")
	location, err := time.LoadLocationFromTZData("Test/Zone", buf.Bytes())
	require.NoError(t, err)
	return location
}

func TestUsageTimezoneRuleFingerprintTracksTransitionInstants(t *testing.T) {
	tuesday := time.Date(1990, 6, 12, 3, 0, 0, 0, time.UTC).Unix()
	wednesday := time.Date(1990, 6, 13, 3, 0, 0, 0, time.UTC).Unix()

	left := usageTimezoneRuleFingerprint(
		"Test/Zone", testTZifSingleTransition(t, tuesday))
	right := usageTimezoneRuleFingerprint(
		"Test/Zone", testTZifSingleTransition(t, wednesday))

	assert.NotEqual(t, left, right,
		"a zoneinfo update that moves a transition must change the fingerprint")
}

func TestUsageTimezoneRuleFingerprintSeparatesAnonymousLocalRules(t *testing.T) {
	left := usageTimezoneRuleFingerprint(
		"Local", time.FixedZone("Local", -6*60*60))
	right := usageTimezoneRuleFingerprint(
		"Local", time.FixedZone("Local", 9*60*60))

	assert.NotEqual(t, left, right)
}

func TestUsageTimezoneIdentityIsIndependentOfQueryWindow(t *testing.T) {
	location, err := time.LoadLocation("America/Denver")
	require.NoError(t, err)
	short := usageTimezoneIdentityFor(location, []usageQueryInterval{{
		FromMillis: 0, ToMillis: 86_400_000,
		FromLocalDate: "2026-01-01", ToLocalDate: "2026-01-01",
	}})
	long := usageTimezoneIdentityFor(location, []usageQueryInterval{{
		FromMillis: 0, ToMillis: 2_592_000_000,
		FromLocalDate: "2026-01-01", ToLocalDate: "2026-01-30",
	}})
	assert.Equal(t, short, long)
}

func TestUsageLocationNameDoesNotRewriteAnonymousFixedZone(t *testing.T) {
	assert.Equal(t, "Local", usageLocationName(time.FixedZone("Local", -6*60*60)))
}

func TestUsageTimezoneIdentityCachesPerZoneNameNotPerPointer(t *testing.T) {
	first, err := time.LoadLocation("Pacific/Chatham")
	require.NoError(t, err)
	second, err := time.LoadLocation("Pacific/Chatham")
	require.NoError(t, err)

	assert.Equal(t, usageTimezoneIdentityFor(first, nil),
		usageTimezoneIdentityFor(second, nil))

	entries := 0
	usageTimezoneIdentityCache.Range(func(_, value any) bool {
		if value.(usageTimezoneIdentity).Name == "Pacific/Chatham" {
			entries++
		}
		return true
	})
	assert.Equal(t, 1, entries,
		"repeated LoadLocation calls for one zone must share a cache entry")
}

func TestUsageTimezoneIdentitySurvivesLocalInitialization(t *testing.T) {
	before := usageTimezoneIdentityFor(time.Local, nil) //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	_, _ = time.Now().In(time.Local).Zone()             //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	after := usageTimezoneIdentityFor(time.Local, nil)  //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	assert.Equal(t, before, after)
}

// setUsageLocalLocation pins the resolved local zone and clears identities
// cached under the previous resolution.
func setUsageLocalLocation(t *testing.T, location *time.Location) {
	t.Helper()
	previous := usageLocalLocation
	usageLocalLocation = func() *time.Location { return location }
	usageTimezoneIdentityCache.Clear()
	t.Cleanup(func() {
		usageLocalLocation = previous
		usageTimezoneIdentityCache.Clear()
	})
}

func TestUsageLocalRequestsShareNamedZoneIdentity(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	setUsageLocalLocation(t, newYork)
	want := usageTimezoneIdentityFor(newYork, nil)
	require.Equal(t, "America/New_York", want.Name)

	for _, filter := range []UsageFilter{
		{}, {Timezone: "Local"}, {Timezone: "America/New_York"},
	} {
		got := usageTimezoneIdentityFor(filter.Location(), nil)
		assert.Equal(t, want.Key, got.Key, "timezone %q", filter.Timezone)
	}
	assert.Equal(t, "UTC", usageTimezoneIdentityFor(
		UsageFilter{Timezone: "UTC"}.Location(), nil).Name)
}

func TestUsageCacheBackfillPrunesStaleLocalTimezones(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	anonymous := time.FixedZone("Local", -5*60*60)
	tests := []struct {
		name      string
		local     *time.Location
		wantKept  []string
		wantGone  []string
		wantZones []string
	}{
		{
			name:      "resolved local zone prunes unnamed sets",
			local:     newYork,
			wantKept:  []string{"named"},
			wantGone:  []string{"local-old", "local-current"},
			wantZones: []string{"America/New_York"},
		},
		{
			name:      "unresolved local zone keeps its own set",
			local:     anonymous,
			wantKept:  []string{"named", "local-current"},
			wantGone:  []string{"local-old"},
			wantZones: []string{"Local", "America/New_York"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usageTimezoneIdentityCache.Clear()
			t.Cleanup(usageTimezoneIdentityCache.Clear)
			database := testDB(t)
			seedUsageSnapshotSession(t, database, "session", "project-a",
				"2026-08-10T09:00:00Z", 0, 10, "model-a")
			snapshot, fills, cache := prepareUsageRollupTest(t, database)
			// The real install path seeds each set, so the fixture tracks the schema.
			install := func(location *time.Location) string {
				zoned := snapshot
				zoned.location = location
				_, _, err := cache.rollup.Ensure(t.Context(), zoned, fills,
					export.NewPricingResolver(zoned.PricingRows))
				require.NoError(t, err)
				return usageTimezoneIdentityFor(location, nil).Key
			}
			named := install(newYork)
			current := install(anonymous)
			require.Equal(t, "local:", current[:len("local:")])
			_, err := cache.db.ExecContext(t.Context(), `UPDATE usage_rollup_timezones
				SET timezone_key = 'local:old' WHERE timezone_key = ?`, current)
			require.NoError(t, err)
			install(anonymous)
			keys := map[string]string{
				"named": named, "local-current": current, "local-old": "local:old",
			}
			require.Equal(t, 3, usageCacheCount(t, cache, "usage_rollup_installs"))
			require.Equal(t, 3, usageCacheCount(t, cache, "usage_rollup_days"))

			snapshot.location = tt.local
			zone, err := readUsageZoneCoverage(t.Context(), cache.db, usageTimezoneIdentityFor(snapshot.location, nil).Key)
			require.NoError(t, err)
			require.NoError(t, runCapturedUsageBackfill(t, database, snapshot, zone.installSeq))
			locations, err := usageBackfillLocations(t.Context(), cache, tt.local)
			require.NoError(t, err)

			names := make([]string, 0, len(locations))
			for _, location := range locations {
				names = append(names, location.String())
			}
			assert.Equal(t, tt.wantZones, names)
			installsFor := func(key string) int {
				var count int
				require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(*)
					FROM usage_rollup_installs i JOIN usage_rollup_timezones tz
					  ON tz.id = i.timezone_id
					WHERE tz.timezone_key = ?`, key).Scan(&count))
				return count
			}
			for _, label := range tt.wantKept {
				assert.Equal(t, 1, installsFor(keys[label]), label)
			}
			for _, label := range tt.wantGone {
				assert.Zero(t, installsFor(keys[label]), label)
			}
			kept := len(tt.wantKept)
			assert.Equal(t, kept, usageCacheCount(t, cache, "usage_rollup_timezones"))
			assert.Equal(t, kept, usageCacheCount(t, cache, "usage_rollup_installs"),
				"pruned timezones must cascade to their installs")
			assert.Equal(t, kept, usageCacheCount(t, cache, "usage_rollup_days"),
				"pruned timezones must cascade to their days")
			assertUsageDayTotals(t, cache)
		})
	}
}

func TestUsageRollupSameZoneBuildsRunOneAtATime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		queued    int
		warmRead  bool
		abandoned bool
	}{
		{name: "overlapping sessions", queued: 1},
		{name: "warm reads with queued builds", queued: readerMaxOpenConns, warmRead: true},
		{name: "abandoned queued chunk", queued: 1, abandoned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testDB(t)
			for i := range tc.queued + 1 {
				seedUsageSnapshotSession(t, database, fmt.Sprintf("session-%d", i), "project-a",
					"2026-08-10T09:00:00Z", 0, 10, "model-a")
			}
			snapshot, fills, cache := prepareUsageRollupTest(t, database)
			filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
			var warm DailyUsageResult
			if tc.warmRead {
				var err error
				warm, err = database.GetDailyUsage(t.Context(), filter)
				require.NoError(t, err)
				require.NotEmpty(t, warm.Daily)
			}
			snapshot.location = time.FixedZone("queued-builds", 3600)
			held := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			started := make(chan struct{}, tc.queued+1)
			var builds atomic.Int32
			cache.rollup.observer.beforeEnsure = func() { started <- struct{}{} }
			cache.rollup.observer.beforeInstall = func([]usageRollupBuild) {
				if builds.Add(1) == 1 {
					close(held)
					<-release
				}
			}
			type outcome struct {
				installs map[string]usageRollupInstall
				err      error
			}
			start := func(ctx context.Context, batch usageQuerySnapshot) <-chan outcome {
				done := make(chan outcome, 1)
				go func() {
					installs, _, err := cache.rollup.Ensure(ctx, batch, fills,
						export.NewPricingResolver(batch.PricingRows))
					done <- outcome{installs, err}
				}()
				return done
			}
			first := snapshot
			if tc.abandoned {
				first.Sessions = snapshot.Sessions[:1]
				first.Versions = snapshot.Versions[:1]
			}
			firstDone := start(t.Context(), first)
			<-held
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			queuedDone := make([]<-chan outcome, 0, tc.queued)
			var batch usageQuerySnapshot
			for i := range tc.queued {
				batch = snapshot
				batch.Sessions = snapshot.Sessions[i+1 : i+2]
				batch.Versions = snapshot.Versions[i+1 : i+2]
				queuedDone = append(queuedDone, start(ctx, batch))
			}
			for range tc.queued + 1 {
				<-started
			}
			var abandonedCall *usageRollupCall
			if tc.abandoned {
				catalogHash, err := usagePricingIdentity(snapshot.PricingRows)
				require.NoError(t, err)
				cache.rollup.mu.Lock()
				abandonedCall = cache.rollup.calls[usageRollupCallKey(batch, fills, catalogHash)]
				cache.rollup.mu.Unlock()
				require.NotNil(t, abandonedCall)
				cancel()
				require.ErrorIs(t, (<-queuedDone[0]).err, context.Canceled)
			}
			if tc.warmRead {
				readCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				got, err := database.GetDailyUsage(readCtx, filter)
				require.NoError(t, err, "queued cold builds blocked a warm usage read")
				assert.Equal(t, warm.Daily, got.Daily)
			}
			assert.Equal(t, int32(1), builds.Load(), "the first build must hold the timezone slot")
			release <- struct{}{}
			one := <-firstDone
			require.NoError(t, one.err)
			if tc.abandoned {
				<-abandonedCall.done
				var installed int
				require.NoError(t, cache.db.QueryRowContext(t.Context(),
					`SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id = ?`,
					batch.Sessions[0].ID).Scan(&installed))
				assert.Zero(t, installed, "the abandoned chunk must leave its session uninstalled")
			} else {
				for i, done := range queuedDone {
					two := <-done
					require.NoError(t, two.err)
					id := snapshot.Sessions[i+1].ID
					require.Contains(t, two.installs, id)
					assert.Equal(t, one.installs[id], two.installs[id])
				}
			}
			assert.Equal(t, int32(1), builds.Load(), "queued chunks must reuse installs or skip abandoned work")
		})
	}
}

func TestUsageRollupBuildsBatchesInParallel(t *testing.T) {
	database := testDB(t)
	seedUsageBatchSessions(t, database, usageFillInstallBatchSize+1,
		time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC))
	snapshot, fills, cache := prepareUsageRollupTest(t, database)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	both := make(chan struct{})
	var attempts atomic.Int32
	cache.rollup.observer.beforeAttempt = func(map[string]usageFillResult) {
		// Each batch waits here until the other batch has started building.
		if attempts.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-ctx.Done():
		}
	}
	var sizes []int
	cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
		sizes = append(sizes, len(builds))
	}
	installs, _, err := cache.rollup.Ensure(ctx, snapshot, fills,
		export.NewPricingResolver(snapshot.PricingRows))
	require.NoError(t, err, "the second batch must build while the first one builds")
	assert.Len(t, installs, usageFillInstallBatchSize+1)
	assert.Equal(t, []int{usageFillInstallBatchSize, 1}, sizes, "batches install in order")
}

func TestUsageBackfillHoldJoinsRollup(t *testing.T) {
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "session", "project-a", "2026-08-10T09:00:00Z", 0, 10, "model-a")
	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	// Start regexp2's process-wide timeout clock outside the synctest bubble.
	pattern := regexp2.MustCompile("model")
	pattern.MatchTimeout = time.Minute
	_, err = pattern.MatchString("model")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		started, unblock := make(chan struct{}), make(chan struct{})
		var once sync.Once
		cache.rollup.observer.beforeAttempt = func(map[string]usageFillResult) {
			once.Do(func() { close(started); <-unblock })
		}
		require.NoError(t, database.StartUsageCacheBackfill(t.Context()))
		<-started
		held := make(chan func(), 1)
		go func() { held <- database.HoldUsageCacheBackfill() }()
		synctest.Wait()
		var release func()
		select {
		case release = <-held:
			assert.Fail(t, "hold returned while its rollup was still building")
		default:
		}
		close(unblock)
		if release == nil {
			release = <-held
		}
		release()
		require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
		database.StopUsageCacheBackfill()
		database.usageBackfillMu.Lock()
		database.usageBackfillDone = nil
		database.usageBackfillCancel = nil
		database.usageBackfillMu.Unlock()
	})
}

func TestUsageRollupInstallsInBoundedBatches(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_first=%t", cancelFirst), func(t *testing.T) {
			database := testDB(t)
			seedUsageBatchSessions(t, database, usageFillInstallBatchSize+1,
				time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC))
			snapshot, fills, cache := prepareUsageRollupTest(t, database)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var sizes []int
			var cancelledCall *usageRollupCall
			callerReturned := make(chan struct{})
			cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
				sizes = append(sizes, len(builds))
				if cancelFirst && len(sizes) == 1 {
					cache.rollup.mu.Lock()
					for _, call := range cache.rollup.calls {
						cancelledCall = call
					}
					cache.rollup.mu.Unlock()
					// Cancellation leaves this detached batch to commit for the next request.
					cancel()
					// Wait until the caller unregisters before allowing later batches
					// to check whether anyone still needs them.
					<-callerReturned
				}
			}
			ensureResult := make(chan error, 1)
			go func() {
				_, _, err := cache.rollup.Ensure(ctx, snapshot, fills,
					export.NewPricingResolver(snapshot.PricingRows))
				close(callerReturned)
				ensureResult <- err
			}()
			err := <-ensureResult
			if cancelFirst {
				require.ErrorIs(t, err, context.Canceled)
				require.NotNil(t, cancelledCall)
				<-cancelledCall.done
				require.NoError(t, cancelledCall.err)
				assert.Equal(t, []int{256}, sizes)
				assert.Equal(t, 256, usageCacheCount(t, cache, "usage_rollup_installs"))
				_, _, err = cache.rollup.Ensure(t.Context(), snapshot, fills,
					export.NewPricingResolver(snapshot.PricingRows))
			}
			require.NoError(t, err)
			assert.Equal(t, []int{256, 1}, sizes)
			assert.Equal(t, 257, usageCacheCount(t, cache, "usage_rollup_installs"))
			result, err := database.GetDailyUsage(t.Context(), UsageFilter{
				From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			})
			require.NoError(t, err)
			var total int
			for _, day := range result.Daily {
				total += day.InputTokens
			}
			assert.Equal(t, 257, total)
		})
	}
}

func TestUsageRollupCompletionWaitsForCallRemoval(t *testing.T) {
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "session", "project-a",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	snapshot, fills, cache := prepareUsageRollupTest(t, database)
	started := make(chan struct{})
	cache.rollup.observer.beforeInstall = func([]usageRollupBuild) {
		cache.rollup.mu.Lock()
		close(started)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := cache.rollup.Ensure(t.Context(), snapshot, fills,
			export.NewPricingResolver(snapshot.PricingRows))
		done <- err
	}()
	<-started
	func() {
		defer cache.rollup.mu.Unlock()
		// Hold call removal until the worker has finished writing the rollup.
		require.Eventually(t, func() bool {
			return usageCacheCount(t, cache, "usage_rollup_installs") == 1
		}, 5*time.Second, time.Millisecond)
		select {
		case <-done:
			require.FailNow(t, "a completed request must be removed before its caller can request another rollup")
		case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held rollup mutex keeps call removal and completion waiting
		}
	}()
	require.NoError(t, <-done)
}

func TestUsageRollupCallKeyIncludesCursorHighWater(t *testing.T) {
	snapshot := usageQuerySnapshot{CursorHighWater: 1, location: time.UTC}
	first := usageRollupCallKey(snapshot, nil, "pricing")
	snapshot.CursorHighWater = 2
	second := usageRollupCallKey(snapshot, nil, "pricing")
	assert.NotEqual(t, first, second)
}

func TestUsageRollupCallKeyIncludesBakedSessionMetadata(t *testing.T) {
	snapshot := usageQuerySnapshot{
		location: time.UTC,
		Versions: []usageSourceVersion{{SessionID: "session-a"}},
		Sessions: []usageQuerySession{{
			ID: "session-a", Agent: "codex", StartedAt: "2026-08-10T08:00:00Z",
		}},
	}
	fills := map[string]usageFillResult{
		"session-a": {InstallRevision: 1},
	}

	original := usageRollupCallKey(snapshot, fills, "pricing")
	snapshot.Sessions[0].Agent = "claude"
	agentChanged := usageRollupCallKey(snapshot, fills, "pricing")
	snapshot.Sessions[0].StartedAt = "2026-08-11T08:00:00Z"
	startedAtChanged := usageRollupCallKey(snapshot, fills, "pricing")

	assert.NotEqual(t, original, agentChanged)
	assert.NotEqual(t, agentChanged, startedAtChanged)
}

func TestUsageRollupCallKeyTracksOnlyGroupedSessionNames(t *testing.T) {
	for _, groupKey := range []string{"", "daily:job"} {
		t.Run(groupKey, func(t *testing.T) {
			snapshot := usageQuerySnapshot{
				location: time.UTC,
				Versions: []usageSourceVersion{{SessionID: "session-a"}},
				Sessions: []usageQuerySession{{ID: "session-a", GroupKey: groupKey, SessionName: "Original report · run"}},
			}
			before := usageRollupCallKey(snapshot, nil, "pricing")
			baked := bakedUsageSession(snapshot.Sessions[0])
			snapshot.Sessions[0].SessionName = "Renamed report · run"
			after := usageRollupCallKey(snapshot, nil, "pricing")
			if groupKey == "" {
				assert.Empty(t, baked.GroupLabel)
				assert.Equal(t, baked, bakedUsageSession(snapshot.Sessions[0]))
				assert.Equal(t, before, after)
			} else {
				assert.Equal(t, "Original report", baked.GroupLabel)
				assert.Equal(t, "Renamed report", bakedUsageSession(snapshot.Sessions[0]).GroupLabel)
				assert.NotEqual(t, before, after)
			}
		})
	}
}

func TestUsagePricingHashTracksPricingSemantics(t *testing.T) {
	base := []export.EffectivePricingRow{{
		ModelPattern: "model-*",
		Rates: export.ModelRates{
			InputPerMTok:      money.Money{Microdollars: 1_000_000},
			OutputPerMTok:     money.Money{Microdollars: 2_000_000},
			CacheWritePerMTok: money.Money{Microdollars: 3_000_000},
			CacheReadPerMTok:  money.Money{Microdollars: 4_000_000},
			Source:            export.PricingRowSourceCustom,
			Bands: []export.PricingBand{{
				AboveInputTokens: 200_000,
				InputPerMTok:     money.Money{Microdollars: 5_000_000},
				OutputPerMTok:    money.Money{Microdollars: 6_000_000},
			}},
		},
	}}
	original, err := export.EffectivePricingDigest(base)
	require.NoError(t, err)
	identical, err := export.EffectivePricingDigest(cloneEffectivePricingRowsForTest(base))
	require.NoError(t, err)
	assert.Equal(t, original, identical)
	reordered := cloneEffectivePricingRowsForTest(base)
	reordered = append(reordered, export.EffectivePricingRow{
		ModelPattern: "another-*",
		Rates: export.ModelRates{
			InputPerMTok: money.Money{Microdollars: 7_000_000},
		},
	})
	forward, err := export.EffectivePricingDigest(reordered)
	require.NoError(t, err)
	slices.Reverse(reordered)
	reversed, err := export.EffectivePricingDigest(reordered)
	require.NoError(t, err)
	assert.Equal(t, forward, reversed, "pricing order must not invalidate rollups")

	tests := map[string]func([]export.EffectivePricingRow){
		"pattern": func(rows []export.EffectivePricingRow) {
			rows[0].ModelPattern = "other-*"
		},
		"input rate": func(rows []export.EffectivePricingRow) {
			rows[0].Rates.InputPerMTok.Microdollars++
		},
		"band threshold": func(rows []export.EffectivePricingRow) {
			rows[0].Rates.Bands[0].AboveInputTokens++
		},
		"band rate": func(rows []export.EffectivePricingRow) {
			rows[0].Rates.Bands[0].OutputPerMTok.Microdollars++
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			changed := cloneEffectivePricingRowsForTest(base)
			mutate(changed)
			got, err := export.EffectivePricingDigest(changed)
			require.NoError(t, err)
			assert.NotEqual(t, original, got)
		})
	}
}

func TestUsageQuerySnapshotPinsPricingRows(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.UpsertModelPricing([]ModelPricing{{
		ModelPattern: "snapshot-model",
		InputPerMTok: money.Money{Microdollars: 1_000_000},
	}}))

	before, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	beforeRate := effectivePricingRateForTest(t, before.PricingRows, "snapshot-model")

	require.NoError(t, database.UpsertModelPricing([]ModelPricing{{
		ModelPattern: "snapshot-model",
		InputPerMTok: money.Money{Microdollars: 9_000_000},
	}}))
	after, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	afterRate := effectivePricingRateForTest(t, after.PricingRows, "snapshot-model")

	assert.Equal(t, int64(1_000_000), beforeRate.InputPerMTok.Microdollars)
	assert.Equal(t, int64(9_000_000), afterRate.InputPerMTok.Microdollars)
}

func TestUsageRollupAgentChangeInvalidatesInstalledRows(t *testing.T) {
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	for _, id := range []string{"rollup-session", "rollup-peer"} {
		insertSession(t, database, id, "project-a", func(session *Session) {
			session.Agent = "codex"
			session.StartedAt = &started
		})
	}
	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		{
			SessionID: "rollup-session", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model-a",
			TokenUsage: json.RawMessage(`{"input_tokens":2,"output_tokens":3}`),
			SourceUUID: "shared-source",
		},
		{
			SessionID: "rollup-peer", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:01:00Z", Model: "model-a",
			TokenUsage: json.RawMessage(`{"input_tokens":2,"output_tokens":3}`),
			SourceUUID: "shared-source",
		},
	}))

	firstSnapshot, firstFills, cache := prepareUsageRollupTest(t, database)
	first, _, err := cache.rollup.Ensure(
		t.Context(), firstSnapshot, firstFills,
		export.NewPricingResolver(firstSnapshot.PricingRows),
	)
	require.NoError(t, err)
	firstInstall := first["rollup-session"]
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}
	beforeDaily, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 2, beforeDaily.Totals.InputTokens,
		"same-agent source identities deduplicate")
	assert.Equal(t, 3, beforeDaily.Totals.OutputTokens)

	var beforeVersion usageSourceVersion
	for _, version := range firstSnapshot.Versions {
		if version.SessionID == "rollup-session" {
			beforeVersion = version
			break
		}
	}
	require.Equal(t, "rollup-session", beforeVersion.SessionID)
	_, err = database.getWriter().Exec(t.Context(), `UPDATE sessions SET agent = 'claude'
		WHERE id = 'rollup-session'`)
	require.NoError(t, err)
	secondSnapshot, secondFills, _ := prepareUsageRollupTest(t, database)
	var afterVersion usageSourceVersion
	for _, version := range secondSnapshot.Versions {
		if version.SessionID == "rollup-session" {
			afterVersion = version
			break
		}
	}
	require.Equal(t, "rollup-session", afterVersion.SessionID)
	assert.True(t, beforeVersion.Equal(afterVersion),
		"agent is intentionally outside the normalized-facts fingerprint")

	second, _, err := cache.rollup.Ensure(
		t.Context(), secondSnapshot, secondFills,
		export.NewPricingResolver(secondSnapshot.PricingRows),
	)
	require.NoError(t, err)
	assert.Greater(t, second["rollup-session"].InstallRevision,
		firstInstall.InstallRevision)
	afterDaily, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 4, afterDaily.Totals.InputTokens,
		"changing the baked agent must split the source identity groups")
	assert.Equal(t, 6, afterDaily.Totals.OutputTokens)
}

func TestUsageRollupStartedAtChangeInvalidatesInstalledRows(t *testing.T) {
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	insertSession(t, database, "rollup-start", "project-a", func(session *Session) {
		session.Agent = "codex"
		session.StartedAt = &started
	})
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{
		SessionID: "rollup-start", Ordinal: 0, Role: "assistant",
		Model:      "model-a",
		TokenUsage: json.RawMessage(`{"input_tokens":2,"output_tokens":3}`),
	}}))
	_, err := database.getWriter().Exec(t.Context(), `UPDATE sessions
		SET file_mtime = '2099-01-01T00:00:00Z' WHERE id = 'rollup-start'`)
	require.NoError(t, err)

	firstSnapshot, firstFills, cache := prepareUsageRollupTest(t, database)
	first, _, err := cache.rollup.Ensure(
		t.Context(), firstSnapshot, firstFills,
		export.NewPricingResolver(firstSnapshot.PricingRows),
	)
	require.NoError(t, err)
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-11", Timezone: "UTC",
	}
	beforeDaily, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Len(t, beforeDaily.Daily, 1)
	assert.Equal(t, "2026-08-10", beforeDaily.Daily[0].Date)
	_, err = database.getWriter().Exec(t.Context(), `UPDATE sessions
		SET started_at = '2026-08-11T08:30:00Z' WHERE id = 'rollup-start'`)
	require.NoError(t, err)
	secondSnapshot, secondFills, _ := prepareUsageRollupTest(t, database)
	assert.True(t, firstSnapshot.Versions[0].Equal(secondSnapshot.Versions[0]),
		"a later file_mtime masks the started_at change in sync_marker")

	second, _, err := cache.rollup.Ensure(
		t.Context(), secondSnapshot, secondFills,
		export.NewPricingResolver(secondSnapshot.PricingRows),
	)
	require.NoError(t, err)
	assert.Greater(t, second["rollup-start"].InstallRevision,
		first["rollup-start"].InstallRevision)
	afterDaily, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Len(t, afterDaily.Daily, 1)
	assert.Equal(t, "2026-08-11", afterDaily.Daily[0].Date,
		"null-timestamp usage must move with the rebuilt session start")
}

func TestUsageRollupPricingChangeInvalidatesInstalledRows(t *testing.T) {
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	for _, item := range []struct{ id, model string }{
		{"session-a", "model-a"}, {"session-b", "model-b"},
	} {
		insertSession(t, database, item.id, "project-a", func(session *Session) {
			session.StartedAt = &started
		})
		require.NoError(t, database.InsertMessages(t.Context(), []Message{{
			SessionID: item.id, Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: item.model,
			TokenUsage: json.RawMessage(`{"input_tokens":1000000}`),
		}}))
	}
	setUsageModelPrice(t, database, "model-a", 1_000_000)
	setUsageModelPrice(t, database, "model-b", 2_000_000)
	setUsageModelPrice(t, database, "unused-model", 5_000_000)
	ensure := func() (map[string]usageRollupInstall, usageRollupMetrics) {
		snapshot, fills, cache := prepareUsageRollupTest(t, database)
		installs, metrics, err := cache.rollup.Ensure(t.Context(), snapshot, fills,
			export.NewPricingResolver(snapshot.PricingRows))
		require.NoError(t, err)
		return installs, metrics
	}
	first, _ := ensure()

	// A refresh that re-stamps used rows and reprices unused ones changes
	// no session's cost.
	setUsageModelPrice(t, database, "unused-model", 9_000_000)
	_, err := database.getWriter().ExecContext(t.Context(), `UPDATE model_pricing
		SET updated_at = '2030-01-01T00:00:00.000Z'`)
	require.NoError(t, err)
	unchanged, metrics := ensure()
	assert.Equal(t, first["session-a"].InstallRevision, unchanged["session-a"].InstallRevision)
	assert.Equal(t, first["session-b"].InstallRevision, unchanged["session-b"].InstallRevision)
	assert.Zero(t, metrics.DailyRows)

	setUsageModelPrice(t, database, "model-a", 3_000_000)
	repriced, metrics := ensure()
	assert.Greater(t, repriced["session-a"].InstallRevision,
		unchanged["session-a"].InstallRevision)
	assert.Equal(t, unchanged["session-b"].InstallRevision,
		repriced["session-b"].InstallRevision,
		"a session that never used the changed row keeps its rollup")
	assert.Equal(t, int64(1), metrics.DailyRows)

	sessions, err := database.GetTopSessionsByCost(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}, 10)
	require.NoError(t, err)
	costs := make(map[string]int64)
	for _, session := range sessions {
		costs[session.SessionID] = session.Cost.Microdollars
	}
	assert.Equal(t, map[string]int64{
		"session-a": 3_000_000, "session-b": 2_000_000,
	}, costs)
}

func TestUsageRollupConnectedSnapshotChangeRebuildsOnlyChangedSession(t *testing.T) {
	database := testDB(t)
	for index, id := range []string{"session-a", "session-b"} {
		started := []string{"2026-08-10T08:00:00Z", "2026-08-10T08:01:00Z"}[index]
		insertSession(t, database, id, "project-a", func(session *Session) {
			session.Agent = "claude"
			session.StartedAt = &started
		})
	}
	message := func(sessionID string, output int) Message {
		return Message{
			SessionID: sessionID, Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model-a",
			TokenUsage: json.RawMessage(fmt.Sprintf(
				`{"input_tokens":2,"output_tokens":%d}`, output)),
			ClaudeMessageID: "message-id", ClaudeRequestID: "request-id",
		}
	}
	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		message("session-a", 10), message("session-b", 20),
	}))

	firstSnapshot, firstFills, cache := prepareUsageRollupTest(t, database)
	first, _, err := cache.rollup.Ensure(
		t.Context(), firstSnapshot, firstFills,
		export.NewPricingResolver(firstSnapshot.PricingRows),
	)
	require.NoError(t, err)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(),
		"session-b", []Message{message("session-b", 30)},
	))
	secondSnapshot, secondFills, _ := prepareUsageRollupTest(t, database)
	second, _, err := cache.rollup.Ensure(
		t.Context(), secondSnapshot, secondFills,
		export.NewPricingResolver(secondSnapshot.PricingRows),
	)
	require.NoError(t, err)
	assert.Equal(t, first["session-a"].InstallRevision,
		second["session-a"].InstallRevision)
	assert.Greater(t, second["session-b"].InstallRevision,
		first["session-b"].InstallRevision)

	daily, err := database.GetDailyUsage(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, daily.Totals.InputTokens)
	assert.Equal(t, 30, daily.Totals.OutputTokens,
		"the changed sibling must immediately replace the snapshot winner")
}

func TestUsageRollupPublishesOnlyCurrentFactRevisions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		external, account bool
	}{{"local facts", false, false}, {"external facts", true, false}, {"external accounts", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := testDB(t)
			if !tc.account {
				seedUsageSnapshotSession(t, database, "rollup-race", "project-a",
					"2026-08-10T09:00:00Z", 0, 10, "model-a")
			}
			engine := database
			var source *rollupAccountSource
			var reader *UsageCacheReader
			directory := t.TempDir()
			if tc.external {
				databaseID, err := database.GetDatabaseID(t.Context())
				require.NoError(t, err)
				source = &rollupAccountSource{database: database, databaseID: databaseID, revision: 10, output: 10}
				if tc.account {
					source.accounts = []UsageSourceAccount{{ID: 1, Agent: "cursor", Timestamp: "2026-08-10T09:00:00Z", Model: "model-a", OutputTokens: 10, ChargedMicrodollars: 100, DedupKey: "account"}}
				}
				reader, err = NewUsageCacheReader(directory, source)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				engine = reader.engine
			}
			oldSnapshot, oldFills, cache := prepareUsageRollupTest(t, engine)
			owner, oldRevision := "rollup-race", oldFills["rollup-race"].InstallRevision
			if tc.account {
				owner, oldRevision = usageRollupCursorSessionID, oldSnapshot.CursorHighWater
			}
			oldBuilt := make(chan struct{})
			releaseOld := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseOld) })
			t.Cleanup(release)
			var blocked atomic.Bool
			cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
				if !slices.ContainsFunc(builds, func(build usageRollupBuild) bool {
					return build.SessionID == owner && build.FactRevision == oldRevision
				}) ||
					!blocked.CompareAndSwap(false, true) {
					return
				}
				close(oldBuilt)
				<-releaseOld
			}
			type rollupOutcome struct {
				installs map[string]usageRollupInstall
				err      error
			}
			oldDone := make(chan rollupOutcome, 1)
			go func() {
				installs, _, ensureErr := cache.rollup.Ensure(
					t.Context(), oldSnapshot, oldFills,
					export.NewPricingResolver(oldSnapshot.PricingRows))
				oldDone <- rollupOutcome{installs: installs, err: ensureErr}
			}()
			select {
			case <-oldBuilt:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "old rollup did not reach publication")
			}
			if tc.account {
				source.revision = 20
				source.accounts[0].OutputTokens, source.accounts[0].ChargedMicrodollars = 20, 200
				require.NoError(t, cache.fill.replaceExternalAccounts(t.Context(), 20))
			} else {
				tx, err := database.getWriter().BeginTx(t.Context(), nil)
				require.NoError(t, err)
				_, err = tx.ExecContext(t.Context(), `UPDATE messages SET token_usage = '{"output_tokens":20}'
			WHERE session_id = 'rollup-race'`)
				require.NoError(t, err)
				_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET transcript_revision = 'newer'
			WHERE id = 'rollup-race'`)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
				if source != nil {
					source.output = 20
				}
			}
			newSnapshot, newFills, _ := prepareUsageRollupTest(t, engine)
			release()
			var oldOutcome rollupOutcome
			select {
			case oldOutcome = <-oldDone:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "old rollup did not finish")
			}
			if tc.external {
				require.ErrorIs(t, oldOutcome.err, errUsageCacheSourceChanged)
				oldOutcome.installs, _, oldOutcome.err = cache.rollup.Ensure(t.Context(), newSnapshot, newFills, export.NewPricingResolver(newSnapshot.PricingRows))
			}
			require.NoError(t, oldOutcome.err)
			newRevision := newFills[owner].InstallRevision
			if tc.account {
				newRevision = newSnapshot.CursorHighWater
			}
			assert.Equal(t, newRevision, oldOutcome.installs[owner].FactRevision)

			filter := UsageFilter{
				From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			}
			result, err := cache.usageRollupQuery(
				t.Context(), usagePreparedWindow{snapshot: newSnapshot, installs: oldOutcome.installs}, filter,
				export.NewPricingResolver(newSnapshot.PricingRows), 0)
			require.NoError(t, err)
			require.Len(t, result.Groups, 1)
			require.Equal(t, int64(20), result.Groups[0].OutputTokens)
		})
	}
}

func TestUsageRollupDeferredAccountBuilds(t *testing.T) {
	setup := func(t *testing.T, id string) (*DB, *rollupRaceSource, *UsageCacheReader, usageQuerySnapshot, map[string]usageFillResult, *usageCache) {
		t.Helper()
		database := testDB(t)
		seedUsageSnapshotSession(t, database, id, "project-a", "2026-08-10T09:00:00Z", 0, 10, "model-a")
		databaseID, err := database.GetDatabaseID(t.Context())
		require.NoError(t, err)
		source := &rollupRaceSource{}
		source.database, source.databaseID, source.revision = database, databaseID, 10
		source.accounts = []UsageSourceAccount{{ID: 1, Agent: "cursor", Timestamp: "2026-08-10T09:00:00Z", Model: "model-a", OutputTokens: 10, DedupKey: "shared"}}
		reader, err := NewUsageCacheReader(t.TempDir(), source)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		snapshot, fills, cache := prepareUsageRollupTest(t, reader.engine)
		require.True(t, snapshot.exactAccountRevision)
		return database, source, reader, snapshot, fills, cache
	}
	t.Run("overlapping flights", func(t *testing.T) {
		for _, deferredFirst := range []bool{true, false} {
			name := "background first"
			if deferredFirst {
				name = "deferred first"
			}
			t.Run(name, func(t *testing.T) {
				_, _, _, snapshot, fills, cache := setup(t, "rollup-flight")
				started := make(chan int, 2)
				release := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
				unblock := [2]func(){sync.OnceFunc(func() { close(release[0]) }), sync.OnceFunc(func() { close(release[1]) })}
				t.Cleanup(func() { unblock[0](); unblock[1]() })
				var flight atomic.Int32
				cache.rollup.observer.beforeEnsure = func() {
					i := int(flight.Add(1)) - 1
					started <- i
					<-release[i]
				}
				var accountBuilt atomic.Bool
				var accountLoads atomic.Int32
				cache.rollup.observer.beforeAccountBuild = func() { accountLoads.Add(1) }
				cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
					if slices.ContainsFunc(builds, func(build usageRollupBuild) bool { return build.SessionID == usageRollupCursorSessionID }) {
						accountBuilt.Store(true)
					}
				}
				start := func(deferred bool) <-chan error {
					done := make(chan error, 1)
					go func() {
						ctx := t.Context()
						if deferred {
							ctx = withUsageWorkDeferred(ctx)
						}
						_, _, err := cache.rollup.Ensure(ctx, snapshot, fills, export.NewPricingResolver(snapshot.PricingRows))
						done <- err
					}()
					return done
				}
				waitStarted := func(want int) {
					select {
					case got := <-started:
						require.Equal(t, want, got)
					case <-time.After(5 * time.Second):
						require.FailNow(t, "separate rollup flight did not start")
					}
				}
				first := start(deferredFirst)
				waitStarted(0)
				second := start(!deferredFirst)
				waitStarted(1)
				deferredDone, backgroundDone := first, second
				deferredIndex, backgroundIndex := 0, 1
				if !deferredFirst {
					deferredDone, backgroundDone = second, first
					deferredIndex, backgroundIndex = 1, 0
				}
				unblock[deferredIndex]()
				select {
				case err := <-deferredDone:
					require.ErrorIs(t, err, ErrUsageCacheWarming)
				case <-time.After(5 * time.Second):
					require.FailNow(t, "deferred flight did not finish")
				}
				require.False(t, accountBuilt.Load(), "the deferred flight must not build account totals")
				require.Zero(t, accountLoads.Load(), "the deferred flight must not load account totals")
				var accounts int
				require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&accounts))
				require.Zero(t, accounts)
				unblock[backgroundIndex]()
				select {
				case err := <-backgroundDone:
					require.NoError(t, err)
				case <-time.After(5 * time.Second):
					require.FailNow(t, "background flight did not finish")
				}
				require.True(t, accountBuilt.Load())
				require.Equal(t, int32(1), accountLoads.Load())
				require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&accounts))
				require.Equal(t, 1, accounts)
			})
		}
	})
	t.Run("concurrent fill", func(t *testing.T) {
		database, source, reader, snapshot, fills, cache := setup(t, "rollup-race")
		resolver := export.NewPricingResolver(snapshot.PricingRows)
		_, _, err := cache.rollup.Ensure(t.Context(), snapshot, fills, resolver)
		require.NoError(t, err)

		// The foreground request needs a session rollup, but its account rollup is current.
		_, err = database.getWriter().ExecContext(t.Context(), `UPDATE sessions SET project='project-b' WHERE id='rollup-race'`)
		require.NoError(t, err)
		snapshot, fills, _ = prepareUsageRollupTest(t, reader.engine)
		require.True(t, snapshot.exactAccountRevision)
		started := make(chan struct{})
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unblock)
		cache.rollup.observer.beforeEnsure = func() {
			close(started)
			<-release
		}
		var rebuiltAccount atomic.Bool
		var accountLoads atomic.Int32
		cache.rollup.observer.beforeAccountBuild = func() { accountLoads.Add(1) }
		cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
			if slices.ContainsFunc(builds, func(build usageRollupBuild) bool { return build.SessionID == usageRollupCursorSessionID }) {
				rebuiltAccount.Store(true)
			}
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := cache.rollup.Ensure(withUsageWorkDeferred(t.Context()), snapshot, fills, resolver)
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "foreground rollup did not start")
		}

		// A concurrent fill introduces a session key that matches the account row.
		source.key = "shared"
		seedUsageSnapshotSession(t, database, "other-session", "project-a", "2026-08-10T10:00:00Z", 0, 10, "model-a")
		_, _, _ = prepareUsageRollupTest(t, reader.engine)
		var accounts int
		require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&accounts))
		require.Zero(t, accounts, "the concurrent fill must invalidate the account rollup")
		unblock()
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrUsageCacheWarming)
			assert.False(t, rebuiltAccount.Load(), "the foreground request must defer the account rebuild")
			require.Zero(t, accountLoads.Load())
		case <-time.After(10 * time.Second):
			require.FailNow(t, "foreground rollup did not finish")
		}
		cache.rollup.observer.beforeEnsure = nil
		_, _, err = cache.rollup.Ensure(t.Context(), snapshot, fills, resolver)
		require.NoError(t, err)
		require.True(t, rebuiltAccount.Load(), "the background build must install account totals")
		require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_rollup_installs WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&accounts))
		require.Equal(t, 1, accounts)
	})
}

type rollupRaceSource struct {
	rollupAccountSource
	key string
}

func (s *rollupRaceSource) StreamUsage(ctx context.Context, ids []string, emit func(string, usagefacts.Fact) error) (UsageSourceSnapshot, error) {
	for _, id := range ids {
		if err := emit(id, usagefacts.Fact{Source: "session", Model: "model-a", UsesSessionStart: true, OutputTokens: 10, UsageDedupKey: s.key, TokenEligible: true}); err != nil {
			return UsageSourceSnapshot{}, err
		}
	}
	return s.CaptureUsage(ctx, UsageSourceRequest{Filter: UsageFilter{Timezone: "UTC"}})
}

func TestUsageRollupCursorAppendsOnlyNewEvents(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt: "2026-08-11T02:00:00Z", Model: "cursor-model",
		InputTokens: 10, Charged: money.MustParseDollars("0.10"), DedupKey: "cursor-one",
	}}))
	filter := UsageFilter{Timezone: "America/New_York", SkipSessionCounts: true}
	_, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	snapshot, err := database.captureUsageQuery(t.Context(), filter, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	var installID int64
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT id FROM usage_rollup_installs
		WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&installID))
	var builtRows []int
	cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) {
		for _, build := range builds {
			if build.SessionID == usageRollupCursorSessionID {
				builtRows = append(builtRows, len(build.Exceptions))
			}
		}
	}
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt: "2026-08-12T02:00:00Z", Model: "cursor-model",
		InputTokens: 20, Charged: money.MustParseDollars("0.20"), DedupKey: "cursor-two",
	}}))
	daily, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, []int{1}, builtRows, "only the new event should be built")
	var appendedInstallID int64
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT id FROM usage_rollup_installs
		WHERE session_id = ?`, usageRollupCursorSessionID).Scan(&appendedInstallID))
	assert.Equal(t, installID, appendedInstallID)
	assert.Equal(t, 30, daily.Totals.InputTokens)
	assert.Equal(t, money.MustParseDollars("0.30"), daily.Totals.TotalCost)

	// Compare every stored exception column except the install ID with a full rebuild.
	readRows := func() [][]any {
		return usageSpoolFactValues(t, cache.db, `SELECT e.* FROM usage_rollup_exceptions e
			JOIN usage_rollup_installs i ON i.id = e.rollup_install_id
			WHERE i.session_id = ? ORDER BY e.fact_index, e.group_kind, e.group_key`, usageRollupCursorSessionID)
	}
	appendedRows := readRows()
	require.Len(t, appendedRows, 2)
	_, err = cache.db.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE id = ?`, installID)
	require.NoError(t, err)
	rebuilt, err := database.getDailyUsageUncached(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2}, builtRows)
	assert.Equal(t, appendedRows, readRows())
	assert.Equal(t, daily, rebuilt)
}

func TestUsageRollupOlderCursorBuildCannotReplaceNewerEvents(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt: "2026-08-10T09:00:00Z", Model: "cursor-model",
		InputTokens: 1, DedupKey: "cursor-one",
	}}))
	filter := UsageFilter{Timezone: "UTC", SkipSessionCounts: true}
	oldSnapshot, err := database.captureUsageQuery(
		t.Context(), filter, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), oldSnapshot.DatabaseID)
	require.NoError(t, err)
	oldFills, err := cache.fill.Ensure(
		t.Context(), nil, oldSnapshot.CursorHighWater)
	require.NoError(t, err)
	conn, err := cache.db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	pricing := newUsagePricingIdentities(export.NewPricingResolver(oldSnapshot.PricingRows))
	oldBuild, err := loadCursorUsageRollupBuild(
		t.Context(), conn, 0, oldSnapshot, pricing)
	require.NoError(t, err)
	// Prepare the empty session scope used by Cursor-only rollup installs.
	_, err = loadUsageRollupFacts(t.Context(), conn, nil)
	require.NoError(t, err)
	cross, err := loadUsageRollupCrossIdentities(t.Context(), conn)
	require.NoError(t, err)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt: "2026-08-10T10:00:00Z", Model: "cursor-model",
		InputTokens: 2, DedupKey: "cursor-two",
	}}))
	newSnapshot, err := database.captureUsageQuery(
		t.Context(), filter, usageQueryKindToken)
	require.NoError(t, err)
	newFills, err := cache.fill.Ensure(
		t.Context(), nil, newSnapshot.CursorHighWater)
	require.NoError(t, err)
	newBuild, err := loadCursorUsageRollupBuild(
		t.Context(), conn, 0, newSnapshot, pricing)
	require.NoError(t, err)
	identity := usageTimezoneIdentityFor(newSnapshot.location, newSnapshot.Intervals)
	require.NoError(t, installUsageRollupBuilds(t.Context(), conn, identity, newSnapshot.location,
		[]usageRollupBuild{newBuild}, cross, newSnapshot.resetEpoch))
	newInstalls, stale, err := readUsageRollupInstalls(
		t.Context(), conn, identity, newSnapshot, newFills, pricing)
	require.NoError(t, err)
	assert.Empty(t, stale)
	assert.Equal(t, newSnapshot.CursorHighWater,
		newInstalls[usageRollupCursorSessionID].FactRevision)

	err = installUsageRollupBuilds(t.Context(), conn, identity, newSnapshot.location,
		[]usageRollupBuild{newBuild}, cross, newSnapshot.resetEpoch)
	require.ErrorIs(t, err, errUsageCacheSourceChanged, "a competing build already installed this range")

	err = installUsageRollupBuilds(t.Context(), conn, identity, oldSnapshot.location,
		[]usageRollupBuild{oldBuild}, cross, oldSnapshot.resetEpoch)
	require.ErrorIs(t, err, errUsageCacheSourceChanged)
	oldInstalls, stale, err := readUsageRollupInstalls(
		t.Context(), conn, identity, oldSnapshot, oldFills, pricing)
	require.NoError(t, err)
	assert.Empty(t, stale)
	assert.Equal(t, newInstalls[usageRollupCursorSessionID], oldInstalls[usageRollupCursorSessionID],
		"rejecting the older build must preserve the newer install")

	result, err := cache.usageRollupQuery(
		t.Context(), usagePreparedWindow{snapshot: newSnapshot, installs: newInstalls}, filter,
		export.NewPricingResolver(newSnapshot.PricingRows), 0)
	require.NoError(t, err)
	var inputTokens int64
	for _, group := range result.Groups {
		inputTokens += group.InputTokens
	}
	assert.Equal(t, int64(3), inputTokens)
}

func TestUsageRollupInstallReadScopesToSnapshotBatch(t *testing.T) {
	database := testDB(t)
	for index, id := range []string{"session-a", "session-b"} {
		started := []string{"2026-08-10T08:00:00Z", "2026-08-10T08:01:00Z"}[index]
		insertSession(t, database, id, "project-a", func(session *Session) {
			session.StartedAt = &started
		})
		require.NoError(t, database.InsertMessages(t.Context(), []Message{{
			SessionID: id, Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model-a",
			TokenUsage: json.RawMessage(`{"input_tokens":2}`),
		}}))
	}
	snapshot, fills, cache := prepareUsageRollupTest(t, database)
	require.Len(t, snapshot.Sessions, 2)
	_, _, err := cache.rollup.Ensure(t.Context(), snapshot, fills,
		export.NewPricingResolver(snapshot.PricingRows))
	require.NoError(t, err)

	// A backfill pass verifies one batch at a time by slicing the snapshot.
	batch := snapshot
	batch.Sessions = snapshot.Sessions[:1]
	batch.Versions = snapshot.Versions[:1]
	require.Equal(t, batch.Sessions[0].ID, batch.Versions[0].SessionID)
	conn, err := cache.db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	installs, stale, err := readUsageRollupInstalls(
		t.Context(), conn,
		usageTimezoneIdentityFor(batch.location, batch.Intervals),
		batch, fills, newUsagePricingIdentities(
			export.NewPricingResolver(batch.PricingRows)))
	require.NoError(t, err)
	assert.Empty(t, stale, "the batch was installed by the preceding Ensure")
	assert.Contains(t, installs, batch.Sessions[0].ID)
	assert.NotContains(t, installs, snapshot.Sessions[1].ID,
		"verifying a batch must not read installs outside it")
}

func prepareUsageRollupTest(
	t *testing.T, database *DB,
) (usageQuerySnapshot, map[string]usageFillResult, *usageCache) {
	t.Helper()

	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	fills, err := cache.fill.Ensure(
		t.Context(), snapshot.Versions, snapshot.CursorHighWater,
	)
	require.NoError(t, err)
	return snapshot, fills, cache
}

func cloneEffectivePricingRowsForTest(
	rows []export.EffectivePricingRow,
) []export.EffectivePricingRow {
	cloned := append([]export.EffectivePricingRow(nil), rows...)
	for index := range cloned {
		cloned[index].Rates.Bands = append(
			[]export.PricingBand(nil), rows[index].Rates.Bands...,
		)
	}
	return cloned
}

func effectivePricingRateForTest(
	t *testing.T, rows []export.EffectivePricingRow, pattern string,
) export.ModelRates {
	t.Helper()
	for _, row := range rows {
		if row.ModelPattern == pattern {
			return row.Rates
		}
	}
	require.FailNow(t, "pricing row not found", pattern)
	return export.ModelRates{}
}

type rollupAccountSource struct {
	UsageCacheSource
	database   *DB
	output     int64
	databaseID string
	revision   int64
	accounts   []UsageSourceAccount
}

func (s *rollupAccountSource) CaptureUsage(ctx context.Context, request UsageSourceRequest) (UsageSourceSnapshot, error) {
	snapshot, err := s.database.captureUsageQuery(ctx, request.Filter, usageQueryKindToken)
	snapshot.CursorHighWater = s.revision
	return snapshot, err
}

func (s *rollupAccountSource) StreamUsage(ctx context.Context, ids []string, emit func(string, usagefacts.Fact) error) (UsageSourceSnapshot, error) {
	for _, id := range ids {
		if id != "rollup-race" {
			return UsageSourceSnapshot{}, fmt.Errorf("unexpected source session %q", id)
		}
		if err := emit(id, usagefacts.Fact{Source: "message", Model: "model-a", MessageOrdinal: new(0), UsesSessionStart: true, OutputTokens: s.output, TokenEligible: true}); err != nil {
			return UsageSourceSnapshot{}, err
		}
	}
	return s.CaptureUsage(ctx, UsageSourceRequest{Filter: UsageFilter{Timezone: "UTC"}})
}

func (s *rollupAccountSource) BuildProjectIdentityMap(ctx context.Context, labels []string) (map[string]export.ProjectMapEntry, error) {
	return s.database.BuildProjectIdentityMap(ctx, labels)
}

func (s *rollupAccountSource) StreamUsageAccounts(_ context.Context, emit func(UsageSourceAccount) error) (string, int64, error) {
	for _, account := range s.accounts {
		if err := emit(account); err != nil {
			return "", 0, err
		}
	}
	return s.databaseID, s.revision, nil
}
