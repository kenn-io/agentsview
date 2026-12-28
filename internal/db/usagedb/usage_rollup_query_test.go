//go:build fts5

package usagedb

import (
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestVerifyUsageRollupQueryChecksEveryChunk(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	snapshot, err := database.CaptureUsageQuery(
		t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	tx, err := cache.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), `INSERT INTO usage_rollup_timezones
		(id, timezone_key, timezone_name, interval_fingerprint, last_requested_at) VALUES (1, 'UTC', 'UTC', '', '')`)
	require.NoError(t, err)
	installs := make(map[string]usageRollupInstall)
	for i := range db.MaxSQLVars + 2 {
		sessionID := "session-" + strconv.Itoa(i)
		if i == db.MaxSQLVars+1 {
			sessionID = usageRollupCursorSessionID
			snapshot.CursorHighWater = 1
		} else {
			snapshot.Sessions = append(snapshot.Sessions,
				UsageQuerySession{ID: sessionID})
		}
		install := usageRollupInstall{
			ID: int64(i + 1), InstallRevision: int64(i + 10),
			PricingHash: "pricing-" + strconv.Itoa(i),
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO usage_rollup_installs(
			id, timezone_id, session_id, source_change_revision, source_pricing, source_sync_marker, source_transcript_rev,
			usage_event_fingerprint, fact_install_revision, baked_agent,
			baked_started_at, pricing_inputs, pricing_hash, install_revision, cached_at
		) VALUES (?, 1, ?, 0, '', '', '', '', 1, '', '', '', ?, ?, '')`,
			install.ID, sessionID, install.PricingHash, install.InstallRevision)
		require.NoError(t, err)
		installs[sessionID] = install
	}
	require.NoError(t, tx.Commit())
	conn, err := cache.DB.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = verifyUsageRollupQuery(
		t.Context(), conn, "UTC", snapshot, installs)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE usage_rollup_installs
		SET install_revision = install_revision + 1 WHERE session_id = ?`,
		usageRollupCursorSessionID)
	require.NoError(t, err)
	_, err = verifyUsageRollupQuery(t.Context(), conn, "UTC", snapshot, installs)
	assert.ErrorIs(t, err, errUsageCacheSourceChanged)
}

func TestUsageRollupDailyMatchesFacts(t *testing.T) {
	t.Parallel()
	database := New(dailyUsageFixture.Open(t))
	for _, filter := range []UsageFilter{
		{From: "2024-06-01", To: "2024-07-31", Timezone: "UTC"},
		{
			From: "2024-06-01", To: "2024-07-31", Timezone: "UTC",
			Project: "proj-a", Model: "model-a",
		},
		{
			From: "2024-06-01", To: "2024-06-30", Timezone: "America/Chicago",
			ExcludeAgent: "codex",
		},
	} {
		facts := GetDailyUsageLegacyForRollupTest(t, database, filter)
		rollup := GetDailyUsageRollupForTest(t, database, filter)
		assert.Equal(t, facts, rollup)
	}
}

func seedUsageSnapshotSession(
	t *testing.T, database *Usage, id, project, timestamp string,
	ordinal, output int, model string,
) {
	t.Helper()
	started := timestamp
	coretest.InsertSession(t, database.DB, id, project, func(session *db.Session) {
		session.StartedAt = &started
		session.Agent = "claude"
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: id, Ordinal: ordinal, Role: "assistant", Timestamp: timestamp,
		Model: model, TokenUsage: []byte(
			`{"output_tokens":` + strconv.Itoa(output) + `}`),
		ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
	}}))
}

