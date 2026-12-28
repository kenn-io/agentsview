//go:build fts5

package usagedb

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/usagefacts"
)

type changingUsageSource struct {
	*rollupAccountSource
	streams atomic.Int64
}

type delayedInitialUsageSource struct {
	*rollupAccountSource
	started chan struct{}
	release chan struct{}
}

func (s *delayedInitialUsageSource) CaptureUsage(ctx context.Context, request UsageSourceRequest) (UsageSourceSnapshot, error) {
	snapshot, err := s.rollupAccountSource.CaptureUsage(ctx, request)
	close(s.started)
	select {
	case <-s.release:
		return snapshot, err
	case <-ctx.Done():
		return UsageSourceSnapshot{}, ctx.Err()
	}
}

func TestUsageCacheInitialProbeDoesNotOverwriteNewIdentity(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	source := &delayedInitialUsageSource{rollupAccountSource: &rollupAccountSource{database: database, databaseID: "old"}, started: make(chan struct{}), release: make(chan struct{})}
	reader, err := NewUsageCacheReader(t.TempDir(), source)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	release := sync.OnceFunc(func() { close(source.release) })
	t.Cleanup(release)
	done := make(chan string, 1)
	go func() {
		id, _ := reader.engine.GetDatabaseID(t.Context())
		done <- id
	}()
	select {
	case <-source.started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "initial capture did not start")
	}
	newID := "new"
	reader.engine.usageSourceDatabaseID.Store(&newID)
	reader.engine.UsageCache.retireExceptAsync(newID)
	release()
	select {
	case got := <-done:
		require.Equal(t, newID, got)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "initial capture did not finish")
	}
}

func (s *changingUsageSource) CaptureUsage(ctx context.Context, request UsageSourceRequest) (UsageSourceSnapshot, error) {
	snapshot, err := s.rollupAccountSource.CaptureUsage(ctx, request)
	snapshot.DatabaseID = s.databaseID
	snapshot.ChangeRevision = s.revision
	return snapshot, err
}

func (s *changingUsageSource) StreamUsage(ctx context.Context, ids []string, emit func(string, usagefacts.Fact) error) (UsageSourceSnapshot, error) {
	s.streams.Add(1)
	snapshot, err := s.rollupAccountSource.StreamUsage(ctx, ids, emit)
	snapshot.DatabaseID = s.databaseID
	snapshot.ChangeRevision = s.revision
	return snapshot, err
}

func TestUsageCacheReaderChangesSourceGeneration(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "rollup-race", "project-a", "2026-08-10T09:00:00Z", 0, 10, "model-a")
	id, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	source := &changingUsageSource{rollupAccountSource: &rollupAccountSource{database: database, databaseID: id + "|timeline-a", revision: 10, output: 10}}
	reader, err := NewUsageCacheReader(t.TempDir(), source)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	filter := UsageFilter{Timezone: "UTC"}
	want, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	got, err := reader.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, err = database.Writer().Exec(t.Context(), `UPDATE messages SET token_usage='{"output_tokens":20}' WHERE session_id='rollup-race'`)
	require.NoError(t, err)
	source.output = 20
	source.databaseID = id + "|timeline-b"
	want = GetDailyUsageLegacyForRollupTest(t, database, filter)
	got, err = reader.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	streams := source.streams.Load()
	got, err = reader.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, streams, source.streams.Load())
	reader.engine.UsageCache.mu.Lock()
	count := len(reader.engine.UsageCache.Generations)
	_, retained := reader.engine.UsageCache.Generations[id+"|timeline-b"]
	reader.engine.UsageCache.mu.Unlock()
	require.Equal(t, 1, count)
	require.True(t, retained)
}

