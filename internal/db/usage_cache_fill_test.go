//go:build fts5

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestBulkReadEntryPointsWaitInLane(t *testing.T) {
	t.Parallel()
	t.Run("saturated lane", func(t *testing.T) { testBulkReadEntryPoints(t, true) })
	t.Run("one reader connection", func(t *testing.T) { testBulkReadEntryPoints(t, false) })
}

func testBulkReadEntryPoints(t *testing.T, blocked bool) {
	t.Helper()
	database := usageCandidateFixture(t)
	message := asstMsgAt("inside-message", 1, "skill call", "2026-08-10T10:01:00Z")
	message.HasToolUse = true
	message.ToolCalls = []ToolCall{
		{SessionID: "inside-message", ToolName: "Skill", Category: "Skill", SkillName: "review-code"},
		{SessionID: "inside-message", ToolName: "Edit", Category: "Edit", FilePath: "example.go", CallIndex: 1},
	}
	insertMessages(t, database, message)
	database.rawReader().SetMaxOpenConns(1)
	filter := AnalyticsFilter{From: "2026-08-01", To: "2026-08-20", Timezone: "UTC"}
	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	defer snapshot.Close()
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-08-10", Timezone: "UTC",
	}, time.Now())
	require.NoError(t, err)
	if blocked {
		for range bulkReadSlots {
			release, err := database.acquireBulkRead(t.Context())
			require.NoError(t, err)
			defer release()
		}
	}
	for _, tc := range []struct {
		name        string
		read        func(context.Context) error
		wantError   error
		blockedOnly bool
	}{
		{"summary", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSummary(ctx, filter)
			return err
		}, nil, false},
		{"activity", func(ctx context.Context) error {
			_, err := database.GetAnalyticsActivity(ctx, filter, "day")
			return err
		}, nil, false},
		{"heatmap", func(ctx context.Context) error {
			_, err := database.GetAnalyticsHeatmap(ctx, filter, "messages")
			return err
		}, nil, false},
		{"projects", func(ctx context.Context) error {
			_, err := database.GetAnalyticsProjects(ctx, filter)
			return err
		}, nil, false},
		{"project inventory", func(ctx context.Context) error {
			_, err := database.GetProjectInventory(ctx, ProjectDateFilter{})
			return err
		}, nil, false},
		{"hour of week", func(ctx context.Context) error {
			_, err := database.GetAnalyticsHourOfWeek(ctx, filter)
			return err
		}, nil, false},
		{"session shape", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSessionShape(ctx, filter)
			return err
		}, nil, false},
		{"tools", func(ctx context.Context) error {
			_, err := database.GetAnalyticsTools(ctx, filter)
			return err
		}, nil, false},
		{"skills", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSkills(ctx, filter, "week")
			return err
		}, nil, false},
		{"velocity", func(ctx context.Context) error {
			_, err := database.GetAnalyticsVelocity(ctx, filter)
			return err
		}, nil, false},
		{"signals", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignals(ctx, filter)
			return err
		}, nil, false},
		{"signal sessions", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignalSessions(ctx, filter, "outcome_completed", 10)
			return err
		}, nil, false},
		{"tool signal sessions", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignalSessions(ctx, filter, "tool_empty_rate", 10)
			return err
		}, nil, false},
		{"top sessions", func(ctx context.Context) error {
			_, err := database.GetAnalyticsTopSessions(ctx, filter, "messages")
			return err
		}, nil, false},
		{"session stats", func(ctx context.Context) error {
			_, err := database.GetSessionStats(ctx, StatsFilter{Since: "2026-08-01", Until: "2026-08-21", Timezone: "UTC"})
			return err
		}, nil, false},
		{"embeddable units", func(ctx context.Context) error {
			var units []EmbeddableUnit
			_, err := database.ScanEmbeddableUnits(ctx, "", false, nil, UncappedRunRunes, func(unit EmbeddableUnit) error {
				units = append(units, unit)
				return nil
			})
			if blocked {
				assert.Empty(t, units)
			}
			return err
		}, nil, false},
		{"recall embedding units", func(ctx context.Context) error {
			var units []EmbeddableUnit
			_, err := database.ScanRecallEmbeddingUnits(ctx, "", func(unit EmbeddableUnit) error {
				units = append(units, unit)
				return nil
			})
			if blocked {
				assert.Empty(t, units)
			}
			return err
		}, nil, false},
		{"recent file activity", func(ctx context.Context) error {
			_, err := database.RecentFileActivity(ctx, RecentFileActivityParams{})
			return err
		}, nil, false},
		{"trends", func(ctx context.Context) error {
			_, err := database.GetTrendsTerms(ctx, filter, []TrendTermInput{{Term: "test"}}, "week")
			return err
		}, nil, false},
		{"activity artifacts", func(ctx context.Context) error {
			_, err := database.BuildActivityReportArtifacts(ctx, filter, q, nil)
			return err
		}, nil, true},
		{"usage capture", func(ctx context.Context) error {
			captured, err := database.captureUsageQuery(ctx, UsageFilter{}, usageQueryKindToken)
			if err != nil {
				return err
			}
			defer captured.Close()
			return nil
		}, nil, true},
		{"usage source recheck", func(ctx context.Context) error {
			_, _, err := cache.fill.recheckSourceVersions(ctx, snapshot.Versions)
			return err
		}, nil, true},
		{"usage backfill activity", func(ctx context.Context) error {
			_, err := database.usageBackfillActivity(ctx)
			return err
		}, nil, false},
		{"usage extraction", func(ctx context.Context) error {
			spool, versions, err := cache.fill.extractSessions(ctx, snapshot.Versions, nil)
			if spool != nil {
				defer spool.Close()
			}
			if blocked {
				assert.Nil(t, spool)
				assert.Nil(t, versions)
			}
			return err
		}, nil, false},
		{"Cursor batch", func(ctx context.Context) error {
			_, _, err := cache.fill.readCursorBatch(ctx, 0, snapshot.CursorHighWater)
			return err
		}, nil, false},
		{"conversation tombstone scan", func(ctx context.Context) error {
			_, _, _, err := database.scanConversationTombstones(ctx, math.MaxInt64, "")
			return err
		}, nil, false},
		{"unsupported signal", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignalSessions(ctx, filter, "unsupported", 10)
			return err
		}, ErrUnsupportedAnalyticsSignal, false},
		{"invalid stats timezone", func(ctx context.Context) error {
			_, err := database.GetSessionStats(ctx, StatsFilter{Timezone: "invalid"})
			return err
		}, &StatsInputError{}, false},
		{"invalid stats window", func(ctx context.Context) error {
			_, err := database.GetSessionStats(ctx, StatsFilter{Since: "2026-08-11", Until: "2026-08-10"})
			return err
		}, &StatsInputError{}, false},
		{"invalid regex", func(ctx context.Context) error {
			_, err := database.SearchContent(ctx, ContentSearchFilter{Pattern: "[", Mode: "regex"})
			return err
		}, &SearchInputError{}, false},
		{"invalid terms scope", func(ctx context.Context) error {
			_, err := database.SearchContent(ctx, ContentSearchFilter{Pattern: "question", Mode: "terms", Scope: "invalid"})
			return err
		}, &SearchInputError{}, false},
		{"invalid substring source", func(ctx context.Context) error {
			_, err := database.SearchContent(ctx, ContentSearchFilter{Pattern: "skill", Mode: "substring", Sources: []string{"invalid"}})
			return err
		}, &SearchInputError{}, false},
	} {
		if !blocked && tc.wantError != nil {
			continue
		}
		if !blocked && tc.blockedOnly {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			budget := 30 * time.Second
			if blocked && tc.wantError == nil {
				budget = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), budget)
			defer cancel()
			err := tc.read(ctx)
			if tc.wantError != nil {
				if statsError, ok := errors.AsType[*StatsInputError](tc.wantError); ok {
					require.ErrorAs(t, err, &statsError)
				} else if searchError, ok := errors.AsType[*SearchInputError](tc.wantError); ok {
					require.ErrorAs(t, err, &searchError)
				} else {
					require.ErrorIs(t, err, tc.wantError)
				}
				require.NoError(t, ctx.Err())
			} else if blocked {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err, "bulk holder must complete with one reader connection")
			}
			if blocked {
				assert.Zero(t, database.rawReader().Stats().InUse)
			}
		})
	}
	if !blocked {
		return
	}
	for _, tc := range []struct {
		mode, sessionID, pattern, snippet string
	}{
		{"substring", "inside-message", "skill", "skill call"},
		{"terms", "user-only", "question", "question"},
		{"regex", "inside-message", "skill", "skill call"},
	} {
		t.Run("session-scoped "+tc.mode+" search bypasses lane", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			page, err := database.SearchContent(ctx, ContentSearchFilter{Pattern: tc.pattern, Mode: tc.mode, SessionID: tc.sessionID, Sources: []string{"messages"}, IncludeOneShot: true})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, tc.sessionID, page.Matches[0].SessionID)
			assert.Equal(t, tc.snippet, page.Matches[0].Snippet)
			require.NoError(t, ctx.Err())
			assert.Zero(t, database.rawReader().Stats().InUse)
		})
	}
	t.Run("fts search bypasses lane", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		page, err := database.SearchContent(ctx, ContentSearchFilter{Pattern: "skill", Mode: "fts", Sources: []string{"messages"}})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		assert.Equal(t, "inside-message", page.Matches[0].SessionID)
		require.NoError(t, ctx.Err())
		assert.Zero(t, database.rawReader().Stats().InUse)
	})
}

func TestUsageCacheFillInstallsCompleteSessionFacts(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	insertSession(t, database, "fill-session", "project", func(s *Session) {
		s.StartedAt = &started
	})
	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		{
			SessionID: "fill-session", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-07-01T09:00:00Z", Model: "model-old",
			TokenUsage:      json.RawMessage(`{"input_tokens":2,"output_tokens":3}`),
			ClaudeMessageID: "message-id", ClaudeRequestID: "request-id",
			SourceUUID: "source-id",
		},
		{
			SessionID: "fill-session", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model-new",
		},
	}))
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "fill-session", []UsageEvent{{
		Source: "session", Model: "event-model", InputTokens: 5,
		OccurredAt: "2026-06-01T09:00:00Z", DedupKey: "event-1",
	}}))

	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}, usageQueryKindActivity)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	results, err := cache.fill.Ensure(
		t.Context(), snapshot.Versions, snapshot.CursorHighWater,
	)
	require.NoError(t, err)
	assert.False(t, results["fill-session"].Deleted)
	assert.Positive(t, results["fill-session"].InstallRevision)

	rows, err := cache.db.QueryContext(t.Context(), `
		SELECT source, message_ordinal, model, token_eligible, activity_eligible,
		       claude_message_id, claude_request_id, source_uuid
		FROM usage_facts ORDER BY fact_index`)
	require.NoError(t, err)
	defer rows.Close()
	type row struct {
		source, model                    string
		ordinal                          *int
		token, active                    int
		messageID, requestID, sourceUUID string
	}
	var got []row
	for rows.Next() {
		var item row
		require.NoError(t, rows.Scan(
			&item.source, &item.ordinal, &item.model, &item.token, &item.active,
			&item.messageID, &item.requestID, &item.sourceUUID,
		))
		got = append(got, item)
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, 3)
	assert.Equal(t, []string{"model-old", "model-new", "event-model"},
		[]string{got[0].model, got[1].model, got[2].model})
	assert.Equal(t, []int{1, 0, 1}, []int{got[0].token, got[1].token, got[2].token})
	assert.Equal(t, "message-id", got[0].messageID)
	assert.Equal(t, "request-id", got[0].requestID)
	assert.Equal(t, "source-id", got[0].sourceUUID)
}