func TestUsageRollupDailyMatchesFactsForCrossSessionSnapshots(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "earlier", "project-a",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	seedUsageSnapshotSession(t, database, "later", "project-b",
		"2026-08-10T10:00:00Z", 0, 20, "model-a")
	for _, filter := range []UsageFilter{
		{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"},
		{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			Project: "project-a",
		},
		{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			Project: "project-b",
		},
	} {
		facts := GetDailyUsageLegacyForRollupTest(t, database, filter)
		rollup := GetDailyUsageRollupForTest(t, database, filter)
		assert.Equal(t, facts, rollup)
	}
}

func TestUsageRollupDailyMatchesCursorAutomatedScope(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{
		{
			OccurredAt: "2026-08-10T09:00:00Z", Model: "model-a",
			InputTokens: 10, Charged: money.MustParseDollars("0.10"),
			DedupKey: "interactive", IsHeadless: false,
		},
		{
			OccurredAt: "2026-08-10T10:00:00Z", Model: "model-a",
			InputTokens: 20, Charged: money.MustParseDollars("0.70"),
			DedupKey: "headless", IsHeadless: true,
		},
	}))

	for _, filter := range []UsageFilter{
		{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			ExcludeAutomated: true,
		},
		{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			AutomatedScope: "automated",
		},
	} {
		legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
		rollup := GetDailyUsageRollupForTest(t, database, filter)
		assert.Equal(t, legacy, rollup)
	}
}

func TestUsageRollupDailyMatchesLastCopilotReportedCost(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	coretest.InsertSession(t, database.DB, "copilot:reported", "project", func(session *db.Session) {
		session.Agent = "copilot"
		session.StartedAt = coretest.Ptr("2026-08-10T08:00:00Z")
	})
	first := money.MustParseDollars("5.00")
	last := money.MustParseDollars("3.00")
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(),
		"copilot:reported", []db.UsageEvent{
			{
				Source: "shutdown", Model: "model-a", InputTokens: 10,
				Cost: &first, CostStatus: "exact", CostSource: CopilotReportedCostSource,
				OccurredAt: "2026-08-10T09:00:00Z", DedupKey: "first",
			},
			{
				Source: "shutdown", Model: "model-a", InputTokens: 20,
				Cost: &last, CostStatus: "exact", CostSource: CopilotReportedCostSource,
				OccurredAt: "2026-08-10T10:00:00Z", DedupKey: "last",
			},
		},
	))
	for _, filter := range []UsageFilter{{}, {Model: " , "}, {ExcludeModel: " , "}, {Model: " , ", ExcludeModel: " , "}} {
		filter.From, filter.To, filter.Timezone = "2026-08-10", "2026-08-10", "UTC"
		legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
		rollup := GetDailyUsageRollupForTest(t, database, filter)
		assert.Equal(t, money.MustParseDollars("3.00"), legacy.Totals.TotalCost)
		assert.Equal(t, legacy, rollup)
		legacyTop, err := database.getTopSessionsByCostLegacy(t.Context(), filter, 10)
		require.NoError(t, err)
		top, err := database.GetTopSessionsByCost(t.Context(), filter, 10)
		require.NoError(t, err)
		require.Len(t, top, 1)
		assert.Equal(t, money.MustParseDollars("3.00"), top[0].Cost)
		assert.Equal(t, legacyTop, top)
	}
}