func TestUsageCacheRewindAfterInterruptedDeletion(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "rollup-race", "project-a", "2026-08-10T09:00:00Z", 0, 10, "model-a")
	id, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	source := &changingUsageSource{rollupAccountSource: &rollupAccountSource{database: database, databaseID: id, revision: 10, output: 10}}
	directory := t.TempDir()
	reader, err := NewUsageCacheReader(directory, source)
	require.NoError(t, err)
	filter := UsageFilter{Timezone: "UTC"}
	want, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	got, err := reader.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	cache, err := reader.engine.UsageCache.Generation(t.Context(), id)
	require.NoError(t, err)
	require.NoError(t, cache.Fill.deleteNotificationSessions([]string{"rollup-race"}, 20, 0))
	require.NoError(t, reader.Close())
	source.revision = 15
	reader, err = NewUsageCacheReader(directory, source)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	_, err = reader.GetDailyUsage(t.Context(), filter)
	require.ErrorIs(t, err, ErrUsageCacheWarming)
	got, err = reader.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestTopSessionsRollupMatchesLegacy(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	ctx := t.Context()
	for _, filter := range []UsageFilter{
		{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"},
		{
			From: "2024-06-01", To: "2024-07-31", Timezone: "UTC",
			TopSessionsSort:       TopSessionsSortTokens,
			TopSessionsTokenTypes: UsageTokenTypeInput | UsageTokenTypeOutput,
		},
		{
			From: "2024-06-01", To: "2024-07-31", Timezone: "UTC",
			Project: "proj-a", Model: "model-a",
		},
	} {
		legacy, err := database.getTopSessionsByCostLegacy(ctx, filter, 3)
		require.NoError(t, err)
		facts, err := database.GetTopSessionsByCost(ctx, filter, 3)
		require.NoError(t, err)
		assert.Equal(t, legacy, facts)
	}
}

func TestUsageSessionCountsRollupMatchesLegacy(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	ctx := t.Context()
	for _, filter := range []UsageFilter{
		{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"},
		{
			From: "2024-06-01", To: "2024-06-30", Timezone: "UTC",
			Agent: "claude", Model: "gpt-5",
		},
	} {
		legacy, err := database.getUsageSessionCountsLegacy(ctx, filter)
		require.NoError(t, err)
		facts, err := database.GetUsageSessionCounts(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, legacy, facts)
	}
}

func TestUsageMatchingSessionCountRollupMatchesLegacy(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	coretest.InsertSession(t, database.DB, "relaxed", "project", func(session *db.Session) {
		session.Agent = "copilot"
		session.StartedAt = coretest.Ptr("2026-08-10T08:00:00Z")
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "relaxed", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T09:00:00Z", Model: "",
	}}))
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	legacy, err := database.getUsageMatchingSessionCountLegacy(
		t.Context(), filter)
	require.NoError(t, err)
	facts, err := database.GetUsageMatchingSessionCount(
		t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, legacy, facts)
}

func TestUsageMatchingSessionCountRollupPreservesUndatedActivity(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	coretest.InsertSession(t, database.DB, "undated", "project")
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "undated", Ordinal: 0, Role: "assistant",
	}}))

	ctx := t.Context()
	unbounded := UsageFilter{}
	legacy, err := database.getUsageMatchingSessionCountLegacy(ctx, unbounded)
	require.NoError(t, err)
	require.Equal(t, 1, legacy)
	got, err := database.GetUsageMatchingSessionCount(ctx, unbounded)
	require.NoError(t, err)
	assert.Equal(t, legacy, got)

	bounded := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}
	legacy, err = database.getUsageMatchingSessionCountLegacy(ctx, bounded)
	require.NoError(t, err)
	require.Zero(t, legacy)
	got, err = database.GetUsageMatchingSessionCount(ctx, bounded)
	require.NoError(t, err)
	assert.Equal(t, legacy, got)
}

func TestUsageMatchingSessionCountRollupCountsDuplicateActivityOwners(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	for _, id := range []string{"first", "second"} {
		coretest.InsertSession(t, database.DB, id, "project", func(session *db.Session) {
			session.Agent = "claude"
			session.StartedAt = coretest.Ptr("2026-08-10T08:00:00Z")
		})
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
			SessionID: id, Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model",
			TokenUsage:      json.RawMessage(`{"input_tokens":1,"output_tokens":1}`),
			ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
		}}))
	}
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	legacy, err := database.getUsageMatchingSessionCountLegacy(
		t.Context(), filter)
	require.NoError(t, err)
	facts, err := database.GetUsageMatchingSessionCount(
		t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, legacy, facts)
}

func TestUsageMatchingSessionCountRollupCountsUsageEventSessions(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	for _, id := range []string{"first-event", "second-event"} {
		coretest.InsertSession(t, database.DB, id, "project", func(session *db.Session) {
			session.Agent = "copilot"
			session.StartedAt = coretest.Ptr("2026-08-10T08:00:00Z")
		})
		require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{{
			Source: "session", Model: "model", InputTokens: 1,
			OccurredAt: "2026-08-10T09:00:00Z", DedupKey: "event",
		}}))
	}
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	legacy, err := database.getUsageMatchingSessionCountLegacy(
		t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, 2, legacy)
	facts, err := database.GetUsageMatchingSessionCount(
		t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, legacy, facts)
}

func TestDailyUsageFactsDoesNotDeduplicateSourceUUIDWithoutAgent(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	coretest.InsertSession(t, database.DB, "blank-agent", "project", func(session *db.Session) {
		session.Agent = ""
		session.StartedAt = coretest.Ptr("2026-08-10T08:00:00Z")
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "blank-agent", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T09:00:00Z", Model: "model",
		TokenUsage: []byte(`{"input_tokens":3,"output_tokens":4}`),
		SourceUUID: "source",
	}}))
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
		SkipSessionCounts: true,
	}
	legacy, err := database.GetDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	facts, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, legacy.Totals, facts.Totals)
}