func TestUsageCacheFillPreservesMessageTimestampOrder(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	insertSession(t, database, "session-a", "project")
	insertSession(t, database, "session-b", "project")
	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		{SessionID: "session-a", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-10T09:02:00Z", Model: "model", TokenUsage: json.RawMessage(`{"input_tokens":2}`)},
		{SessionID: "session-a", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-10T09:00:00Z", Model: "model", TokenUsage: json.RawMessage(`{"input_tokens":3}`)},
		{SessionID: "session-b", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-10T09:01:00Z", Model: "model", TokenUsage: json.RawMessage(`{"input_tokens":5}`)},
		{SessionID: "session-b", Ordinal: 1, Role: "assistant", Timestamp: "2026-08-10T09:03:00Z", Model: "model", TokenUsage: json.RawMessage(`{"input_tokens":7}`)},
	}))
	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), snapshot.Versions, snapshot.CursorHighWater)
	require.NoError(t, err)

	rows, err := cache.db.QueryContext(t.Context(), `
		SELECT s.session_id, f.message_ordinal
		FROM usage_facts f JOIN usage_cached_sessions s ON s.id = f.cached_session_id
		ORDER BY s.session_id, f.fact_index`)
	require.NoError(t, err)
	defer rows.Close()
	got := make(map[string][]int)
	for rows.Next() {
		var sessionID string
		var ordinal int
		require.NoError(t, rows.Scan(&sessionID, &ordinal))
		got[sessionID] = append(got[sessionID], ordinal)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string][]int{"session-a": {1, 0}, "session-b": {0, 1}}, got)
}

func TestUsageCacheFillExtractionUsesNarrowIndexes(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	conn, err := database.getReader().Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
		CREATE TEMP TABLE usage_fill_sessions(
			session_id TEXT PRIMARY KEY
		) WITHOUT ROWID;
		INSERT INTO usage_fill_sessions VALUES ('inside-message')`)
	require.NoError(t, err)

	plan := func(query string) string {
		t.Helper()
		rows, queryErr := conn.QueryContext(
			t.Context(), `EXPLAIN QUERY PLAN `+query,
		)
		require.NoError(t, queryErr)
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
	messagePlan := plan(usageFillMessageFactsSQL)
	assert.Contains(t, messagePlan,
		"SEARCH m USING COVERING INDEX idx_messages_usage_session_covering")
	assert.Contains(t, messagePlan, "USE TEMP B-TREE FOR LAST 2 TERMS OF ORDER BY")
	assert.Contains(t, plan(usageFillActivityFactsSQL),
		"idx_messages_session_role")
	assert.Contains(t, plan(usageFillEventFactsSQL),
		"idx_usage_events_session")
}

type countingUsageCacheStatementRunner struct {
	usageCacheStatementRunner
	queryArgCounts []int
}

func (r *countingUsageCacheStatementRunner) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	r.queryArgCounts = append(r.queryArgCounts, len(args))
	return r.usageCacheStatementRunner.QueryContext(ctx, query, args...)
}

func TestReadUsageCachedSessionsCrossesChunkBoundary(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	tx, err := cache.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	want := make(map[string]usageFillResult)
	ids := make([]string, 0, maxSQLVars+5)
	for i := range maxSQLVars + 2 {
		id := fmt.Sprintf("session-%d", i)
		result := usageFillResult{
			InstallRevision: int64(i + 1),
			source: usageSourceVersion{
				SessionID: id, SyncMarker: fmt.Sprintf("sync-%d", i),
				TranscriptRevision:    fmt.Sprintf("revision-%d", i),
				UsageEventFingerprint: fmt.Sprintf("events-%d", i),
				UsageGeneration:       fmt.Sprintf("generation-%d", i),
				MessageOrdinal:        sql.NullInt64{Int64: int64(i), Valid: true},
			},
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO usage_cached_sessions(
			session_id, source_sync_marker, source_transcript_rev,
			usage_event_fingerprint, install_revision, source_usage_generation, source_message_ordinal) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, result.source.SyncMarker, result.source.TranscriptRevision,
			result.source.UsageEventFingerprint, result.InstallRevision, result.source.UsageGeneration, result.source.MessageOrdinal)
		require.NoError(t, err)
		ids = append(ids, id)
		want[id] = result
	}
	require.NoError(t, tx.Commit())
	ids = append(ids, "absent-1", "absent-2", "absent-3")
	runner := &countingUsageCacheStatementRunner{usageCacheStatementRunner: cache.db}
	empty, err := readUsageCachedSessions(t.Context(), runner, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
	assert.Empty(t, runner.queryArgCounts)
	got, err := readUsageCachedSessions(t.Context(), runner, ids)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, []int{maxSQLVars, 5}, runner.queryArgCounts)
}

func usageFactInstallFixture(tb testing.TB, count int, sessionIDs ...string) (*sql.Conn, *usageFactSpool) {
	tb.Helper()
	if len(sessionIDs) == 0 {
		sessionIDs = []string{"session"}
	}
	database := testDB(tb)
	snapshot, err := database.captureUsageQuery(tb.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(tb, err)
	defer snapshot.Close()
	cache, err := database.usageCache.Generation(tb.Context(), snapshot.DatabaseID)
	require.NoError(tb, err)
	spool, err := newUsageFactSpool(tb.Context())
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, spool.Close()) })
	tx, err := spool.db.BeginTx(tb.Context(), nil)
	require.NoError(tb, err)
	writer := usageFactSpoolWriter{ctx: tb.Context(), tx: tx}
	for _, id := range sessionIDs {
		for i := range count {
			require.NoError(tb, writer.Add(id, i, usagefacts.Fact{
				Source: "message", MessageOrdinal: &i, Model: "model",
				InputTokens: 10, TokenEligible: true, ActivityEligible: true,
				SourceUUID: fmt.Sprintf("message-%d", i),
			}))
		}
	}
	require.NoError(tb, writer.Flush())
	require.NoError(tb, tx.Commit())
	conn, err := cache.db.Conn(tb.Context())
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, conn.Close()) })
	_, err = conn.ExecContext(tb.Context(), `ATTACH DATABASE ? AS usage_fill_spool`, spool.path)
	require.NoError(tb, err)
	tb.Cleanup(func() {
		_, err := conn.ExecContext(context.WithoutCancel(tb.Context()), `DETACH DATABASE usage_fill_spool`)
		require.NoError(tb, err)
	})
	installUsageFactFixture(tb, conn, sessionIDs...)
	return conn, spool
}

func installUsageFactFixture(tb testing.TB, conn *sql.Conn, sessionIDs ...string) {
	tb.Helper()
	if len(sessionIDs) == 0 {
		sessionIDs = []string{"session"}
	}
	versions := make([]usageSourceVersion, len(sessionIDs))
	for i, id := range sessionIDs {
		versions[i].SessionID = id
		_, err := conn.ExecContext(tb.Context(), `
			INSERT OR REPLACE INTO usage_fill_spool.sessions(session_id, message_count)
			SELECT ?, COUNT(*) FROM usage_fill_spool.facts WHERE session_id=?`, id, id)
		require.NoError(tb, err)
	}
	_, err := conn.ExecContext(tb.Context(), `BEGIN IMMEDIATE`)
	require.NoError(tb, err)
	_, err = installSpoolSessions(tb.Context(), conn, versions)
	if err != nil {
		_, rollbackErr := conn.ExecContext(context.WithoutCancel(tb.Context()), `ROLLBACK`)
		require.NoError(tb, rollbackErr)
		require.NoError(tb, err)
	}
	_, err = conn.ExecContext(tb.Context(), `COMMIT`)
	require.NoError(tb, err)
}

func TestUsageFactInstallPreservesUnchangedRows(t *testing.T) {
	t.Parallel()
	for _, count := range []int{8, 2048} {
		t.Run(fmt.Sprintf("facts=%d", count), func(t *testing.T) {
			conn, spool := usageFactInstallFixture(t, count)
			_, err := conn.ExecContext(t.Context(), `
				CREATE TABLE fact_writes(operation TEXT);
				CREATE TRIGGER count_fact_insert AFTER INSERT ON usage_facts BEGIN
					INSERT INTO fact_writes VALUES ('insert'); END;
				CREATE TRIGGER count_fact_update AFTER UPDATE ON usage_facts BEGIN
					INSERT INTO fact_writes VALUES ('update'); END;
				CREATE TRIGGER count_fact_delete AFTER DELETE ON usage_facts BEGIN
					INSERT INTO fact_writes VALUES ('delete'); END;`)
			require.NoError(t, err)
			for _, step := range []struct {
				name, mutation                    string
				insert, update, delete, remaining int
			}{
				{"unchanged with nulls", "", 0, 0, 0, count},
				{"append", `INSERT INTO facts(session_id, fact_index, source,
					raw_timestamp, uses_session_start, model, provider_id,
					input_tokens, output_tokens, reasoning_tokens, cache_creation_tokens,
					cache_creation_1h_tokens, cache_read_tokens, web_search_requests,
					cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
					source_uuid, usage_dedup_key, token_eligible, activity_eligible)
					SELECT session_id, fact_index+1, source,
						raw_timestamp, uses_session_start, model, provider_id,
						input_tokens, output_tokens, reasoning_tokens, cache_creation_tokens,
						cache_creation_1h_tokens, cache_read_tokens, web_search_requests,
						cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
						'new-message', usage_dedup_key, token_eligible, activity_eligible
					FROM facts ORDER BY fact_index DESC LIMIT 1`, 1, 0, 0, count + 1},
				{"replace nullable and identity fields", `UPDATE facts SET
					reported_cost_microdollars=42, source_uuid='replacement',
					input_tokens=99 WHERE fact_index=0`, 0, 1, 0, count + 1},
				{"shift first ordinals", `UPDATE facts SET
					message_ordinal=1-message_ordinal WHERE fact_index<2`, 0, 2, 0, count + 1},
				{"remove tail", `DELETE FROM facts
					WHERE fact_index=(SELECT MAX(fact_index) FROM facts)`, 0, 0, 1, count},
				{"clear", `DELETE FROM facts`, 0, 0, count, 0},
			} {
				if step.mutation != "" {
					_, err := spool.db.ExecContext(t.Context(), step.mutation)
					require.NoError(t, err)
				}
				_, err := conn.ExecContext(t.Context(), `DELETE FROM fact_writes`)
				require.NoError(t, err)
				installUsageFactFixture(t, conn)
				for operation, want := range map[string]int{
					"insert": step.insert, "update": step.update, "delete": step.delete,
				} {
					var got int
					require.NoError(t, conn.QueryRowContext(t.Context(),
						`SELECT COUNT(*) FROM fact_writes WHERE operation=?`, operation).Scan(&got))
					assert.Equal(t, want, got, "%s: %s", step.name, operation)
				}
				var remaining, different int
				require.NoError(t, conn.QueryRowContext(t.Context(),
					`SELECT COUNT(*) FROM usage_facts`).Scan(&remaining))
				assert.Equal(t, step.remaining, remaining, step.name)
				require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM (
					SELECT fact_index, message_ordinal, source_uuid, input_tokens,
						reported_cost_microdollars FROM usage_facts
					EXCEPT SELECT fact_index, message_ordinal, source_uuid, input_tokens,
						reported_cost_microdollars FROM usage_fill_spool.facts
				)`).Scan(&different))
				assert.Zero(t, different, step.name)
			}
		})
	}
}