func countUsageRollupExceptionRows(t *testing.T, database *Usage) int {
	t.Helper()

	snapshot, err := database.CaptureUsageQuery(
		t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	var count int
	require.NoError(t, cache.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM usage_rollup_exceptions`).Scan(&count))
	return count
}

func TestUsageRollupUniqueClaudeSessionStoresNoExceptions(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	coretest.InsertSession(t, database.DB, "unique-claude", "project", func(session *db.Session) {
		session.Agent = "claude"
		session.StartedAt = &started
	})
	messages := make([]db.Message, 0, 6)
	for index := range 6 {
		messages = append(messages, db.Message{
			SessionID: "unique-claude", Ordinal: index, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model-a",
			TokenUsage:      []byte(`{"input_tokens":3,"output_tokens":7}`),
			ClaudeMessageID: "message-" + strconv.Itoa(index),
			ClaudeRequestID: "request-" + strconv.Itoa(index),
		})
	}
	require.NoError(t, database.InsertMessages(t.Context(), messages))
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}

	legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
	rollup := GetDailyUsageRollupForTest(t, database, filter)

	assert.Equal(t, legacy, rollup)
	assert.Equal(t, 42, rollup.Totals.OutputTokens)
	assert.Zero(t, countUsageRollupExceptionRows(t, database),
		"unique Claude identities must aggregate into daily rows")
}

func TestUsageRollupSameDaySnapshotDuplicateAggregates(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "same-day", "project",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "same-day", Ordinal: 1, Role: "assistant",
		Timestamp: "2026-08-10T09:05:00Z", Model: "model-a",
		TokenUsage:      []byte(`{"output_tokens":25}`),
		ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
	}}))
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}

	legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
	rollup := GetDailyUsageRollupForTest(t, database, filter)

	assert.Equal(t, legacy, rollup)
	assert.Equal(t, 25, rollup.Totals.OutputTokens,
		"only the winning snapshot output may count")
	assert.Zero(t, countUsageRollupExceptionRows(t, database),
		"a same-day, same-session snapshot group must finalize at build time")
}

func TestUsageRollupSiblingArrivalInvalidatesFinalizedAggregate(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "original", "project-a",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	warm := GetDailyUsageRollupForTest(t, database, filter)
	require.Equal(t, 10, warm.Totals.OutputTokens)
	require.Zero(t, countUsageRollupExceptionRows(t, database))

	seedUsageSnapshotSession(t, database, "sibling", "project-b",
		"2026-08-10T10:00:00Z", 0, 20, "model-a")

	legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
	rollup := GetDailyUsageRollupForTest(t, database, filter)
	assert.Equal(t, legacy, rollup,
		"a new cross-session sibling must invalidate the finalized aggregate")
	assert.Equal(t, 20, rollup.Totals.OutputTokens)
}

func TestUsageRollupSiblingRemovalRestoresFinalizedAggregate(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "original", "project-a",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	seedUsageSnapshotSession(t, database, "sibling", "project-b",
		"2026-08-10T10:00:00Z", 0, 20, "model-a")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	warm := GetDailyUsageRollupForTest(t, database, filter)
	require.Equal(t, 20, warm.Totals.OutputTokens)
	require.Positive(t, countUsageRollupExceptionRows(t, database))

	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "sibling", []db.Message{{
		SessionID: "sibling", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T10:00:00Z", Model: "model-a",
		TokenUsage:      []byte(`{"output_tokens":20}`),
		ClaudeMessageID: "unrelated-message", ClaudeRequestID: "unrelated-request",
	}}))

	legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
	rollup := GetDailyUsageRollupForTest(t, database, filter)
	assert.Equal(t, legacy, rollup)
	assert.Equal(t, 30, rollup.Totals.OutputTokens,
		"both requests must count once the identities no longer collide")
	assert.Zero(t, countUsageRollupExceptionRows(t, database),
		"separated identities must become daily rows again")
}

func TestUsageRollupSessionDeletionRestoresFinalizedAggregate(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "original", "project-a",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	seedUsageSnapshotSession(t, database, "sibling", "project-b",
		"2026-08-10T10:00:00Z", 0, 20, "model-a")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	warm := GetDailyUsageRollupForTest(t, database, filter)
	require.Equal(t, 20, warm.Totals.OutputTokens)

	require.NoError(t, database.DeleteSession(t.Context(), "sibling"))

	legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
	rollup := GetDailyUsageRollupForTest(t, database, filter)
	assert.Equal(t, legacy, rollup)
	assert.Equal(t, 10, rollup.Totals.OutputTokens,
		"a deleted sibling must stop competing immediately")
}

func TestUsageRollupWarmReadDoesNotScanFacts(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "warm", "project",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}
	want, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err, "warm rollup")
	snapshot, err := database.CaptureUsageQuery(
		t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.DB.ExecContext(t.Context(), `DROP TABLE usage_facts`)
	require.NoError(t, err, "make any facts access fail")

	got, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err, "read warmed rollup")
	assert.Equal(t, want, got)
}

func TestUsageRollupCrossIdentityQueriesUseIndexes(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "plan", "project",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	snapshot, err := database.CaptureUsageQuery(
		t.Context(), UsageFilter{}, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	conn, err := cache.DB.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `CREATE TEMP TABLE IF NOT EXISTS
		usage_rollup_build_sessions(session_id TEXT PRIMARY KEY) WITHOUT ROWID`)
	require.NoError(t, err)

	plan := func(query string, args ...any) string {
		t.Helper()
		rows, err := conn.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			details = append(details, detail)
		}
		require.NoError(t, rows.Err())
		return strings.Join(details, "\n")
	}
	assert.Contains(t, plan(usageRollupCrossSnapshotSQL),
		"usage_facts_claude_identity")
	assert.Contains(t, plan(usageRollupCrossSourceUUIDSQL),
		"usage_facts_source_uuid")
	usageKeyPlan := plan(usageRollupCrossUsageKeySQL)
	assert.Contains(t, usageKeyPlan, "usage_facts_usage_dedup_key")
	assert.Contains(t, usageKeyPlan, "cursor_usage_facts_dedup_key")
	// Each account probes a dedup key, so scanning facts here grows with both tables.
	_, err = conn.ExecContext(t.Context(), `CREATE TEMP TABLE IF NOT EXISTS
		usage_changed_identities(kind INTEGER NOT NULL, first TEXT NOT NULL, second TEXT NOT NULL,
		PRIMARY KEY (kind, first, second)) WITHOUT ROWID`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"collisions", usageAccountCollisionSQL, nil},
		{"invalidation", usageAccountInvalidationSQL, []any{usageRollupCursorSessionID}},
	} {
		detail := plan(tc.query, tc.args...)
		assert.Contains(t, detail, "INDEX usage_facts_usage_dedup_key", tc.name)
		assert.NotContains(t, detail, "SCAN f", tc.name)
	}

	// A partial identity index can still scan the entire archive. The
	// selected batch must drive the query, even as unrelated facts grow.
	for _, size := range []int{10, 1000} {
		_, err = conn.ExecContext(t.Context(), `
			WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < ?)
			INSERT OR IGNORE INTO usage_cached_sessions(
				session_id, source_sync_marker, source_transcript_rev,
				usage_event_fingerprint, install_revision, source_usage_generation)
			SELECT 'unrelated-' || x, '', '0', '', x, '' FROM n`, size)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `INSERT OR IGNORE INTO usage_facts(
			cached_session_id, fact_index, source, uses_session_start, model,
			input_tokens, output_tokens, reasoning_tokens, cache_creation_tokens,
			cache_read_tokens, web_search_requests, request_scoped,
			token_eligible, activity_eligible, claude_message_id,
			claude_request_id, source_uuid, usage_dedup_key)
			SELECT id, 0, 'message', 0, 'model', 1, 1, 0, 0, 0, 0, 1, 1, 1,
				session_id, session_id, session_id, session_id
			FROM usage_cached_sessions;
			ANALYZE`)
		require.NoError(t, err)
		for _, query := range []string{
			usageRollupCrossSnapshotSQL, usageRollupCrossSourceUUIDSQL, usageRollupCrossUsageKeySQL,
		} {
			detail := plan(query)
			assert.Contains(t, detail, "SCAN selected")
			assert.Contains(t, detail, "SEARCH f USING PRIMARY KEY (cached_session_id=?)")
		}
		cross, err := loadUsageRollupCrossIdentities(t.Context(), conn)
		require.NoError(t, err)
		assert.True(t, cross.isEmpty(), "an empty batch must not pick up unrelated facts")
	}
}

func TestUsageRollupSeededRandomParitySweep(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern: "model-a", InputPerMTok: money.MustParseDollars("2"),
			OutputPerMTok: money.MustParseDollars("8"),
		},
		{
			ModelPattern: "model-b", InputPerMTok: money.MustParseDollars("3"),
			OutputPerMTok: money.MustParseDollars("12"),
		},
	}))

	type seededSession struct {
		id, project, agent, timestamp, model string
		automated                            bool
	}
	fixtures := []seededSession{
		{"claude-a", "project-a", "claude", "2026-10-31T23:30:00Z", "model-a", false},
		{"claude-b", "project-b", "claude", "2026-11-01T07:30:00Z", "model-a", true},
		{"codex-a", "project-a", "codex", "2026-11-01T06:30:00Z", "model-a", false},
		{"codex-b", "project-b", "codex", "2026-11-02T01:30:00Z", "model-b", true},
		{"plain-a", "project-a", "openhands", "2026-11-03T12:00:00Z", "model-b", false},
	}
	for index, fixture := range fixtures {
		started := fixture.timestamp
		coretest.InsertSession(t, database.DB, fixture.id, fixture.project, func(session *db.Session) {
			session.Agent = fixture.agent
			session.StartedAt = &started
			session.IsAutomated = fixture.automated
		})
		message := db.Message{
			SessionID: fixture.id, Ordinal: 0, Role: "assistant",
			Timestamp: fixture.timestamp, Model: fixture.model,
			TokenUsage: []byte(`{"input_tokens":100,"output_tokens":25}`),
		}
		switch fixture.agent {
		case "claude":
			message.ClaudeMessageID = "cross-day-message"
			message.ClaudeRequestID = "cross-day-request"
			message.OutputTokens = 25 + index
			message.HasOutputTokens = true
		case "codex":
			message.SourceUUID = "cross-session-source"
		}
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{message}))
	}
	// Keep automation deterministic regardless of transcript classifier rules.
	_, err := database.Writer().Exec(t.Context(), `
		UPDATE sessions SET is_automated = CASE id
			WHEN 'claude-b' THEN 1 WHEN 'codex-b' THEN 1 ELSE 0 END`)
	require.NoError(t, err)
	reported := money.MustParseDollars("0.25")
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "plain-a", []db.UsageEvent{{
		Source: "provider", Model: "model-b", InputTokens: 50,
		Cost: &reported, CostStatus: "exact", CostSource: "provider",
		OccurredAt: "2026-11-01T05:30:00Z", DedupKey: "event-one",
	}}))
	sameDayStarted := "2026-11-01T09:00:00Z"
	coretest.InsertSession(t, database.DB, "claude-c", "project-a", func(session *db.Session) {
		session.Agent = "claude"
		session.StartedAt = &sameDayStarted
	})
	sameDayMessage := func(ordinal, output int, messageID string) db.Message {
		return db.Message{
			SessionID: "claude-c", Ordinal: ordinal, Role: "assistant",
			Timestamp: "2026-11-01T09:0" + strconv.Itoa(ordinal) + ":00Z",
			Model:     "model-a",
			TokenUsage: []byte(`{"input_tokens":10,"output_tokens":` +
				strconv.Itoa(output) + `}`),
			ClaudeMessageID: messageID, ClaudeRequestID: "same-day-request",
		}
	}
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		sameDayMessage(0, 11, "same-day-message"),
		sameDayMessage(1, 44, "same-day-message"),
		sameDayMessage(2, 7, "same-day-unique"),
	}))
	copilotStarted := "2026-11-01T10:00:00Z"
	coretest.InsertSession(t, database.DB, "copilot-a", "project-b", func(session *db.Session) {
		session.Agent = "copilot"
		session.StartedAt = &copilotStarted
	})
	firstShutdown := money.MustParseDollars("4.00")
	lastShutdown := money.MustParseDollars("6.50")
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "copilot-a", []db.UsageEvent{
		{
			Source: "shutdown", Model: "model-a", InputTokens: 15,
			Cost: &firstShutdown, CostStatus: "exact",
			CostSource: CopilotReportedCostSource,
			OccurredAt: "2026-11-01T11:00:00Z", DedupKey: "shutdown-one",
		},
		{
			Source: "shutdown", Model: "model-b", InputTokens: 25,
			Cost: &lastShutdown, CostStatus: "exact",
			CostSource: CopilotReportedCostSource,
			OccurredAt: "2026-11-02T11:00:00Z", DedupKey: "shutdown-two",
		},
	}))
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{
		{
			OccurredAt: "2026-11-01T06:15:00Z", Model: "model-a",
			InputTokens: 30, DedupKey: "cursor-human", IsHeadless: false,
		},
		{
			OccurredAt: "2026-11-01T07:15:00Z", Model: "model-b",
			InputTokens: 40, DedupKey: "cursor-headless", IsHeadless: true,
		},
	}))
	for _, filter := range []UsageFilter{
		{From: "2026-11-01", To: "2026-11-01", Timezone: "America/Chicago"},
		{
			From: "2026-10-31", To: "2026-11-02", Timezone: "UTC",
			Project: "project-a", Model: "model-a",
		},
	} {
		legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
		rollup := GetDailyUsageRollupForTest(t, database, filter)
		assert.Equal(t, legacy, rollup, "required filter %#v", filter)
	}

	random := rand.New(rand.NewSource(1454)) //nolint:gosec // deterministic test sweep
	from := []string{"2026-10-31", "2026-11-01", "2026-11-02", ""}
	to := []string{"2026-11-01", "2026-11-02", "2026-11-03", ""}
	zones := []string{"UTC", "America/Chicago", "Asia/Tokyo"}
	projects := []string{"", "project-a", "project-b"}
	agents := []string{"", "claude", "codex", "cursor", "copilot"}
	models := []string{"", "model-a", "model-b"}
	scopes := []string{"", "human", "automated"}
	for iteration := range 36 {
		fromIndex := random.Intn(len(from))
		toIndex := random.Intn(len(to))
		filter := UsageFilter{
			From: from[fromIndex], To: to[toIndex],
			Timezone:       zones[random.Intn(len(zones))],
			Project:        projects[random.Intn(len(projects))],
			Agent:          agents[random.Intn(len(agents))],
			Model:          models[random.Intn(len(models))],
			AutomatedScope: scopes[random.Intn(len(scopes))],
		}
		if filter.From != "" && filter.To != "" && filter.From > filter.To {
			filter.From, filter.To = filter.To, filter.From
		}
		legacy := GetDailyUsageLegacyForRollupTest(t, database, filter)
		rollup := GetDailyUsageRollupForTest(t, database, filter)
		assert.Equal(t, legacy, rollup, "iteration %d filter %#v", iteration, filter)
	}
}

func TestUsageRollupQueryRejectsDifferentInstallOrPricing(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedUsageSnapshotSession(t, database, "session-a", "project-a",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	snapshot, err := database.CaptureUsageQuery(t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	fills, err := cache.Fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	resolver := export.NewPricingResolver(snapshot.PricingRows)
	installs, _, err := cache.Rollup.Ensure(t.Context(), snapshot, fills, resolver)
	require.NoError(t, err)
	required := installs["session-a"]
	_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs
		SET install_revision = install_revision + 1 WHERE id = ?`, required.ID)
	require.NoError(t, err)

	_, err = cache.UsageRollupQuery(t.Context(), UsagePreparedWindow{Snapshot: snapshot, Installs: installs}, filter, resolver, 0)
	require.ErrorIs(t, err, errUsageCacheSourceChanged)
	_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs
		SET install_revision = ? WHERE id = ?`,
		required.InstallRevision-1, required.ID)
	require.NoError(t, err)
	_, err = cache.UsageRollupQuery(t.Context(), UsagePreparedWindow{Snapshot: snapshot, Installs: installs}, filter, resolver, 0)
	require.ErrorIs(t, err, errUsageCacheSourceChanged)
	_, err = cache.DB.ExecContext(t.Context(), `UPDATE usage_rollup_installs
		SET install_revision = ?, pricing_hash = 'changed' WHERE id = ?`,
		required.InstallRevision, required.ID)
	require.NoError(t, err)
	_, err = cache.UsageRollupQuery(t.Context(), UsagePreparedWindow{Snapshot: snapshot, Installs: installs}, filter, resolver, 0)
	assert.ErrorIs(t, err, errUsageCacheSourceChanged)
}

func GetDailyUsageLegacyForRollupTest(
	t *testing.T, database *Usage, filter UsageFilter,
) DailyUsageResult {
	t.Helper()
	daily, err := database.GetDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	return daily
}

func GetDailyUsageRollupForTest(
	t *testing.T, database *Usage, filter UsageFilter,
) DailyUsageResult {
	t.Helper()

	snapshot, err := database.CaptureUsageQuery(
		t.Context(), filter, UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	fills, err := cache.Fill.Ensure(
		t.Context(), snapshot.Versions, snapshot.CursorHighWater)
	require.NoError(t, err)
	snapshot.DropDeleted(fills)
	resolver := export.NewPricingResolver(snapshot.PricingRows)
	installs, _, err := cache.Rollup.Ensure(
		t.Context(), snapshot, fills, resolver)
	require.NoError(t, err)
	result, err := cache.UsageRollupQuery(
		t.Context(), UsagePreparedWindow{Snapshot: snapshot, Installs: installs}, filter, resolver, 0)
	require.NoError(t, err)
	daily, err := database.AssembleDailyUsageFacts(
		t.Context(), filter, result, resolver)
	require.NoError(t, err)
	return daily
}

func TestUsageRollupInstallWaitsForHeldCacheWriteLock(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "model-a",
		InputPerMTok:  money.MustParseDollars("1.0"),
		OutputPerMTok: money.MustParseDollars("2.0"),
	}}))
	seedUsageSnapshotSession(t, database, "held-session", "proj",
		"2026-08-10T09:00:00Z", 0, 10, "model-a")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	warm, err := database.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Len(t, warm.Daily, 1)

	// A pricing change leaves facts current but forces a rollup
	// reinstall on the next read.
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "model-a",
		InputPerMTok:  money.MustParseDollars("1.0"),
		OutputPerMTok: money.MustParseDollars("4.0"),
	}}))
	databaseID, err := database.GetDatabaseID(ctx)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(ctx, databaseID)
	require.NoError(t, err)
	baselineInUse := cache.DB.Stats().InUse

	// Hold the cache write lock on a separate connection while the
	// query runs: the rollup install must wait it out through the busy
	// timeout instead of failing with a stale-snapshot write error.
	held := openRawUsageCacheTestDB(t, cache.path)
	t.Cleanup(func() { require.NoError(t, held.Close()) })
	_, err = held.ExecContext(ctx, `BEGIN IMMEDIATE`)
	require.NoError(t, err)
	rollupStarted := make(chan struct{})
	var rollupOnce sync.Once
	filter.Progress = func(message string) {
		if strings.HasPrefix(message, "Calculating daily totals") {
			rollupOnce.Do(func() { close(rollupStarted) })
		}
	}
	type usageResult struct {
		result DailyUsageResult
		err    error
	}
	done := make(chan usageResult, 1)
	go func() {
		result, err := database.GetDailyUsage(ctx, filter)
		done <- usageResult{result: result, err: err}
	}()
	<-rollupStarted
	require.Eventually(t, func() bool {
		return cache.DB.Stats().InUse > baselineInUse
	}, time.Second, time.Millisecond,
		"rollup query did not acquire a cache connection")
	_, err = held.ExecContext(ctx, `COMMIT`)
	require.NoError(t, err)
	completed := <-done
	result, err := completed.result, completed.err
	require.NoError(t, err,
		"rollup install must wait for the held cache write lock")
	require.Len(t, result.Daily, 1)
	assert.Equal(t, 10, result.Daily[0].OutputTokens)
}