func TestUsageWindowMemoPreparesOncePerPredicate(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	seedLiveWriteSession(t, database, "reported", "project", "2024-06-10T09:00:00Z", 0, 10)
	_, err := database.Writer().Exec(t.Context(), `UPDATE sessions SET user_message_count = 55296 WHERE id = 'reported'`)
	require.NoError(t, err)
	var prepares atomic.Int32
	database.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
	ctx := WithUsageWindowMemo(t.Context())
	filters := []UsageFilter{
		{From: "2024-06-01", To: "2024-07-31", Timezone: "America/Chicago"},
		{From: "2024-06-01", To: "2024-07-31", Timezone: "America/Chicago", Model: "model-a"},
		{From: "2024-06-01", To: "2024-07-31", Timezone: "America/Chicago", Project: "proj-a"},
	}
	for _, filter := range filters {
		want := GetDailyUsageLegacyForRollupTest(t, database, filter)
		got, err := database.GetDailyUsageUncached(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	assert.Equal(t, int32(2), prepares.Load())
	// These adjacent surrogate code points collide when integers are encoded as runes.
	for _, minimum := range []int{55296, 55297} {
		filter := UsageFilter{From: "2024-06-01", To: "2024-07-31", Timezone: "America/Chicago", MinUserMessages: minimum}
		want := GetDailyUsageLegacyForRollupTest(t, database, filter)
		got, err := database.GetDailyUsageUncached(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	assert.Equal(t, int32(4), prepares.Load())
}

func TestUsageWindowMemoSeparatesCursorPreparation(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedLiveWriteSession(t, database, "reported", "project", "2026-08-10T09:00:00Z", 0, 10)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{OccurredAt: "2026-08-10T09:00:00Z", Model: "cursor-model", InputTokens: 7, DedupKey: "cursor"}}))
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	var prepares atomic.Int32
	database.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
	ctx := WithUsageWindowMemo(t.Context())
	// Exercise the memo boundary directly; Pairwise only reads daily usage.
	_, err := database.sharedUsageWindow(ctx, usageWindowKey(filter, UsageQueryKindToken, false), filter, UsageQueryKindToken, false)
	require.NoError(t, err)
	daily, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 17, daily.Totals.InputTokens)
	assert.Equal(t, int32(2), prepares.Load(), "daily usage needs its own preparation to include Cursor")
}

func TestUsageWindowMemoRecapturesAfterInstallChange(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	filter := UsageFilter{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"}
	want := GetDailyUsageLegacyForRollupTest(t, database, filter)
	var prepares atomic.Int32
	database.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
	ctx := WithUsageWindowMemo(t.Context())
	first, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, want, first)
	snapshot, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs SET install_revision = install_revision + 1 WHERE id = (SELECT MIN(id) FROM usage_rollup_installs)`)
	require.NoError(t, err)
	second, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, want, second)
	assert.Equal(t, int32(2), prepares.Load())
	// The recapture bypassed the memo, so this read prepares a new shared window.
	third, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, want, third)
	assert.Equal(t, int32(3), prepares.Load())
}

func TestUsageWindowMemoSharesConcurrentSides(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	filter := UsageFilter{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"}
	wants := make(map[string]DailyUsageResult)
	for _, model := range []string{"model-a", "model-b"} {
		side := filter
		side.Model = model
		wants[model] = GetDailyUsageLegacyForRollupTest(t, database, side)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var readers sync.WaitGroup
	defer readers.Wait()
	defer unblock()
	var prepares atomic.Int32
	database.SetUsageWindowPrepareForTest(func(context.Context) {
		if prepares.Add(1) == 1 {
			close(entered)
		}
		<-release
	})
	ctx := WithUsageWindowMemo(t.Context())
	type result struct {
		model string
		daily DailyUsageResult
		err   error
	}
	done := make(chan result, 2)
	read := func(model string) {
		readers.Go(func() {
			side := filter
			side.Model = model
			daily, err := database.GetDailyUsageUncached(ctx, side)
			done <- result{model, daily, err}
		})
	}
	read("model-a")
	<-entered

	read("model-b")
	unblock()
	for range 2 {
		got := <-done
		require.NoError(t, got.err)
		assert.Equal(t, wants[got.model], got.daily)
	}
	assert.Equal(t, int32(1), prepares.Load())
}

func TestUsageWindowMemoRecapturesAfterGenerationRetirement(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	filter := UsageFilter{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"}
	want := GetDailyUsageLegacyForRollupTest(t, database, filter)
	var prepares atomic.Int32
	database.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
	ctx := WithUsageWindowMemo(t.Context())
	first, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, want, first)
	assert.Equal(t, int32(1), prepares.Load())

	require.NoError(t, database.SetDatabaseIDForTest(t.Context(), "replacement-database-id"))
	require.NoError(t, database.UsageCache.RetireExcept("replacement-database-id"))
	second, err := database.GetDailyUsageUncached(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, want, second)
	assert.Equal(t, int32(2), prepares.Load())
}