func TestUsageFactInstallScopesChangesToBatch(t *testing.T) {
	t.Parallel()
	conn, spool := usageFactInstallFixture(t, 3, "session", "batch-peer", "outside")
	var outsideRevision int64
	require.NoError(t, conn.QueryRowContext(t.Context(), `
		SELECT install_revision FROM usage_cached_sessions
		WHERE session_id='outside'`).Scan(&outsideRevision))
	_, err := spool.db.ExecContext(t.Context(), `
		UPDATE facts SET session_id='spool-only' WHERE session_id='outside';
		DELETE FROM facts WHERE session_id='session' AND fact_index>0`)
	require.NoError(t, err)
	installUsageFactFixture(t, conn, "session", "batch-peer")
	rows, err := conn.QueryContext(t.Context(), `
		SELECT cached.session_id, COUNT(facts.fact_index) FROM usage_cached_sessions cached
		LEFT JOIN usage_facts facts ON cached.id=facts.cached_session_id
		GROUP BY cached.session_id`)
	require.NoError(t, err)
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var id string
		var count int
		require.NoError(t, rows.Scan(&id, &count))
		counts[id] = count
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, map[string]int{"session": 1, "batch-peer": 3, "outside": 3}, counts)
	var afterRevision int64
	require.NoError(t, conn.QueryRowContext(t.Context(), `
		SELECT install_revision FROM usage_cached_sessions
		WHERE session_id='outside'`).Scan(&afterRevision))
	assert.Equal(t, outsideRevision, afterRevision)
}

func BenchmarkUsageFactInstallSmallChange(b *testing.B) {
	for _, count := range []int{8, 2048} {
		b.Run(fmt.Sprintf("facts=%d", count), func(b *testing.B) {
			conn, _ := usageFactInstallFixture(b, count)
			var before, after int64
			require.NoError(b, conn.QueryRowContext(b.Context(), `SELECT total_changes()`).Scan(&before))
			for b.Loop() {
				_, err := conn.ExecContext(b.Context(), `UPDATE usage_fill_spool.facts
					SET output_tokens=output_tokens+1 WHERE session_id='session' AND fact_index=0`)
				require.NoError(b, err)
				installUsageFactFixture(b, conn)
			}
			require.NoError(b, conn.QueryRowContext(b.Context(), `SELECT total_changes()`).Scan(&after))
			b.ReportMetric(float64(after-before)/float64(b.N), "rows/op")
		})
	}
}

func usageSpoolExtractionFixture(tb testing.TB, count int) (*DB, *usageCache) {
	tb.Helper()
	database := testDB(tb)
	database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	require.NoError(tb, database.UpsertSession(tb.Context(), Session{
		ID: "session", Project: "project", Machine: defaultMachine, Agent: defaultAgent,
	}))
	messages := make([]Message, count)
	for i := range messages {
		messages[i] = Message{
			SessionID: "session", Ordinal: i, Role: "assistant", Model: "model",
			Timestamp: "2026-08-10T09:00:00Z", SourceUUID: fmt.Sprintf("message-%d", i),
			TokenUsage: json.RawMessage(`{"input_tokens":10}`),
		}
	}
	require.NoError(tb, database.InsertMessages(tb.Context(), messages))
	snapshot, err := database.captureUsageQuery(tb.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(tb, err)
	defer snapshot.Close()
	cache, err := database.usageCache.Generation(tb.Context(), snapshot.DatabaseID)
	require.NoError(tb, err)
	_, err = cache.fill.Ensure(tb.Context(), snapshot.Versions, 0)
	require.NoError(tb, err)
	return database, cache
}

// Compare every fact value except the first key column.
func usageSpoolFactValues(t *testing.T, database *sql.DB, query string, args ...any) [][]any {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	require.NoError(t, err)
	var result [][]any
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(values))
		for i := range values {
			pointers[i] = &values[i]
		}
		require.NoError(t, rows.Scan(pointers...))
		result = append(result, values[1:])
	}
	require.NoError(t, rows.Err())
	return result
}

func TestUsageSpoolRetainsOnlyChangedFacts(t *testing.T) {
	t.Parallel()
	for _, count := range []int{8, 2048} {
		t.Run(fmt.Sprintf("messages=%d", count), func(t *testing.T) {
			database, cache := usageSpoolExtractionFixture(t, count)
			activities := make([]Message, 3)
			events := make([]UsageEvent, 3)
			for i := range activities {
				activities[i] = Message{
					SessionID: "session", Ordinal: count + i, Role: "assistant", Model: "activity",
					Timestamp: "2026-08-10T09:01:00Z",
				}
				events[i] = UsageEvent{
					Source: "session", Model: "event", InputTokens: 5, DedupKey: fmt.Sprintf("event-%d", i),
				}
			}
			require.NoError(t, database.InsertMessages(t.Context(), activities))
			require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", events))
			versions := []usageSourceVersion{{SessionID: "session"}}
			_, err := cache.fill.fillSessionsDetached(t.Context(), versions)
			require.NoError(t, err)
			// Simulate the dense layout from before fact kinds had separate ranges.
			_, err = cache.db.ExecContext(t.Context(), `UPDATE usage_facts SET fact_index = CASE
				WHEN fact_index >= ? THEN fact_index - ? + ?
				WHEN fact_index >= ? THEN fact_index - ? + ? ELSE fact_index END`,
				usageEventFactBase, usageEventFactBase, count+3,
				usageActivityFactBase, usageActivityFactBase, count)
			require.NoError(t, err)
			for _, step := range []struct {
				name, mutation string
				spooled, total int
			}{
				{"upgrade with token append", fmt.Sprintf(`INSERT INTO messages(
					session_id, ordinal, role, content, model, timestamp, token_usage, source_uuid)
					VALUES ('session', %d, 'assistant', '', 'model', '2026-08-10T09:00:00Z',
					'{"input_tokens":11}', 'upgrade-append')`, count+3), 7, count + 7},
				{"unchanged", "", 0, count + 7},
				{"remove appended token message", `DELETE FROM messages WHERE source_uuid='upgrade-append'`, 0, count + 6},
				{"append preserves activity and event", fmt.Sprintf(`INSERT INTO messages(
					session_id, ordinal, role, content, model, timestamp, token_usage, source_uuid)
					VALUES ('session', %d, 'assistant', '', 'model', '2026-08-10T09:00:00Z',
					'{"input_tokens":11}', 'appended')`, count+3), 1, count + 7},
				{"edit", `UPDATE messages SET token_usage='{"input_tokens":99}'
					WHERE session_id='session' AND ordinal=0`, 1, count + 7},
				{"NULL to value", `UPDATE usage_events SET cost_microdollars=42`, 3, count + 7},
				{"value to NULL", `UPDATE usage_events SET cost_microdollars=NULL`, 3, count + 7},
				{"activity gains usage", fmt.Sprintf(`UPDATE messages SET token_usage='{"input_tokens":7}'
					WHERE session_id='session' AND ordinal=%d`, count+2), 1, count + 7},
				{"reorder", `UPDATE messages SET ordinal=-1 WHERE ordinal=0;
					UPDATE messages SET ordinal=0 WHERE ordinal=1;
					UPDATE messages SET ordinal=1 WHERE ordinal=-1`, 2, count + 7},
				{"truncate", `DELETE FROM messages WHERE ordinal>=2;
					DELETE FROM usage_events`, 0, 2},
				{"empty", `DELETE FROM messages`, 0, 0},
			} {
				if step.mutation != "" {
					_, err := database.getWriter().Exec(t.Context(), step.mutation)
					require.NoError(t, err, step.name)
				}
				expected, err := cache.fill.captureFillInstallExpectations(t.Context(), versions)
				require.NoError(t, err)
				spool, extracted, err := cache.fill.extractSessions(t.Context(), versions, expected)
				require.NoError(t, err, step.name)
				var spooled, total int
				require.NoError(t, spool.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM facts`).Scan(&spooled))
				require.NoError(t, spool.db.QueryRowContext(t.Context(), `SELECT message_count + activity_count + event_count FROM sessions
					WHERE session_id='session'`).Scan(&total))
				assert.Equal(t, step.spooled, spooled, step.name)
				assert.Equal(t, step.total, total, step.name)
				_, lost, err := cache.fill.installSpool(t.Context(), spool,
					[]usageSourceVersion{extracted["session"]}, nil, expected, 0)
				require.NoError(t, err, step.name)
				assert.Empty(t, lost, step.name)
				require.NoError(t, spool.Close())
				full, _, err := cache.fill.extractSessions(t.Context(), versions, nil)
				require.NoError(t, err)
				want := usageSpoolFactValues(t, full.db, `SELECT * FROM facts ORDER BY fact_index`)
				assert.Len(t, want, step.total, step.name)
				assert.Equal(t, want, usageSpoolFactValues(t, cache.db,
					`SELECT * FROM usage_facts ORDER BY fact_index`), step.name)
				require.NoError(t, full.Close())
			}
		})
	}
}

func TestUsageSpoolRoutesCachedAndUncachedBatches(t *testing.T) {
	t.Parallel()
	t.Run("routing", func(t *testing.T) {
		_, cache := usageSpoolExtractionFixture(t, 1)
		spool, err := newUsageFactSpool(t.Context())
		require.NoError(t, err)
		defer spool.Close()
		conn, err := spool.db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.ExecContext(t.Context(), `ATTACH DATABASE ? AS comparison`, makeDSN(cache.path, true))
		require.NoError(t, err)
		reads := 0
		require.NoError(t, conn.Raw(func(raw any) error {
			raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, _, _, database string) int {
				if op == sqlite3.SQLITE_READ && database == "comparison" {
					reads++
				}
				return sqlite3.SQLITE_OK
			})
			return nil
		}))
		tx, err := conn.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer tx.Rollback()
		writer := usageFactSpoolWriter{ctx: t.Context(), tx: tx, expected: map[string]usageFillInstallExpectation{"cached": {Exists: true}}}
		defer writer.Close()
		fact := usagefacts.Fact{Source: "message", Model: "model", InputTokens: 10}
		require.NoError(t, writer.Add("uncached", 0, fact))
		require.NoError(t, writer.Flush())
		assert.Zero(t, reads)
		require.NoError(t, writer.Add("cached", 0, fact))
		require.NoError(t, writer.Flush())
		assert.Positive(t, reads)
	})

	t.Run("separate statements", func(t *testing.T) {
		database, cache := usageSpoolExtractionFixture(t, 1001)
		// The extraction orders by session ID, preparing the direct statement first.
		for _, id := range []string{"a-uncached", "z-uncached"} {
			require.NoError(t, database.UpsertSession(t.Context(), Session{ID: id, Project: "project", Machine: defaultMachine, Agent: defaultAgent}))
			messages := make([]Message, 1001)
			for i := range messages {
				messages[i] = Message{SessionID: id, Ordinal: i, Role: "assistant", Model: "model", Timestamp: "2026-08-10T09:00:00Z", SourceUUID: fmt.Sprintf("%s-%d", id, i), TokenUsage: json.RawMessage(`{"input_tokens":10}`)}
			}
			require.NoError(t, database.InsertMessages(t.Context(), messages))
		}
		_, err := database.getWriter().Exec(t.Context(), `UPDATE messages SET token_usage='{"input_tokens":99}' WHERE session_id='session' AND ordinal BETWEEN 1 AND 1000`)
		require.NoError(t, err)
		versions := []usageSourceVersion{{SessionID: "a-uncached"}, {SessionID: "session"}, {SessionID: "z-uncached"}}
		expected, err := cache.fill.captureFillInstallExpectations(t.Context(), versions)
		require.NoError(t, err)
		spool, extracted, err := cache.fill.extractSessions(t.Context(), versions, expected)
		require.NoError(t, err)
		defer spool.Close()
		var count int
		require.NoError(t, spool.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM facts`).Scan(&count))
		assert.Equal(t, 3002, count)
		require.NoError(t, spool.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM facts WHERE session_id='session'`).Scan(&count))
		assert.Equal(t, 1000, count)
		for i := range versions {
			versions[i] = extracted[versions[i].SessionID]
		}
		_, lost, err := cache.fill.installSpool(t.Context(), spool, versions, nil, expected, 0)
		require.NoError(t, err)
		require.Empty(t, lost)
		filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
		got := getDailyUsageRollupForTest(t, database, filter)
		require.Len(t, got.Daily, 1)
		assert.Equal(t, 119030, got.Daily[0].InputTokens)
		assert.Equal(t, getDailyUsageLegacyForRollupTest(t, database, filter), got)
	})
}

func TestUsageSpoolFallsBackAfterCacheRevisionChanges(t *testing.T) {
	t.Parallel()
	t.Run("new cache entry", func(t *testing.T) {
		database := usageCandidateFixture(t)
		snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
		require.NoError(t, err)
		defer snapshot.Close()
		cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
		require.NoError(t, err)
		versions := []usageSourceVersion{{SessionID: "inside-message"}}
		expected, err := cache.fill.captureFillInstallExpectations(t.Context(), versions)
		require.NoError(t, err)
		require.False(t, expected["inside-message"].Exists)
		spool, extracted, err := cache.fill.extractSessions(t.Context(), versions, expected)
		require.NoError(t, err)
		defer spool.Close()
		_, err = cache.fill.fillSessionsDetached(t.Context(), versions)
		require.NoError(t, err)
		installed, lost, err := cache.fill.installSpool(t.Context(), spool,
			[]usageSourceVersion{extracted["inside-message"]}, nil, expected, 0)
		require.NoError(t, err)
		assert.Empty(t, installed)
		assert.Equal(t, []string{"inside-message"}, lost)
	})
	t.Run("changed revision", func(t *testing.T) {
		_, cache := usageSpoolExtractionFixture(t, 8)
		versions := []usageSourceVersion{{SessionID: "session"}}
		expected, err := cache.fill.captureFillInstallExpectations(t.Context(), versions)
		require.NoError(t, err)
		_, err = cache.fill.fillSessionsDetached(t.Context(), versions)
		require.NoError(t, err)
		spool, extracted, err := cache.fill.extractSessions(t.Context(), versions, expected)
		require.NoError(t, err)
		defer spool.Close()
		var rows int
		require.NoError(t, spool.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM facts`).Scan(&rows))
		assert.Equal(t, 8, rows, "a changed baseline requires the complete snapshot")
		installed, lost, err := cache.fill.installSpool(t.Context(), spool,
			[]usageSourceVersion{extracted["session"]}, nil, expected, 0)
		require.NoError(t, err)
		assert.Empty(t, installed)
		assert.Equal(t, []string{"session"}, lost)
		assert.Equal(t, 8, usageCacheCount(t, cache, "usage_facts"))
	})
}

