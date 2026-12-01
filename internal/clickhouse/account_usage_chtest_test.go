//go:build chtest

package clickhouse

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/storage"
)

func TestAccountUsageAgentUpgradePreservesCursorRows(t *testing.T) {
	dsn, database := chtest.FreshDatabase(t)
	conn := chtest.Open(t, dsn, database)
	_, err := conn.ExecContext(t.Context(), `CREATE TABLE cursor_usage_events (
		id Int64, occurred_at Nullable(DateTime64(6, 'UTC')), model String,
		kind String, input_tokens Int64, output_tokens Int64,
		cache_write_tokens Int64, cache_read_tokens Int64,
		charged_microdollars Int64, cursor_token_fee_microdollars Int64,
		user_id String, user_email String, is_headless Bool,
		dedup_key String, push_version UInt64
	) ENGINE = ReplacingMergeTree(push_version) ORDER BY (dedup_key, id)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO cursor_usage_events
		(id, model, input_tokens, charged_microdollars, dedup_key, push_version)
		VALUES (1, 'grok-test', 12, 17, 'legacy-cursor', 1)`)
	require.NoError(t, err)
	require.NoError(t, EnsureSchemaOn(t.Context(), conn))
	require.NoError(t, EnsureSchemaOn(t.Context(), conn))
	var agent, model string
	var tokens, cost int64
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT
		agent, model, input_tokens, charged_microdollars
		FROM cursor_usage_events WHERE dedup_key = 'legacy-cursor'`).Scan(
		&agent, &model, &tokens, &cost))
	assert.Equal(t, "cursor", agent)
	assert.Equal(t, "grok-test", model)
	assert.EqualValues(t, 12, tokens)
	assert.EqualValues(t, 17, cost)
}

func TestAccountUsagePushKeepsAgentsUnknownModelsAndReportedCosts(t *testing.T) {
	const billingScale = 10_000_000
	local := dbtest.OpenTestDB(t)
	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "grok-test", InputPerMTok: money.MustParseDollars("100"),
		OutputPerMTok: money.MustParseDollars("100"),
	}}))
	require.NoError(t, local.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{
		{Agent: "grok", OccurredAt: "2026-11-05T00:30:00Z", InputTokens: 12 * billingScale,
			OutputTokens: 7 * billingScale, CacheReadTokens: 128 * billingScale, DedupKey: "xai:item-a"},
		{Agent: "grok-bot", OccurredAt: "2026-11-04T13:00:00Z", InputTokens: 11 * billingScale,
			OutputTokens: 5 * billingScale, CacheWriteTokens: 32 * billingScale, CacheReadTokens: 64 * billingScale,
			Charged: money.Money{Microdollars: 17}, DedupKey: "xai:item-b"},
		{OccurredAt: "2026-11-04T13:00:00Z", Model: "grok-test",
			InputTokens: 9 * billingScale, OutputTokens: 3 * billingScale, DedupKey: "cursor:item-c"},
	}))
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	assert.Equal(t, 3, chtest.Count(t, store.conn, "cursor_usage_events", ""))
	assert.Equal(t, 2, chtest.Count(t, store.conn, "cursor_usage_events", "model = ''"))
	assert.Zero(t, chtest.Count(t, store.conn, "sessions", ""))
	stats, err := store.GetStats(t.Context(), false, false)
	require.NoError(t, err)
	assert.Nil(t, stats.EarliestSession)
	require.NotNil(t, stats.EarliestAccountUsage)
	assert.Equal(t, "2026-11-04T13:00:00Z", *stats.EarliestAccountUsage)

	for _, tc := range []struct {
		name                       string
		filter                     db.UsageFilter
		input, output, write, read int
		cost                       int64
		models                     []string
	}{
		{"grok", db.UsageFilter{Agent: "grok"}, 12, 7, 0, 128, 0, []string{"<unknown>"}},
		{"grok bot", db.UsageFilter{Agent: "grok-bot"}, 11, 5, 32, 64, 17, []string{"<unknown>"}},
		{"cursor default", db.UsageFilter{Agent: "cursor"}, 9, 3, 0, 0, 0, []string{"grok-test"}},
		{"agents", db.UsageFilter{Agent: "grok, grok-bot"}, 23, 12, 32, 192, 17, []string{"<unknown>"}},
		{"exclude agent", db.UsageFilter{ExcludeAgent: "grok-bot"}, 21, 10, 0, 128, 0, []string{"<unknown>", "grok-test"}},
		{"unknown model", db.UsageFilter{Model: "<unknown>"}, 23, 12, 32, 192, 17, []string{"<unknown>"}},
		{"exclude unknown model", db.UsageFilter{ExcludeModel: "<unknown>"}, 9, 3, 0, 0, 0, []string{"grok-test"}},
		{"all", db.UsageFilter{}, 32, 15, 32, 192, 17, []string{"<unknown>", "grok-test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filter
			f.From, f.To = "2026-11-04", "2026-11-04"
			f.Timezone, f.Breakdowns = "America/New_York", true
			got, err := store.GetDailyUsage(t.Context(), f)
			require.NoError(t, err)
			require.Len(t, got.Daily, 1)
			assert.Equal(t, "2026-11-04", got.Daily[0].Date)
			assert.Equal(t, tc.input*billingScale, got.Daily[0].InputTokens)
			assert.Equal(t, tc.output*billingScale, got.Daily[0].OutputTokens)
			assert.Equal(t, tc.write*billingScale, got.Daily[0].CacheCreationTokens)
			assert.Equal(t, tc.read*billingScale, got.Daily[0].CacheReadTokens)
			assert.Equal(t, tc.cost, got.Daily[0].TotalCost.Microdollars)
			assert.Equal(t, tc.models, got.Daily[0].ModelsUsed)
			assert.Zero(t, got.SessionCounts.Total)
			assert.Empty(t, got.Projects)
			if f.Agent == "grok" || f.Agent == "grok-bot" || f.Agent == "cursor" {
				require.Len(t, got.Daily[0].AgentBreakdowns, 1)
				assert.Equal(t, f.Agent, got.Daily[0].AgentBreakdowns[0].Agent)
			}
		})
	}
}

// Cursor rows that share a dedup key are one usage fact. The mirror keys
// cursor_usage_events on (dedup_key, id), so copies with different ids
// survive; the daily read keeps the earliest copy, and keeps exactly one when
// copies also share a timestamp.
func TestAccountUsageDuplicateCursorRowsCountOnce(t *testing.T) {
	local := dbtest.OpenTestDB(t)
	require.NoError(t, local.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{
		{OccurredAt: "2026-11-04T13:00:00Z", Model: "dup-test", InputTokens: 5, DedupKey: "cursor:dup"},
	}))
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.conn.ExecContext(t.Context(), `INSERT INTO cursor_usage_events
		(id, occurred_at, model, input_tokens, dedup_key) VALUES
		(1001, '2026-11-04 13:00:00', 'dup-test', 5, 'cursor:dup'),
		(1002, '2026-11-04 14:00:00', 'dup-test', 700, 'cursor:dup')`)
	require.NoError(t, err)
	require.Equal(t, 3, chtest.Count(t, store.conn, "cursor_usage_events", "dedup_key = 'cursor:dup'"))

	got, err := store.GetDailyUsage(t.Context(), db.UsageFilter{
		From: "2026-11-04", To: "2026-11-04", Timezone: "UTC",
	})
	require.NoError(t, err)
	require.Len(t, got.Daily, 1)
	assert.Equal(t, 5, got.Daily[0].InputTokens)
}

func TestAccountUsageRebuildResendsLateEvents(t *testing.T) {
	for _, mode := range []string{"filtered", "retry", "upgrade watch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			local := dbtest.OpenTestDB(t)
			events := []db.CursorUsageEvent{
				{OccurredAt: "2026-11-04T01:00:00Z", InputTokens: 5, DedupKey: "cursor:a"},
				{Agent: "grok", OccurredAt: "2026-11-04T03:00:00Z", InputTokens: 7, DedupKey: "xai:c"},
			}
			require.NoError(t, local.InsertCursorUsageEvents(ctx, events))
			dsn, database := chtest.FreshDatabase(t)
			target := Target{URL: dsn, Database: database}
			s := newTestSync(t, local, target, storage.PusherOptions{})
			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			conn := chtest.Open(t, dsn, database)
			key := s.archiveKey(cursorUsageMaxIDKeyBase)
			old, err := readMetadata(ctx, conn, key)
			require.NoError(t, err)
			require.NoError(t, local.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{
				{OccurredAt: "2026-11-04T02:00:00Z", InputTokens: 11, DedupKey: "cursor:b"},
			}))
			rebuilt := dbtest.OpenTestDB(t)
			require.NoError(t, rebuilt.SetDatabaseIDForTest(ctx, "rebuilt-generation"))
			require.NoError(t, rebuilt.CopySessionMetadataFrom(ctx, local.Path()))
			rows, err := rebuilt.GetCursorUsageEvents(ctx, 0)
			require.NoError(t, err)
			require.Len(t, rows, 3)
			assert.Equal(t, "cursor:b", rows[1].DedupKey)
			assert.EqualValues(t, 2, rows[1].ID)
			s = newTestSync(t, rebuilt, target, storage.PusherOptions{})
			if mode == "filtered" {
				filtered := newTestSync(t, rebuilt, target, storage.PusherOptions{Projects: []string{"project-a"}})
				_, err = filtered.Push(ctx, false, nil)
				require.NoError(t, err)
			}
			if mode == "retry" {
				s.hooks = &pushHooks{beforeCursorUsagePosition: func() error { return errors.New("interrupted usage push") }}
				_, err = s.Push(ctx, false, nil)
				require.ErrorContains(t, err, "interrupted usage push")
				assert.Equal(t, 2, chtest.Count(t, conn, "cursor_usage_events", "dedup_key = 'xai:c'"))
				position, err := readMetadata(ctx, conn, key)
				require.NoError(t, err)
				assert.Equal(t, old, position)
				s.hooks = nil
			}
			if mode == "upgrade watch" {
				// Simulate a mirror that already missed the late event before upgrading.
				_, err = s.Push(ctx, false, nil)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx, "ALTER TABLE cursor_usage_events DELETE WHERE dedup_key = 'cursor:b' SETTINGS mutations_sync = 2")
				require.NoError(t, err)
				require.NoError(t, writeMetadata(ctx, conn, map[string]string{key: "", s.archiveKey("agentsview_cursor_usage_max_id"): "3"}))
				_, err = s.PushWithOptions(ctx, changeTriggered, nil)
			} else {
				_, err = s.Push(ctx, false, nil)
			}
			require.NoError(t, err)
			store, err := NewStore(ctx, target)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			filter := db.UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "UTC"}
			want, err := rebuilt.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			got, err := store.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			got.Pricing = want.Pricing
			assert.Equal(t, dailyUsageWire(t, want, true), dailyUsageWire(t, got, false))
			if mode == "upgrade watch" {
				start := time.Now()
				_, err = s.PushWithOptions(ctx, changeTriggered, nil)
				require.NoError(t, err)
				assert.Zero(t, mirrorQueriesSince(t, conn, start, "query_kind != 'Select'"))
			}
		})
	}
}

func TestCursorConversationMirrorReconciliation(t *testing.T) {
	local := dbtest.OpenTestDB(t)
	event := db.CursorUsageEvent{OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10}
	require.NoError(t, local.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{event}))
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	a, b, c := event, event, event
	a.ConversationID, b.ConversationID, c.ConversationID = "a", "b", "c"
	require.NoError(t, local.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{a, c}))
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	peer := dbtest.OpenTestDB(t)
	require.NoError(t, peer.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{b, c}))
	peerSync := newTestSync(t, peer, target, storage.PusherOptions{})
	peerSync.archiveID = "peer-archive"
	_, err = peerSync.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	result, err := store.GetDailyUsage(t.Context(), db.UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 30, result.Totals.InputTokens)
}

func TestCursorConversationMirrorIdleUpgrade(t *testing.T) {
	local := dbtest.OpenTestDB(t)
	require.NoError(t, local.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10, ConversationID: "a"}}))
	dsn, database := chtest.FreshDatabase(t)
	syncer := newTestSync(t, local, Target{URL: dsn, Database: database}, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = syncer.conn.ExecContext(t.Context(), `TRUNCATE TABLE cursor_usage_conversations`)
	require.NoError(t, err)
	require.NoError(t, writeMetadata(t.Context(), syncer.conn, map[string]string{syncer.archiveKey(cursorConvMaxIDKeyBase): ""}))
	_, err = syncer.PushWithOptions(t.Context(), storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	var count uint64
	require.NoError(t, syncer.conn.QueryRowContext(t.Context(), `SELECT count() FROM cursor_usage_conversations`).Scan(&count))
	assert.EqualValues(t, 1, count)
	require.NoError(t, syncer.conn.QueryRowContext(t.Context(), `SELECT count() FROM cursor_usage_events FINAL`).Scan(&count))
	assert.EqualValues(t, 1, count)
}

func TestCursorConversationMirrorPreservesOlderReader(t *testing.T) {
	local := dbtest.OpenTestDB(t)
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{ID: "session-a", Agent: "claude", Project: "project-a", Machine: "machine-a"}))
	require.NoError(t, local.SetSessionDataVersion(t.Context(), "session-a", db.CurrentDataVersion()))
	require.NoError(t, local.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10, ConversationID: "a"}, {OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10, ConversationID: "b"}}))
	dsn, database := chtest.FreshDatabase(t)
	syncer := newTestSync(t, local, Target{URL: dsn, Database: database}, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	var version int
	require.NoError(t, syncer.conn.QueryRowContext(t.Context(), `SELECT MAX(data_version) FROM sessions`).Scan(&version))
	assert.Equal(t, 197, version)
	var key string
	var count, tokens int
	require.NoError(t, syncer.conn.QueryRowContext(t.Context(), `SELECT min(dedup_key), count(*), sum(input_tokens) FROM cursor_usage_events`).Scan(&key, &count, &tokens))
	assert.Equal(t, db.CursorUsageEventDedupKey(db.CursorUsageEvent{OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10}), key)
	assert.Equal(t, 1, count)
	assert.Equal(t, 10, tokens)
	peer := dbtest.OpenTestDB(t)
	require.NoError(t, peer.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10, ConversationID: "b"}, {OccurredAt: "2026-11-04T13:00:00Z", Model: "test", InputTokens: 10, ConversationID: "a"}}))
	peerSync := newTestSync(t, peer, Target{URL: dsn, Database: database}, storage.PusherOptions{})
	peerSync.archiveID = "peer-archive"
	_, err = peerSync.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), Target{URL: dsn, Database: database})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	result, err := store.GetDailyUsage(t.Context(), db.UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 20, result.Totals.InputTokens)
}

func TestCursorConversationMirrorBoundedRead(t *testing.T) {
	local := dbtest.OpenTestDB(t)
	dsn, database := chtest.FreshDatabase(t)
	syncer := newTestSync(t, local, Target{URL: dsn, Database: database}, storage.PusherOptions{})
	_, err := syncer.conn.ExecContext(t.Context(), `INSERT INTO cursor_usage_events (id, occurred_at, model, dedup_key)
SELECT number + 1, toDateTime('2020-01-01 00:00:00', 'UTC') + toIntervalDay(intDiv(number, 300)), 'test', leftPad(toString(number), 64, '0') FROM numbers(300000)`)
	require.NoError(t, err)
	_, err = syncer.conn.ExecContext(t.Context(), `INSERT INTO cursor_usage_conversations (id, occurred_at, model, dedup_key, fingerprint)
SELECT id, occurred_at, model, concat(dedup_key, ':a'), dedup_key FROM cursor_usage_events WHERE id % 2 = 0`)
	require.NoError(t, err)
	bounds := ` AND occurred_at >= '2021-01-01 00:00:00' AND occurred_at < '2021-01-02 00:00:00'`
	var bounded, unbounded uint64
	start := time.Now()
	err = syncer.conn.QueryRowContext(t.Context(), `SELECT count() FROM cursor_usage_events cu WHERE 1`+bounds+` AND `+db.CursorUsageMirrorPredicate(bounds)).Scan(&bounded)
	boundedTime := time.Since(start)
	require.NoError(t, err)
	start = time.Now()
	err = syncer.conn.QueryRowContext(t.Context(), `SELECT count() FROM cursor_usage_events cu WHERE 1`+bounds+` AND `+db.CursorUsageMirrorPredicate("")).Scan(&unbounded)
	unboundedTime := time.Since(start)
	require.NoError(t, err)
	assert.EqualValues(t, 150, bounded)
	assert.Equal(t, bounded, unbounded)
	t.Logf("bounded exclusion: %s; unbounded exclusion: %s", boundedTime, unboundedTime)
}