func TestUsageSpoolInvalidatesOnlyChangedIdentityPeers(t *testing.T) {
	t.Parallel()
	database, cache := usageSpoolExtractionFixture(t, 2)
	for id, source := range map[string]string{
		"retained": "message-0", "removed": "message-1", "added": "new-identity",
	} {
		insertSession(t, database, id, "project")
		insertMessages(t, database, Message{
			SessionID: id, Ordinal: 0, Role: "assistant", Model: "model",
			Timestamp: "2026-08-10T09:00:00Z", SourceUUID: source,
			TokenUsage: json.RawMessage(`{"input_tokens":20}`),
		})
	}
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	getDailyUsageRollupForTest(t, database, filter)
	var retainedRevision int64
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT install_revision
		FROM usage_rollup_installs WHERE session_id='retained'`).Scan(&retainedRevision))
	_, err := database.getWriter().Exec(t.Context(), `UPDATE messages
		SET source_uuid='new-identity' WHERE session_id='session' AND ordinal=1;
		UPDATE sessions SET transcript_revision='changed' WHERE id='session'`)
	require.NoError(t, err)
	_, err = cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{{SessionID: "session"}})
	require.NoError(t, err)
	var afterRevision int64
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT install_revision
		FROM usage_rollup_installs WHERE session_id='retained'`).Scan(&afterRevision))
	assert.Equal(t, retainedRevision, afterRevision, "an omitted unchanged identity keeps its peers valid")
	var invalidated int
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(*)
		FROM usage_rollup_installs WHERE session_id IN ('removed', 'added')`).Scan(&invalidated))
	assert.Zero(t, invalidated, "both departed and newly joined identity peers must be invalidated")
	assert.Equal(t, getDailyUsageLegacyForRollupTest(t, database, filter),
		getDailyUsageRollupForTest(t, database, filter))
}

func BenchmarkUsageSpoolWarmSingleChange(b *testing.B) {
	for _, count := range []int{8, 2048} {
		b.Run(fmt.Sprintf("messages=%d", count), func(b *testing.B) {
			database, cache := usageSpoolExtractionFixture(b, count)
			versions := []usageSourceVersion{{SessionID: "session"}}
			expected, err := cache.fill.captureFillInstallExpectations(b.Context(), versions)
			require.NoError(b, err)
			_, err = database.getWriter().Exec(b.Context(), `UPDATE messages
				SET token_usage='{"input_tokens":11}' WHERE session_id='session' AND ordinal=0`)
			require.NoError(b, err)
			var totalRows, totalBytes int64
			b.ReportAllocs()
			for b.Loop() {
				spool, _, err := cache.fill.extractSessions(b.Context(), versions, expected)
				require.NoError(b, err)
				var rows int64
				require.NoError(b, spool.db.QueryRowContext(b.Context(), `SELECT COUNT(*) FROM facts`).Scan(&rows))
				info, err := os.Stat(spool.path)
				require.NoError(b, err)
				totalRows += rows
				totalBytes += info.Size()
				require.NoError(b, spool.Close())
			}
			b.ReportMetric(float64(totalRows)/float64(b.N), "spool-rows/op")
			b.ReportMetric(float64(totalBytes)/float64(b.N), "spool-bytes/op")
		})
	}
}

func BenchmarkUsageFillWarmSingleChange(b *testing.B) {
	for _, count := range []int{8, 2048} {
		b.Run(fmt.Sprintf("messages=%d", count), func(b *testing.B) {
			database, cache := usageSpoolExtractionFixture(b, count)
			versions := []usageSourceVersion{{SessionID: "session"}}
			tokens := 10
			b.ReportAllocs()
			for b.Loop() {
				tokens++
				_, err := database.getWriter().Exec(b.Context(), `UPDATE messages
					SET token_usage=? WHERE session_id='session' AND ordinal=0`,
					fmt.Sprintf(`{"input_tokens":%d}`, tokens))
				require.NoError(b, err)
				_, err = cache.fill.fillSessionsDetached(b.Context(), versions)
				require.NoError(b, err)
			}
		})
	}
}

func TestUsageFillEnsureRefillsOnlyChangedSessions(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetUsageCacheNotificationWork(func() (func(), bool) {
		return nil, false
	})
	for _, id := range []string{"changed", "unchanged"} {
		insertSession(t, database, id, "project")
		insertMessages(t, database, asstMsgAt(id, 0, "answer", "2026-08-10T10:00:00Z"))
	}
	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	require.Len(t, snapshot.Versions, 2)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	first, err := cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	insertMessages(t, database, asstMsgAt("changed", 1, "more", "2026-08-10T10:01:00Z"))
	snapshot, err = database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	var extracted []string
	cache.fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		extracted = append(extracted, usageSourceVersionIDs(versions)...)
	}
	second, err := cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"changed"}, extracted)
	assert.Equal(t, first["unchanged"], second["unchanged"])
	assert.Greater(t, second["changed"].InstallRevision, first["changed"].InstallRevision)
}

func TestUsageFillCoordinatorSharesDetachedSessionWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testUsageFillCoordinatorSharesDetachedSessionWork)
}

func testUsageFillCoordinatorSharesDetachedSessionWork(t *testing.T) {
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)

	started := make(chan struct{})
	release := make(chan struct{})
	var extractions atomic.Int32
	cache.fill.observer = usageFillObserver{
		beforeExtract: func([]usageSourceVersion) {
			if extractions.Add(1) == 1 {
				close(started)
				<-release
			}
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstDone := make(chan error, 1)
	go func() {
		_, fillErr := cache.fill.Ensure(ctx, snapshot.Versions[:1], 0)
		firstDone <- fillErr
	}()
	<-started
	secondDone := make(chan error, 1)
	go func() {
		_, fillErr := cache.fill.Ensure(
			t.Context(), snapshot.Versions[:1], 0,
		)
		secondDone <- fillErr
	}()
	// Both callers must be waiting on the blocked fill before it can finish.
	synctest.Wait()
	cancel()
	require.ErrorIs(t, <-firstDone, context.Canceled)
	close(release)
	require.NoError(t, <-secondDone)
	assert.Equal(t, int32(1), extractions.Load())
}

func TestUsagePageFillShardsLargeWindow(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	const batchSize = 3
	const previouslyFilled = 1
	const sessions = 2*batchSize + 2
	_, err := database.getWriter().ExecContext(t.Context(), `
		WITH RECURSIVE seq(n) AS (SELECT 0 UNION ALL SELECT n+1 FROM seq WHERE n < ?-1)
		INSERT INTO sessions (id, project, machine, agent, message_count, started_at, ended_at)
		SELECT printf('session-%06d', n), 'project', 'local', 'claude', 2,
			'2026-08-10T10:00:00Z', '2026-08-10T10:01:00Z' FROM seq`, sessions)
	require.NoError(t, err)
	_, err = database.getWriter().ExecContext(t.Context(), `
		INSERT INTO messages (session_id, ordinal, role, content, model, timestamp, token_usage)
		SELECT s.id, o.ordinal, 'assistant', 'answer', 'model',
			'2026-08-10T10:00:00Z',
			'{"input_tokens":10,"output_tokens":5}'
		FROM sessions s CROSS JOIN (SELECT 0 AS ordinal UNION ALL SELECT 1) o`)
	require.NoError(t, err)
	snapshot, err := database.captureUsageQuery(t.Context(), UsageFilter{Timezone: "UTC"}, usageQueryKindToken)
	require.NoError(t, err)
	defer snapshot.Close()
	require.Len(t, snapshot.Versions, sessions)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// A session can already be cached before the reader starts.
	_, err = cache.fill.Ensure(ctx, snapshot.Versions[sessions-previouslyFilled:], 0)
	require.NoError(t, err)
	extracted := make(map[string]usageSourceVersion)
	var started int
	barrier := make(chan struct{})
	tailStarted := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	var mu sync.Mutex
	cache.fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		mu.Lock()
		// Lost-install retries can extract a session again.
		for _, version := range versions {
			extracted[version.SessionID] = version
		}
		started++
		hold := started == 2
		if started == 2 {
			close(barrier)
		}
		if started == 3 {
			close(tailStarted)
		}
		mu.Unlock()
		// The first extraction waits for a second one to start.
		select {
		case <-barrier:
		case <-ctx.Done():
		}
		if hold {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	done := make(chan error, 1)
	go func() {
		installs, _, err := cache.fillAndRollupUsageWindow(ctx, &snapshot, &snapshot, batchSize, func(string) {})
		if err == nil && len(installs) != sessions {
			err = fmt.Errorf("got %d installs, want %d", len(installs), sessions)
		}
		done <- err
	}()
	<-barrier
	require.Eventually(t, func() bool {
		return usageCacheCount(t, cache, "usage_cached_sessions") > previouslyFilled
	}, 10*time.Second, 10*time.Millisecond)
	// Keep the competing reader from filling the remaining tail session first.
	select {
	case <-tailStarted:
	case <-ctx.Done():
		require.FailNow(t, "last batch did not start")
	}
	select {
	case err := <-done:
		require.FailNow(t, "partial request returned before all shards finished", "%v", err)
	default:
	}
	secondManager := newUsageCacheManager(database.path)
	secondManager.attachArchive(database)
	t.Cleanup(func() { require.NoError(t, secondManager.Close()) })
	second, err := secondManager.Generation(ctx, snapshot.DatabaseID)
	require.NoError(t, err)
	copySnapshot := snapshot
	installs, _, err := second.fillAndRollupUsageWindow(ctx, &copySnapshot, &copySnapshot, batchSize, func(string) {})
	require.NoError(t, err)
	require.Len(t, installs, sessions)
	unblock()
	require.NoError(t, <-done)
	assert.ElementsMatch(t, snapshot.Versions[:sessions-previouslyFilled], slices.Collect(maps.Values(extracted)))
}

func TestUsageFillCoordinatorDoesNotJoinOlderSourceVersion(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	oldVersion := snapshot.Versions[0]
	oldStarted := make(chan struct{})
	newStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	cache.fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		if versions[0].TranscriptRevision == oldVersion.TranscriptRevision {
			select {
			case <-oldStarted:
			default:
				close(oldStarted)
			}
			<-releaseOld
			return
		}
		select {
		case <-newStarted:
		default:
			close(newStarted)
		}
	}
	oldDone := make(chan error, 1)
	go func() {
		_, fillErr := cache.fill.Ensure(
			t.Context(), []usageSourceVersion{oldVersion}, 0)
		oldDone <- fillErr
	}()
	<-oldStarted
	_, err = database.getWriter().Exec(t.Context(), `
		UPDATE sessions SET transcript_revision = 'newer' WHERE id = ?`,
		oldVersion.SessionID)
	require.NoError(t, err)
	current, _, err := cache.fill.recheckSourceVersions(
		t.Context(), []usageSourceVersion{{SessionID: oldVersion.SessionID}})
	require.NoError(t, err)
	newVersion := current[oldVersion.SessionID]
	newDone := make(chan error, 1)
	go func() {
		_, fillErr := cache.fill.Ensure(
			t.Context(), []usageSourceVersion{newVersion}, 0)
		newDone <- fillErr
	}()
	select {
	case <-newStarted:
	case <-time.After(30 * time.Second):
		require.Fail(t, "newer source version joined an older in-flight fill")
	}
	close(releaseOld)
	require.NoError(t, <-newDone)
	// The requested version still keys the single-flight call, so the newer
	// version cannot join the older one's in-flight fill. The older caller
	// itself no longer fails: its extraction reads whatever the archive holds
	// when its own read transaction opens, and it reports that version back.
	require.NoError(t, <-oldDone)
}

func TestUsageFillOlderExtractionCannotReplaceNewerCachedFacts(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	var oldVersion usageSourceVersion
	for _, version := range snapshot.Versions {
		if version.SessionID == "inside-message" {
			oldVersion = version
			break
		}
	}
	require.Equal(t, "inside-message", oldVersion.SessionID)
	// Seed a baseline, then change only its source version: the older fill
	// must preserve all facts through an empty delta until it loses the race.
	_, err = cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{oldVersion})
	require.NoError(t, err)
	_, err = database.getWriter().Exec(t.Context(), `UPDATE sessions
		SET transcript_revision='pending' WHERE id=?`, oldVersion.SessionID)
	require.NoError(t, err)
	current, _, err := cache.fill.recheckSourceVersions(t.Context(), []usageSourceVersion{oldVersion})
	require.NoError(t, err)
	oldVersion = current[oldVersion.SessionID]
	oldExtracted := make(chan struct{})
	releaseOld := make(chan struct{})
	var oldExtractions atomic.Int32
	cache.fill.observer.afterExtract = func(versions []usageSourceVersion) {
		if versions[0].TranscriptRevision != oldVersion.TranscriptRevision {
			return
		}
		if oldExtractions.Add(1) == 1 {
			close(oldExtracted)
			<-releaseOld
		}
	}
	type fillOutcome struct {
		results map[string]usageFillResult
		err     error
	}
	oldDone := make(chan fillOutcome, 1)
	go func() {
		results, fillErr := cache.fill.Ensure(
			t.Context(), []usageSourceVersion{oldVersion}, 0)
		oldDone <- fillOutcome{results: results, err: fillErr}
	}()
	<-oldExtracted
	tx, err := database.getWriter().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `UPDATE messages SET token_usage = '{"input_tokens":9}'
		WHERE session_id = ?`, oldVersion.SessionID)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET transcript_revision = 'newer'
		WHERE id = ?`, oldVersion.SessionID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	current, _, err = cache.fill.recheckSourceVersions(
		t.Context(), []usageSourceVersion{{SessionID: oldVersion.SessionID}})
	require.NoError(t, err)
	newVersion := current[oldVersion.SessionID]
	newResults, err := cache.fill.Ensure(
		t.Context(), []usageSourceVersion{newVersion}, 0)
	require.NoError(t, err)
	close(releaseOld)
	oldOutcome := <-oldDone
	require.NoError(t, oldOutcome.err)

	assert.Equal(t, newVersion, newResults[oldVersion.SessionID].source)
	assert.Equal(t, newVersion, oldOutcome.results[oldVersion.SessionID].source)
	assert.Equal(t, int32(2), oldExtractions.Load(),
		"the older fill should re-extract after losing the cache race")
	var inputTokens int64
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT f.input_tokens
		FROM usage_facts f JOIN usage_cached_sessions s
		  ON s.id = f.cached_session_id
		WHERE s.session_id = ?`, oldVersion.SessionID).Scan(&inputTokens))
	assert.Equal(t, int64(9), inputTokens)
}

func TestUsageFillRecheckRestoresReaderBusyTimeout(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	database.reader.Load().SetMaxOpenConns(1)
	conn, err := database.getReader().Conn(t.Context())
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA busy_timeout=4321`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, _, err = cache.fill.recheckSourceVersions(t.Context(), snapshot.Versions[:1])
	require.NoError(t, err)
	var timeout int
	require.NoError(t, database.getReader().QueryRow(t.Context(),
		`PRAGMA busy_timeout`).Scan(&timeout))
	assert.Equal(t, 4321, timeout)
}

func TestUsageCacheFillReportsDeletedSession(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	version := snapshot.Versions[0]

	// Deletion is now observed by the fill's own archive read transaction, so
	// the delete has to land before extraction rather than after it.
	var deleteErr error
	cache.fill.observer = usageFillObserver{
		beforeExtract: func([]usageSourceVersion) {
			_, deleteErr = database.getWriter().Exec(t.Context(),
				`DELETE FROM sessions WHERE id = ?`, version.SessionID,
			)
		},
	}
	results, err := cache.fill.Ensure(t.Context(), []usageSourceVersion{version}, 0)
	require.NoError(t, err)
	require.NoError(t, deleteErr)
	assert.True(t, results[version.SessionID].Deleted)
}

// A source change that lands after extraction used to force a retry and, when
// it kept happening, fail the fill. The facts now come from a single archive
// read transaction, so the fill installs that snapshot and reports the version
// it read; the later write is picked up by its own notification fill.
func TestUsageCacheFillInstallsExtractedSnapshotDespiteLaterWrite(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{From: "2026-08-10", To: "2026-08-10"}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	version := snapshot.Versions[0]
	var expectedGeneration string
	var expectedOrdinal sql.NullInt64
	require.NoError(t, database.getReader().QueryRowContext(t.Context(), `SELECT usage_generation,
		(SELECT MAX(ordinal) FROM messages WHERE session_id=sessions.id) FROM sessions WHERE id=?`,
		version.SessionID).Scan(&expectedGeneration, &expectedOrdinal))
	var mutations atomic.Int32
	var mutationErr atomic.Value
	cache.fill.observer = usageFillObserver{
		afterExtract: func([]usageSourceVersion) {
			if mutations.Add(1) != 1 {
				return
			}
			_, updateErr := database.getWriter().Exec(t.Context(), `
				UPDATE sessions SET transcript_revision = 'later'
				WHERE id = ?; UPDATE messages SET token_usage='{"input_tokens":99}' WHERE session_id=?`, version.SessionID, version.SessionID)
			if updateErr != nil {
				mutationErr.Store(updateErr)
			}
		},
	}
	results, err := cache.fill.Ensure(
		t.Context(), []usageSourceVersion{version}, 0,
	)
	require.NoError(t, err)
	if stored := mutationErr.Load(); stored != nil {
		require.NoError(t, stored.(error))
	}
	assert.Equal(t, int32(1), mutations.Load(), "fill extracted more than once")
	assert.False(t, results[version.SessionID].Deleted)
	assert.True(t, version.Equal(results[version.SessionID].source))
	assert.Equal(t, expectedGeneration, results[version.SessionID].source.UsageGeneration)
	assert.Equal(t, expectedOrdinal, results[version.SessionID].source.MessageOrdinal)
}

// A write that lands after the request's archive snapshot no longer forces a
// recapture. The answer is exact as of the snapshot the request opened with,
// which is the intended bounded staleness: the session's own notification fill
// makes the new state visible to the next request.
func TestDailyUsageAnswersFromRequestSnapshot(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	insertSession(t, database, "moving", "keep", func(session *Session) {
		session.StartedAt = &started
	})
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{
		SessionID: "moving", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T09:00:00Z", Model: "model",
		TokenUsage: json.RawMessage(`{"input_tokens":1}`),
	}}))
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	var mutations atomic.Int32
	var mutationErr atomic.Value
	cache.fill.observer.afterExtract = func([]usageSourceVersion) {
		if mutations.Add(1) != 1 {
			return
		}
		_, updateErr := database.getWriter().Exec(t.Context(), `
			UPDATE messages SET token_usage = '{"input_tokens":9}'
			WHERE session_id = 'moving';
			UPDATE sessions SET project = 'drop', transcript_revision = 'later'
			WHERE id = 'moving'`)
		if updateErr != nil {
			mutationErr.Store(updateErr)
		}
	}
	daily, err := database.GetDailyUsage(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
		Project: "keep", SkipSessionCounts: true,
	})
	require.NoError(t, err)
	if stored := mutationErr.Load(); stored != nil {
		require.NoError(t, stored.(error))
	}
	assert.Equal(t, 1, daily.Totals.InputTokens)
}

// A source fingerprint that keeps moving used to exhaust the fill's retry
// budget and fail. One archive read transaction is now always enough, so the
// fill extracts once and succeeds no matter how often the session is written.
func TestUsageCacheFillCompletesUnderContinuousWrites(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	version := snapshot.Versions[0]
	var mutations atomic.Int32
	cache.fill.observer = usageFillObserver{
		afterExtract: func([]usageSourceVersion) {
			n := mutations.Add(1)
			_, _ = database.getWriter().Exec(t.Context(), `
				UPDATE sessions SET transcript_revision = ? WHERE id = ?`,
				fmt.Sprintf("moving-%d", n), version.SessionID)
		},
	}
	results, err := cache.fill.Ensure(
		t.Context(), []usageSourceVersion{version}, 0)
	require.NoError(t, err)
	assert.Equal(t, int32(1), mutations.Load())
	assert.False(t, results[version.SessionID].Deleted)
}

func TestUsageCacheFillTwoHandlesRaceIdempotently(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	first, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	secondManager := newUsageCacheManager(database.path)
	secondManager.attachArchive(database)
	t.Cleanup(func() { require.NoError(t, secondManager.Close()) })
	second, err := secondManager.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)

	errorsCh := make(chan error, 2)
	for _, cache := range []*usageCache{first, second} {
		go func(cache *usageCache) {
			_, fillErr := cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
			errorsCh <- fillErr
		}(cache)
	}
	require.NoError(t, <-errorsCh)
	require.NoError(t, <-errorsCh)
	assert.Equal(t, len(snapshot.Versions),
		usageCacheCount(t, first, "usage_cached_sessions"))
}

func TestUsageCacheFillTokenCoverageRepairIsByteEquivalent(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	insertSession(t, database, "repair", "project", func(s *Session) {
		s.StartedAt = &started
	})
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{
		SessionID: "repair", Ordinal: 0, Role: "assistant", Model: "model",
		Timestamp:  "2026-08-10T09:00:00Z",
		TokenUsage: json.RawMessage(`{"input_tokens":2,"output_tokens":3}`),
	}}))
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	before := dumpCachedFacts(t, cache, "repair")

	_, err = database.getWriter().Exec(t.Context(), `
		UPDATE messages SET has_context_tokens = 0, has_output_tokens = 0
		WHERE session_id = 'repair';
		DELETE FROM stats WHERE key = ?`, tokenCoverageRepairStatsKey)
	require.NoError(t, err)
	database.mu.Lock()
	require.NoError(t, database.backfillTokenCoverageFlagsLocked(t.Context(), database.getWriter()))
	require.NoError(t, database.markTokenCoverageRepairDoneLocked(t.Context(), database.getWriter()))
	database.mu.Unlock()
	afterRepair, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), afterRepair.Versions, 0)
	require.NoError(t, err)
	assert.Equal(t, before, dumpCachedFacts(t, cache, "repair"))
}

func TestUsageCursorFactsResumeAndReplaceClaimedConversation(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	event := CursorUsageEvent{
		OccurredAt: "2026-08-11T00:00:00Z", Model: "cursor-2",
		InputTokens: 4, DedupKey: "cursor-2",
	}
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{event}))
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)

	_, err = cache.fill.Ensure(t.Context(), nil, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, usageCacheCount(t, cache, "cursor_usage_facts"))
	event.ConversationID = "conversation-a"
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{event}))
	_, err = cache.fill.Ensure(t.Context(), nil, snapshot.CursorHighWater)
	require.NoError(t, err)
	assert.Equal(t, 2, usageCacheCount(t, cache, "cursor_usage_facts"))
	snapshot, err = database.captureUsageQuery(t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), nil, snapshot.CursorHighWater)
	require.NoError(t, err)
	assert.Equal(t, 2, usageCacheCount(t, cache, "cursor_usage_facts"))
}

func usageCursorBatchFailureFixture(t *testing.T, database *DB) (usageQuerySnapshot, *usageCache) {
	t.Helper()
	const batchSize = usageCursorCopyBatchSize
	events := make([]CursorUsageEvent, 0, batchSize+1)
	for index := range batchSize + 1 {
		events = append(events, CursorUsageEvent{
			OccurredAt: "2026-08-11T00:00:00Z", Model: "cursor-model",
			InputTokens: 1, DedupKey: fmt.Sprintf("cursor-batch-%04d", index),
		})
	}
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), events))
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.db.ExecContext(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER reject_late_cursor_fact
		BEFORE INSERT ON cursor_usage_facts
		WHEN NEW.source_id > %d
		BEGIN
			SELECT RAISE(ABORT, 'stop after one bounded batch');
		END`, batchSize))
	require.NoError(t, err)

	return snapshot, cache
}

func TestUsageCursorFactsRetainBoundedBatchProgress(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	snapshot, cache := usageCursorBatchFailureFixture(t, database)
	const batchSize = usageCursorCopyBatchSize

	_, err := cache.fill.Ensure(t.Context(), nil, snapshot.CursorHighWater)
	require.Error(t, err)
	assert.Equal(t, batchSize, usageCacheCount(t, cache, "cursor_usage_facts"))
	assert.Equal(t, strconv.Itoa(batchSize), readUsageCacheMetadata(
		t, cache.db)[usageCacheMetadataCursorHighWaterMark])

	_, err = cache.db.ExecContext(t.Context(), `DROP TRIGGER reject_late_cursor_fact`)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), nil, snapshot.CursorHighWater)
	require.NoError(t, err)
	assert.Equal(t, batchSize+1, usageCacheCount(t, cache, "cursor_usage_facts"))
}

func TestUsageCursorFactsRejectChangedArchiveGeneration(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = database.getWriter().Exec(t.Context(), `
		UPDATE archive_metadata SET value = 'replacement-database'
		WHERE key = ?`, archiveMetadataDatabaseIDKey)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), nil, snapshot.CursorHighWater)
	require.ErrorIs(t, err, errUsageCacheSourceChanged)
	assert.Zero(t, usageCacheCount(t, cache, "cursor_usage_facts"))
}

func TestUsageCursorFactsPreserveBillingCounters(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt: "2026-08-11T00:00:00Z", Model: "cursor-model",
		InputTokens: -1, OutputTokens: 300_000_001,
		DedupKey: "cursor-normalized",
	}}))
	daily, err := database.GetDailyUsage(t.Context(), UsageFilter{})
	require.NoError(t, err)
	assert.Zero(t, daily.Totals.InputTokens)
	assert.Equal(t, 300_000_001, daily.Totals.OutputTokens)
}

func TestUsageCacheNotificationIsNonblocking(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	blocked := make(chan struct{})
	cache.fill.observer = usageFillObserver{
		beforeExtract: func([]usageSourceVersion) { <-blocked },
	}

	done := make(chan struct{})
	go func() {
		database.usageCache.NotifySessions([]string{snapshot.Versions[0].SessionID})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		require.Fail(t, "usage cache notification blocked on fill work")
	}
	close(blocked)
}

func TestUsageCacheNotificationsCoalesceChangedSessions(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	for _, id := range []string{"notify-a", "notify-b"} {
		insertSession(t, database, id, "project")
		require.NoError(t, database.InsertMessages(t.Context(), []Message{{
			SessionID: id, Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:00:00Z", Model: "model",
			TokenUsage: json.RawMessage(`{"input_tokens":1}`),
		}}))
	}
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)

	batch := make(chan []usageSourceVersion, 1)
	cache.fill.observer = usageFillObserver{
		beforeExtract: func(versions []usageSourceVersion) { batch <- versions },
	}
	_, err = database.getWriter().Exec(t.Context(), `UPDATE sessions
		SET transcript_revision = '2'
		WHERE id IN ('notify-a', 'notify-b')`)
	require.NoError(t, err)
	database.usageCache.NotifySessions([]string{"notify-a"})
	database.usageCache.NotifySessions([]string{"notify-a"})
	database.usageCache.NotifySessions([]string{"notify-b"})

	select {
	case versions := <-batch:
		require.Len(t, versions, 2)
	case <-time.After(30 * time.Second):
		require.Fail(t, "coalesced usage cache fill did not start")
	}
	select {
	case versions := <-batch:
		require.Failf(t, "duplicate notification started another fill", "%#v", versions)
	case <-time.After(3 * usageFillNotificationDebounce): //nolint:kennlint // deadlinetest: absence check; the coalesced fill must not start a second batch
	}
}

func TestUsageCacheNotificationObservesOnlyCommittedWrites(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	started := "2026-08-10T08:00:00Z"
	insertSession(t, database, "notify", "project", func(s *Session) {
		s.StartedAt = &started
	})
	initial := Message{
		SessionID: "notify", Ordinal: 0, Role: "assistant", Model: "model",
		Timestamp:  "2026-08-10T09:00:00Z",
		TokenUsage: json.RawMessage(`{"input_tokens":1}`),
	}
	require.NoError(t, database.InsertMessages(t.Context(), []Message{initial}))
	snapshot, err := database.captureUsageQuery(
		t.Context(), UsageFilter{}, usageQueryKindToken,
	)
	require.NoError(t, err)
	cache, err := database.usageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	_, err = cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)

	observed := make(chan string, 1)
	cache.fill.observer = usageFillObserver{
		beforeExtract: func([]usageSourceVersion) {
			var tokenUsage string
			queryErr := database.getReader().QueryRow(t.Context(), `
				SELECT token_usage FROM messages
				WHERE session_id = 'notify' AND ordinal = 0`).Scan(&tokenUsage)
			if queryErr != nil {
				observed <- queryErr.Error()
				return
			}
			observed <- tokenUsage
		},
	}
	updated := initial
	updated.TokenUsage = json.RawMessage(`{"input_tokens":9}`)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "notify", []Message{updated}))
	select {
	case got := <-observed:
		assert.JSONEq(t, `{"input_tokens":9}`, got)
	case <-time.After(30 * time.Second):
		require.Fail(t, "committed message write did not notify the usage cache")
	}

	duplicate := updated
	duplicate.TokenUsage = json.RawMessage(`{"input_tokens":10}`)
	require.Error(t, database.InsertMessages(t.Context(), []Message{duplicate}))
	select {
	case value := <-observed:
		require.Failf(t, "rolled-back message write emitted usage notification", "%s", value)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the rolled-back write must never notify
	}
}

func usageCacheCount(t *testing.T, cache *usageCache, table string) int {
	t.Helper()
	var count int
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(&count))
	return count
}

func dumpCachedFacts(t *testing.T, cache *usageCache, sessionID string) [][]any {
	t.Helper()

	rows, err := cache.db.QueryContext(t.Context(), `
		SELECT f.fact_index, f.source, f.message_ordinal, f.timestamp_ms,
		       f.raw_timestamp, f.uses_session_start, f.model,
		       f.input_tokens, f.output_tokens, f.reasoning_tokens,
		       f.cache_creation_tokens, f.cache_read_tokens,
		       f.web_search_requests, f.reported_cost_microdollars,
		       f.cost_source, f.request_scoped, f.claude_message_id,
		       f.claude_request_id, f.source_uuid, f.usage_dedup_key,
		       f.token_eligible, f.activity_eligible
		FROM usage_facts f
		JOIN usage_cached_sessions s ON s.id = f.cached_session_id
		WHERE s.session_id = ? ORDER BY f.fact_index`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	var result [][]any
	for rows.Next() {
		values := make([]any, 22)
		pointers := make([]any, len(values))
		for index := range values {
			pointers[index] = &values[index]
		}
		require.NoError(t, rows.Scan(pointers...))
		result = append(result, values)
	}
	require.NoError(t, rows.Err())
	return result
}

func TestUsageSpoolTokenAppendReadsOnlyNewMessages(t *testing.T) {
	t.Parallel()
	for _, count := range []int{8, 2048} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			database, cache := usageSpoolExtractionFixture(t, count)
			read := 0
			cache.fill.observer.messageNormalized = func() { read++ }
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{
				SessionID: "session", Ordinal: count, Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T09:00:00Z", TokenUsage: json.RawMessage(`{"input_tokens":17}`),
			}}))
			versions := []usageSourceVersion{{SessionID: "session"}}
			expected, err := cache.fill.captureFillInstallExpectations(t.Context(), versions)
			require.NoError(t, err)
			spool, extracted, err := cache.fill.extractSessions(t.Context(), versions, expected)
			require.NoError(t, err)
			defer spool.Close()
			assert.Equal(t, 1, read)
			var rows int
			require.NoError(t, spool.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM facts`).Scan(&rows))
			assert.Equal(t, 1, rows)
			_, lost, err := cache.fill.installSpool(t.Context(), spool, []usageSourceVersion{extracted["session"]}, nil, expected, 0)
			require.NoError(t, err)
			assert.Empty(t, lost)
			for _, messages := range [][]Message{
				{{SessionID: "session", Ordinal: count + 1, Role: "user", Timestamp: "2026-08-10T08:59:59Z"}},
				{
					{SessionID: "session", Ordinal: count + 2, Role: "assistant", Model: "model", Timestamp: "2026-08-10T09:02:00Z", TokenUsage: json.RawMessage(`{"input_tokens":13}`)},
					{SessionID: "session", Ordinal: count + 3, Role: "assistant", Model: "model", Timestamp: "2026-08-10T09:01:00Z", TokenUsage: json.RawMessage(`{"input_tokens":17}`)},
				},
				{{SessionID: "session", Ordinal: count + 4, Role: "assistant", Model: "model", Timestamp: "2026-08-10T09:02:00Z", TokenUsage: json.RawMessage(`{"input_tokens":19}`)}},
			} {
				require.NoError(t, database.InsertMessages(t.Context(), messages))
				read = 0
				cache.fill.observer.messageNormalized = func() { read++ }
				_, err := cache.fill.fillSessionsDetached(t.Context(), versions)
				require.NoError(t, err)
				assert.Equal(t, len(messages), read, "seek past every consumed message, including user messages and out-of-order token facts")
			}
			insertSession(t, database, "fallback", "project")
			insertMessages(t, database, Message{
				SessionID: "fallback", Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T09:00:00Z", TokenUsage: json.RawMessage(`{"input_tokens":11}`),
			})
			_, err = cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{{SessionID: "fallback"}})
			require.NoError(t, err)
			_, err = database.getWriter().Exec(t.Context(), `UPDATE messages SET token_usage='{"input_tokens":31}' WHERE session_id='fallback'`)
			require.NoError(t, err)
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{
				SessionID: "session", Ordinal: count + 5, Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T09:02:00Z", TokenUsage: json.RawMessage(`{"input_tokens":23}`),
			}}))
			versions = append(versions, usageSourceVersion{SessionID: "fallback"})
			read = 0
			_, err = cache.fill.fillSessionsDetached(t.Context(), versions)
			require.NoError(t, err)
			assert.Equal(t, 2, read, "one appended message and one edited history share the extraction batch")
			_, err = database.getWriter().Exec(t.Context(), `DELETE FROM messages WHERE session_id='session' AND ordinal>=4`)
			require.NoError(t, err)
			_, err = cache.fill.fillSessionsDetached(t.Context(), versions)
			require.NoError(t, err)

			require.NoError(t, database.InsertMessages(t.Context(), []Message{{
				SessionID: "session", Ordinal: 4, Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T09:00:00Z", TokenUsage: json.RawMessage(`{"input_tokens":17}`),
			}}))
			read = 0
			_, err = cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{{SessionID: "session"}})
			require.NoError(t, err)
			assert.Equal(t, 1, read, "an append after a separately refilled removal retains the surviving prefix")
			full, _, err := cache.fill.extractSessions(t.Context(), versions, nil)
			require.NoError(t, err)
			defer full.Close()
			assert.Equal(t, usageSpoolFactValues(t, full.db, `SELECT * FROM facts ORDER BY session_id, fact_index`),
				usageSpoolFactValues(t, cache.db, `SELECT f.* FROM usage_facts f JOIN usage_cached_sessions c ON c.id=f.cached_session_id ORDER BY c.session_id, f.fact_index`))
		})
	}
}

func TestUsageSpoolAppendFallbacks(t *testing.T) {
	t.Parallel()
	mutate := func(query string) func(*testing.T, *DB, *usageCache) {
		return func(t *testing.T, database *DB, _ *usageCache) {
			t.Helper()
			_, err := database.getWriter().Exec(t.Context(), query)
			require.NoError(t, err)
		}
	}
	for _, tc := range []struct {
		name      string
		setup     func(*testing.T, *DB, *usageCache)
		afterFill func(*testing.T, *DB, *usageCache)
	}{
		{name: "model edit", setup: mutate(`UPDATE messages SET model='other-model' WHERE ordinal=0`)},
		{name: "provider edit", setup: mutate(`UPDATE messages SET provider_id='other-provider' WHERE ordinal=0`)},
		{name: "Claude message identity edit", setup: mutate(`UPDATE messages SET claude_message_id='other-message' WHERE ordinal=0`)},
		{name: "reorder", setup: mutate(`UPDATE messages SET ordinal=-1 WHERE ordinal=0; UPDATE messages SET ordinal=0 WHERE ordinal=1; UPDATE messages SET ordinal=1 WHERE ordinal=-1`)},
		{name: "gap insert", setup: func(t *testing.T, database *DB, cache *usageCache) {
			t.Helper()
			mutate(`DELETE FROM messages WHERE ordinal=2; INSERT INTO messages(session_id,ordinal,role,content,model,timestamp,token_usage) VALUES ('session',8,'assistant','','model','2026-08-10T09:00:00Z','{"input_tokens":11}')`)(t, database, cache)
			_, err := cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{{SessionID: "session"}})
			require.NoError(t, err)
			mutate(`INSERT INTO messages(session_id,ordinal,role,content,model,timestamp,token_usage) VALUES ('session',2,'assistant','','model','2026-08-10T09:00:00Z','{"input_tokens":11}')`)(t, database, cache)
		}},
		{name: "backdated append", setup: mutate(`INSERT INTO messages(session_id,ordinal,role,content,model,timestamp,token_usage) VALUES ('session',8,'assistant','','model','2026-08-09T09:00:00Z','{"input_tokens":11}')`)},
		{name: "activity append", setup: mutate(`INSERT INTO messages(session_id,ordinal,role,content,model,timestamp) VALUES ('session',8,'assistant','','model','2026-08-10T10:00:00Z')`), afterFill: func(t *testing.T, database *DB, cache *usageCache) {
			t.Helper()
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{
				SessionID: "session", Ordinal: 9, Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T11:00:00Z", TokenUsage: json.RawMessage(`{"input_tokens":17}`),
			}}))
			read := 0
			cache.fill.observer.messageNormalized = func() { read++ }
			_, err := cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{{SessionID: "session"}})
			require.NoError(t, err)
			assert.Equal(t, 9, read, "a cached activity fact requires complete extraction")
		}},
		{name: "removed message-source event", setup: func(t *testing.T, database *DB, cache *usageCache) {
			t.Helper()
			events := []UsageEvent{{
				Source: "message", Model: "model", InputTokens: 23, DedupKey: "removed-event",
			}}
			// Artifact imports preserve source strings and use this validation pass.
			_, err := ValidateAndSanitizeContext(t.Context(), nil, nil, events)
			require.NoError(t, err)
			require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", events))
			_, err = cache.fill.fillSessionsDetached(t.Context(), []usageSourceVersion{{SessionID: "session"}})
			require.NoError(t, err)
			require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", nil))
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{
				SessionID: "session", Ordinal: 8, Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T09:00:00Z", TokenUsage: json.RawMessage(`{"input_tokens":17}`),
			}}))
		}},
		{name: "usage event", setup: mutate(`INSERT INTO usage_events(session_id,source,model,input_tokens,occurred_at) VALUES ('session','session','model',19,'2026-08-10T10:00:00Z')`)},
		{name: "Claude suffix replace", setup: func(t *testing.T, database *DB, _ *usageCache) {
			t.Helper()
			_, err := database.WriteSessionIncremental(t.Context(), "session", []Message{{
				SessionID: "session", Ordinal: 7, Role: "assistant", Model: "model",
				Timestamp: "2026-08-10T09:00:00Z", TokenUsage: json.RawMessage(`{"input_tokens":23}`),
			}}, IncrementalSessionUpdate{ReplaceFromOrdinal: new(7)})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, cache := usageSpoolExtractionFixture(t, 8)
			tc.setup(t, database, cache)
			versions := []usageSourceVersion{{SessionID: "session"}}
			_, err := cache.fill.fillSessionsDetached(t.Context(), versions)
			require.NoError(t, err)
			assertFullExtraction := func() {
				t.Helper()
				full, _, err := cache.fill.extractSessions(t.Context(), versions, nil)
				require.NoError(t, err)
				defer full.Close()
				assert.Equal(t, usageSpoolFactValues(t, full.db, `SELECT * FROM facts ORDER BY fact_index`),
					usageSpoolFactValues(t, cache.db, `SELECT * FROM usage_facts ORDER BY fact_index`))
			}
			assertFullExtraction()
			if tc.afterFill != nil {
				tc.afterFill(t, database, cache)
				assertFullExtraction()
			}
		})
	}
}

// A cold cache has no rollup installs, so a fill skips the dedup sharer
// diff. A rollup build that read its facts before that fill committed must
// still see the new sharer when it installs, and rebuild.
func TestUsageColdFillSharerReachesInFlightRollup(t *testing.T) {
	t.Parallel()
	database, cache := usageSpoolExtractionFixture(t, 2)
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	snapshot, err := database.captureUsageQuery(t.Context(), filter, usageQueryKindToken)
	require.NoError(t, err)
	require.Len(t, snapshot.Sessions, 1)
	fills, err := cache.fill.Ensure(t.Context(), snapshot.Versions, 0)
	require.NoError(t, err)
	require.Zero(t, usageCacheCount(t, cache, "usage_rollup_installs"))

	var installs int
	cache.rollup.observer.beforeInstall = func([]usageRollupBuild) {
		installs++
		if installs > 1 {
			return
		}
		insertSession(t, database, "resumed", "project")
		insertMessages(t, database, Message{
			SessionID: "resumed", Ordinal: 0, Role: "assistant", Model: "model",
			Timestamp: "2026-08-10T09:00:00Z", SourceUUID: "message-0",
			TokenUsage: json.RawMessage(`{"input_tokens":10}`),
		})
		_, fillErr := cache.fill.fillSessionsDetached(t.Context(),
			[]usageSourceVersion{{SessionID: "resumed"}})
		require.NoError(t, fillErr)
		require.Zero(t, usageCacheCount(t, cache, "usage_rollup_installs"),
			"the sharer fill must run while the cache has no installs")
	}
	_, _, err = cache.rollup.Ensure(t.Context(), snapshot, fills,
		export.NewPricingResolver(snapshot.PricingRows))
	require.NoError(t, err)
	assert.Greater(t, installs, 1, "the first install must reject the stale build")
	cache.rollup.observer.beforeInstall = nil
	assert.Equal(t, getDailyUsageLegacyForRollupTest(t, database, filter),
		getDailyUsageRollupForTest(t, database, filter))
}

func TestUsageCacheInstallSpoolSessionsQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cache, err := initializeUsageCache(ctx, filepath.Join(t.TempDir(), "usage.db"), "plan-test", true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.closeHandles()) })

	conn, err := cache.db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	// Seed a tiny fixture and populate sqlite_stat1 with large-archive row
	// estimates so SQLite plans against realistic table sizes without building
	// a large database in unit tests.
	_, err = conn.ExecContext(ctx, `
		INSERT INTO usage_cached_sessions(
			session_id, source_sync_marker, source_transcript_rev,
			usage_event_fingerprint, install_revision, source_usage_generation
		) VALUES
			('s1', 'm1', 't1', '', 1, 'g1'),
			('s2', 'm1', 't1', '', 2, 'g1')`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `
		INSERT INTO usage_facts(
			cached_session_id, fact_index, source, message_ordinal, timestamp_ms,
			timestamp_ns, raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
			reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
			cache_read_tokens, web_search_requests, reported_cost_microdollars,
			cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
			source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
		) VALUES
			(1, 0, 'message', 0, 1770000000000, 0, '2026-08-10T12:00:00Z', 0, 'model-a',
			 100, 20, 0, '', 0, 0, 0, 0, NULL, '', '', 0, '', '', '', '', 1, 0, 20),
			(1, 1, 'message', 1, 1770000001000, 0, '2026-08-10T12:00:01Z', 0, 'model-a',
			 100, 20, 0, '', 0, 0, 0, 0, NULL, '', '', 0, '', '', '', '', 1, 0, 20)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `ANALYZE`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `
		UPDATE sqlite_stat1 SET stat = '180000 1' WHERE tbl = 'usage_cached_sessions';
		UPDATE sqlite_stat1 SET stat = '5000000 28 1' WHERE tbl = 'usage_facts' AND idx IS NOT NULL;
		UPDATE sqlite_stat1 SET stat = '5000000' WHERE tbl = 'usage_facts' AND idx IS NULL;
		ANALYZE sqlite_master;`)
	require.NoError(t, err)

	spool, err := newUsageFactSpool(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.Close()) })
	_, err = spool.db.ExecContext(ctx, `
		INSERT INTO sessions(session_id, install_revision, message_count, activity_count, event_count)
		VALUES ('s1', 1, 1, 0, 0), ('s2', 2, 1, 0, 0)`)
	require.NoError(t, err)
	_, err = spool.db.ExecContext(ctx, `
		INSERT INTO facts(
			session_id, fact_index, source, message_ordinal, timestamp_ms,
			timestamp_ns, raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
			reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
			cache_read_tokens, web_search_requests, reported_cost_microdollars,
			cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
			source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
		) VALUES
			('s1', 0, 'message', 0, 1770000000000, 0, '2026-08-10T12:00:00Z', 0, 'model-a',
			 150, 25, 0, '', 0, 0, 0, 0, NULL, '', '', 0, '', '', '', '', 1, 0, 25),
			('s2', 0, 'message', 0, 1770000000000, 0, '2026-08-10T12:00:00Z', 0, 'model-a',
			 999, 99, 0, '', 0, 0, 0, 0, NULL, '', '', 0, '', '', '', '', 1, 0, 99)`)
	require.NoError(t, err)

	_, err = conn.ExecContext(ctx, `ATTACH DATABASE ? AS usage_fill_spool`, spool.path)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE usage_fill_spool`)
	})

	// Install only s1 while the spool contains facts for both s1 and s2.
	got, err := installSpoolSessions(ctx, conn, []usageSourceVersion{{
		SessionID:             "s1",
		SyncMarker:            "m2",
		TranscriptRevision:    "t2",
		UsageGeneration:       "g2",
		UsageEventFingerprint: "fp-s1",
	}})
	require.NoError(t, err)
	require.Contains(t, got, "s1")

	// Obsolete tail fact_index=1 for s1 must be pruned, fact_index=0 updated,
	// and un-installed s2 left untouched.
	var s1Count, s1Input, s2Count int
	require.NoError(t, conn.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens), 0) FROM usage_facts WHERE cached_session_id = 1`).Scan(&s1Count, &s1Input))
	assert.Equal(t, 1, s1Count)
	assert.Equal(t, 150, s1Input)
	require.NoError(t, conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM usage_facts WHERE cached_session_id = 2`).Scan(&s2Count))
	assert.Equal(t, 0, s2Count)

	explain := func(query string, args ...any) string {
		t.Helper()
		rows, qErr := conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, qErr)
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			lines = append(lines, detail)
		}
		require.NoError(t, rows.Err())
		return strings.Join(lines, "\n")
	}

	prunePlan := explain(usageInstallPruneFactsSQL,
		usageActivityFactBase, usageActivityFactBase, usageEventFactBase, usageEventFactBase)
	assert.NotContains(t, prunePlan, "SCAN cached", "prune query must not scan usage_cached_sessions:\n%s", prunePlan)
	assert.NotContains(t, prunePlan, "SCAN usage_cached_sessions", "prune query must not scan usage_cached_sessions:\n%s", prunePlan)
	assert.Contains(t, prunePlan, "SCAN install USING COVERING INDEX", "prune query must drive from usage_install_sessions covering index:\n%s", prunePlan)
	assert.Contains(t, prunePlan, "SEARCH cached USING COVERING INDEX", "prune query must probe usage_cached_sessions by session_id:\n%s", prunePlan)

	upsertPlan := explain(usageInstallUpsertFactsSQL)
	assert.NotContains(t, upsertPlan, "SCAN cached", "upsert query must not scan usage_cached_sessions:\n%s", upsertPlan)
	assert.NotContains(t, upsertPlan, "SCAN usage_cached_sessions", "upsert query must not scan usage_cached_sessions:\n%s", upsertPlan)
	assert.NotContains(t, upsertPlan, "SCAN facts", "upsert query must probe usage_fill_spool.facts by session_id:\n%s", upsertPlan)
	assert.Contains(t, upsertPlan, "SCAN install USING COVERING INDEX", "upsert query must drive from usage_install_sessions covering index:\n%s", upsertPlan)
	assert.Contains(t, upsertPlan, "SEARCH cached USING COVERING INDEX", "upsert query must probe usage_cached_sessions by session_id:\n%s", upsertPlan)
	assert.Contains(t, upsertPlan, "SEARCH facts USING PRIMARY KEY", "upsert query must probe usage_fill_spool.facts by session_id:\n%s", upsertPlan)
}
