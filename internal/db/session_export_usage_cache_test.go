package db

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func warmSessionExportUsageCache(t *testing.T, d *DB) {
	t.Helper()
	ctx := t.Context()
	d.StartUsageCacheBackfill(ctx)
	require.NoError(t, d.WaitUsageCacheBackfill(ctx))
}

func collectPaginatedSessionExport(
	t *testing.T, d *DB, opts SessionExportOptions,
) []SessionExportResult {
	t.Helper()
	var pages []SessionExportResult
	for {
		res, err := d.ExportSessionSummaries(t.Context(), opts)
		require.NoError(t, err)
		pages = append(pages, res)
		if res.NextCursor == "" {
			break
		}
		opts.Cursor = res.NextCursor
	}
	return pages
}

func seedRichUsageCacheExportArchive(t *testing.T) (*DB, string) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	seedSessionExportPricing(t, d)

	// 1. Standard computed Claude session with 5m + 1h cache writes, web search,
	// reasoning tokens, and intra-session Claude snapshot dedup.
	insertExportSession(t, d, Session{
		ID: "s-claude-std", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: Ptr("2026-05-01T10:00:00Z"), EndedAt: Ptr("2026-05-01T10:10:00Z"),
		MessageCount: 4, UserMessageCount: 1,
	})
	insertMessages(t, d,
		Message{SessionID: "s-claude-std", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T10:00:05Z"},
		Message{
			SessionID: "s-claude-std", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T10:01:00Z", Model: "model-computed",
			ClaudeMessageID: "cm-intra", ClaudeRequestID: "cr-intra",
			TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":50,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_1h_input_tokens":100},"cache_read_input_tokens":500,"server_tool_use":{"web_search_requests":1}}`),
		},
		Message{
			SessionID: "s-claude-std", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-05-01T10:01:05Z", Model: "model-computed",
			ClaudeMessageID: "cm-intra", ClaudeRequestID: "cr-intra",
			TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":180,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_1h_input_tokens":100},"cache_read_input_tokens":500,"server_tool_use":{"web_search_requests":2}}`),
		},
		Message{
			SessionID: "s-claude-std", Ordinal: 3, Role: "assistant",
			Timestamp: "2026-05-01T10:02:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":400,"output_tokens":120,"reasoning_tokens":80}`),
		},
	)

	// 2 & 3. Cross-session Claude snapshot peers (exercises rollup exceptions -> Tier 2).
	insertExportSession(t, d, Session{
		ID: "s-peer-owner", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: Ptr("2026-05-01T11:00:00Z"), EndedAt: Ptr("2026-05-01T11:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	insertExportSession(t, d, Session{
		ID: "s-peer-child", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: Ptr("2026-05-01T11:01:00Z"), EndedAt: Ptr("2026-05-01T11:06:00Z"),
		MessageCount: 2, UserMessageCount: 1,
		ParentSessionID: Ptr("s-peer-owner"), RelationshipType: "subagent",
	})
	insertMessages(t, d,
		Message{SessionID: "s-peer-owner", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:00:05Z"},
		Message{
			SessionID: "s-peer-owner", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T11:01:00Z", Model: "model-computed",
			ClaudeMessageID: "cm-cross", ClaudeRequestID: "cr-cross",
			TokenUsage: jsontext.Value(`{"input_tokens":600,"output_tokens":40}`),
		},
		Message{SessionID: "s-peer-child", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:01:05Z"},
		Message{
			SessionID: "s-peer-child", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T11:02:00Z", Model: "model-computed",
			ClaudeMessageID: "cm-cross", ClaudeRequestID: "cr-cross",
			TokenUsage: jsontext.Value(`{"input_tokens":600,"output_tokens":140,"server_tool_use":{"web_search_requests":1}}`),
		},
	)

	// 4. Zero-token non-contributing message mixed with a contributing message
	// (verifies request_count parity when zero-token rows are present).
	insertExportSession(t, d, Session{
		ID: "s-zero-token", Project: "proj-b", Machine: "local", Agent: "claude",
		StartedAt: Ptr("2026-05-01T12:00:00Z"), EndedAt: Ptr("2026-05-01T12:05:00Z"),
		MessageCount: 3, UserMessageCount: 1,
	})
	insertMessages(t, d,
		Message{SessionID: "s-zero-token", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T12:00:05Z"},
		Message{
			SessionID: "s-zero-token", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T12:01:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
		Message{
			SessionID: "s-zero-token", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-05-01T12:02:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":500,"output_tokens":100}`),
		},
	)

	// 5. Unpriced model with web searches (unpriced web search fee must not be
	// added to session cost and HasCost must stay false).
	insertExportSession(t, d, Session{
		ID: "s-unpriced", Project: "proj-b", Machine: "local", Agent: "claude",
		StartedAt: Ptr("2026-05-01T13:00:00Z"), EndedAt: Ptr("2026-05-01T13:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	insertMessages(t, d,
		Message{SessionID: "s-unpriced", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T13:00:05Z"},
		Message{
			SessionID: "s-unpriced", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T13:01:00Z", Model: "model-unpriced-xyz",
			TokenUsage: jsontext.Value(`{"input_tokens":200,"output_tokens":50,"server_tool_use":{"web_search_requests":2}}`),
		},
	)

	// 6. Usage events: reported cost, recorded cost beaten by catalog, and
	// recorded cost on an unpriced model.
	insertExportSession(t, d, Session{
		ID: "s-events", Project: "proj-c", Machine: "local", Agent: "opencode",
		StartedAt: Ptr("2026-05-01T14:00:00Z"), EndedAt: Ptr("2026-05-01T14:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	insertMessages(t, d,
		Message{SessionID: "s-events", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T14:00:05Z"},
		Message{SessionID: "s-events", Ordinal: 1, Role: "assistant", Timestamp: "2026-05-01T14:01:00Z"},
	)
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "s-events", []UsageEvent{
		{
			SessionID: "s-events", Source: "provider_event", DedupKey: "ev-reported",
			OccurredAt: "2026-05-01T14:01:00Z", Model: "model-reported",
			InputTokens: 100, OutputTokens: 50,
			Cost: Ptr(money.Money{Microdollars: 42000}),
		},
		{
			SessionID: "s-events", Source: "provider_event", DedupKey: "ev-recorded-beaten",
			OccurredAt: "2026-05-01T14:02:00Z", Model: "model-computed",
			InputTokens: 0, OutputTokens: 0,
			Cost: Ptr(money.Money{Microdollars: 99000}), CostStatus: usagefacts.CostStatusRecorded,
		},
		{
			SessionID: "s-events", Source: "provider_event", DedupKey: "ev-recorded-unpriced",
			OccurredAt: "2026-05-01T14:03:00Z", Model: "model-unpriced-ev",
			InputTokens: 300, OutputTokens: 100,
			Cost: Ptr(money.Money{Microdollars: 77000}), CostStatus: usagefacts.CostStatusRecorded,
		},
	}))

	// 7. Copilot authoritative reported total replacing per-row computed estimates.
	insertExportSession(t, d, Session{
		ID: "s-copilot", Project: "proj-c", Machine: "local", Agent: "copilot",
		StartedAt: Ptr("2026-05-01T15:00:00Z"), EndedAt: Ptr("2026-05-01T15:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	insertMessages(t, d,
		Message{SessionID: "s-copilot", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T15:00:05Z"},
		Message{
			SessionID: "s-copilot", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T15:01:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":500,"output_tokens":200}`),
		},
	)
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "s-copilot", []UsageEvent{
		{
			SessionID: "s-copilot", Source: "copilot_usage", DedupKey: "cop-total",
			OccurredAt: "2026-05-01T15:02:00Z", Model: "model-computed",
			Cost:       Ptr(money.Money{Microdollars: 123456}),
			CostSource: CopilotReportedCostSource,
		},
	}))

	// 8. Session with zero usage messages.
	insertExportSession(t, d, Session{
		ID: "s-no-usage", Project: "proj-c", Machine: "local", Agent: "claude",
		StartedAt: Ptr("2026-05-01T16:00:00Z"), EndedAt: Ptr("2026-05-01T16:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	insertMessages(t, d,
		Message{SessionID: "s-no-usage", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T16:00:05Z"},
		Message{SessionID: "s-no-usage", Ordinal: 1, Role: "assistant", Timestamp: "2026-05-01T16:01:00Z"},
	)

	return d, path
}

func TestSessionExportWarmCacheParityWithUncached(t *testing.T) {
	ctx := t.Context()
	d, path := seedRichUsageCacheExportArchive(t)

	filter := SessionFilter{IncludeChildren: true}
	allOpts := SessionExportOptions{Filter: filter, Limit: 3}
	v7Opts := SessionExportOptions{SchemaVersion: export.SessionSummarySchemaVersion, Filter: filter, Limit: 3}
	v8Opts := SessionExportOptions{SchemaVersion: export.SessionSummaryIDOrderSchemaVersion, Filter: filter, Limit: 3}

	// Capture pure uncached raw baseline before any usage cache exists.
	roCold, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	defer func() { _ = roCold.Close() }()

	wantAll, err := roCold.ExportAllSessionSummaries(ctx, allOpts)
	require.NoError(t, err)
	wantV7 := collectPaginatedSessionExport(t, roCold, v7Opts)
	wantV8 := collectPaginatedSessionExport(t, roCold, v8Opts)
	require.NoError(t, roCold.Close())

	// Warm the persistent usage cache (usage-cache-v24).
	warmSessionExportUsageCache(t, d)

	// Reopen read-only and verify openSessionExportUsageCache activates and
	// hits Tier 1 for clean sessions.
	roWarm, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	defer func() { _ = roWarm.Close() }()

	// Confirm the usage cache is actually engaged for this read-only handle.
	tx, err := roWarm.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	dbID, err := roWarm.GetDatabaseID(ctx)
	require.NoError(t, err)
	pRows, pDigest, err := roWarm.snapshotPricing(ctx, tx, dbID)
	require.NoError(t, err)
	uc := roWarm.openSessionExportUsageCache(ctx, tx, dbID, pRows, pDigest)
	require.NotNil(t, uc, "warmed usage cache must be opened by read-only export")
	uc.Close()
	require.NoError(t, tx.Rollback())

	gotAll, err := roWarm.ExportAllSessionSummaries(ctx, allOpts)
	require.NoError(t, err)
	gotV7 := collectPaginatedSessionExport(t, roWarm, v7Opts)
	gotV8 := collectPaginatedSessionExport(t, roWarm, v8Opts)

	assertSessionExportPagesEqual(t, wantAll, gotAll, "ExportAllSessionSummaries warm cache must match uncached output")
	assertSessionExportPagesEqual(t, wantV7, gotV7, "v7 paginated warm cache must match uncached output")
	assertSessionExportPagesEqual(t, wantV8, gotV8, "v8 paginated warm cache must match uncached output")
}

// assertSessionExportPagesEqual compares full export pages while stripping the
// per-handle HMAC signature suffix from NextCursor (read-only handles mint an
// ephemeral cursor signing key).
func assertSessionExportPagesEqual(
	t *testing.T, want, got []SessionExportResult, msg string,
) {
	t.Helper()
	stripSig := func(pages []SessionExportResult) []SessionExportResult {
		out := make([]SessionExportResult, len(pages))
		for i, p := range pages {
			if payload, _, ok := strings.Cut(p.NextCursor, "."); ok {
				p.NextCursor = payload
			}
			out[i] = p
		}
		return out
	}
	assert.Equal(t, stripSig(want), stripSig(got), msg)
}

func TestSessionExportUsageCacheInvalidationAndPricingChanges(t *testing.T) {
	t.Run("pricing_override_invalidates_tier1", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		// Override pricing for model-computed without rebuilding the cache.
		require.NoError(t, d.UpsertModelPricing([]ModelPricing{{
			ModelPattern:         "model-computed",
			InputPerMTok:         money.Money{Microdollars: 9_000_000},
			OutputPerMTok:        money.Money{Microdollars: 27_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 11_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 900_000},
		}}))

		roWarm, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()

		opts := SessionExportOptions{
			Filter: SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		// Remove the cache file to compute the authoritative uncached result.
		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		require.NoError(t, roWarm.Close())
		require.NoError(t, d.Close())
		cachePath := usageCacheGenerationPath(path, usageCacheFormatVersion, dbID)
		require.NoError(t, os.Remove(cachePath))

		roCold, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roCold.Close() }()
		wantCold, err := roCold.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		assertSessionExportPagesEqual(t, wantCold, gotWarm, "pricing change must bypass stale Tier 1 rollups and match uncached export")
	})

	t.Run("dirty_session_and_claude_peer_invalidation", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		// Mutate peer child with a higher-output snapshot and update usage events
		// on s-events without updating the usage cache.
		insertMessages(t, d, Message{
			SessionID: "s-peer-child", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-05-01T11:02:30Z", Model: "model-computed",
			ClaudeMessageID: "cm-cross", ClaudeRequestID: "cr-cross",
			TokenUsage: jsontext.Value(`{"input_tokens":600,"output_tokens":500,"server_tool_use":{"web_search_requests":3}}`),
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "s-events", []UsageEvent{
			{
				SessionID: "s-events", Source: "provider_event", DedupKey: "ev-reported",
				OccurredAt: "2026-05-01T14:01:00Z", Model: "model-reported",
				InputTokens: 100, OutputTokens: 50,
				Cost: Ptr(money.Money{Microdollars: 88000}),
			},
		}))

		roWarm, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()

		opts := SessionExportOptions{
			Filter: SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		require.NoError(t, roWarm.Close())
		require.NoError(t, d.Close())
		require.NoError(t, os.Remove(usageCacheGenerationPath(path, usageCacheFormatVersion, dbID)))

		roCold, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roCold.Close() }()
		wantCold, err := roCold.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		assertSessionExportPagesEqual(t, wantCold, gotWarm, "dirty session and its Claude snapshot peer must invalidate cached usage")
	})

	t.Run("deleted_claude_peer_invalidation", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		// Soft-delete the snapshot owner without updating the usage cache;
		// s-peer-child must now receive credit for the shared snapshot.
		require.NoError(t, d.SoftDeleteSession(ctx, "s-peer-owner"))

		roWarm, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()

		opts := SessionExportOptions{
			Filter: SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		require.NoError(t, roWarm.Close())
		require.NoError(t, d.Close())
		require.NoError(t, os.Remove(usageCacheGenerationPath(path, usageCacheFormatVersion, dbID)))

		roCold, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roCold.Close() }()
		wantCold, err := roCold.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		assertSessionExportPagesEqual(t, wantCold, gotWarm, "deleting a Claude snapshot peer must invalidate surviving peers")
	})

	t.Run("snapshot_isolation_rejects_future_cache", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		ro, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = ro.Close() }()

		opts := SessionExportOptions{
			Filter: SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		wantBefore, err := ro.ExportSessionSummaries(ctx, opts)
		require.NoError(t, err)

		// Pin a read snapshot BEFORE a subsequent write and cache update.
		tx, err := ro.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var pin int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&pin))

		// Commit a new message and advance the usage cache past tx's snapshot.
		insertMessages(t, d, Message{
			SessionID: "s-claude-std", Ordinal: 4, Role: "assistant",
			Timestamp: "2026-05-01T10:03:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":50000,"output_tokens":10000}`),
		})
		_, err = d.GetDailyUsage(ctx, UsageFilter{From: "2026-05-01", To: "2026-05-01"})
		require.NoError(t, err)

		gotPinned, err := ro.exportSessionSummariesTx(
			ctx, tx, opts, true, sessionExportActivitySource{},
		)
		require.NoError(t, err)
		assert.Equal(t, wantBefore, gotPinned,
			"export transaction pinned before a cache update must ignore future cache state")
	})

	t.Run("readonly_directory_does_not_fail_or_create_files", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory read-only permissions")
		}
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		roBefore, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		opts := SessionExportOptions{
			Filter: SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		want, err := roBefore.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		cachePath := usageCacheGenerationPath(path, usageCacheFormatVersion, dbID)
		require.NoError(t, roBefore.Close())
		require.NoError(t, d.Close())

		// Switch both archive and cache out of WAL mode so SQLite does not
		// require creating -shm files when opening inside a 0555 directory.
		for _, dbFile := range []string{path, cachePath} {
			raw, openErr := sql.Open("sqlite3", dbFile)
			require.NoError(t, openErr)
			_, execErr := raw.ExecContext(ctx, `PRAGMA journal_mode=DELETE`)
			require.NoError(t, execErr)
			require.NoError(t, raw.Close())
		}

		dir := filepath.Dir(path)
		entriesBefore, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(dir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

		roAfter, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		defer func() { _ = roAfter.Close() }()

		got, err := roAfter.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		assertSessionExportPagesEqual(t, want, got, "read-only directory export must match baseline")

		entriesAfter, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entriesAfter, len(entriesBefore),
			"read-only export must not create files in archive directory")
	})
}

func TestSessionExportQueryPlans(t *testing.T) {
	ctx := t.Context()
	d := testSessionExportDB(t)

	// Insert enough rows across two time ranges so ANALYZE gives realistic
	// selectivity for ActiveSince and message covering indexes.
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for i := range 60 {
		id := fmt.Sprintf("plan-%03d", i)
		start := base.Add(time.Duration(i) * 12 * time.Hour).Format(time.RFC3339)
		end := base.Add(time.Duration(i)*12*time.Hour + 5*time.Minute).Format(time.RFC3339)
		insertExportSession(t, d, Session{
			ID: id, Project: "proj", Machine: "local", Agent: "claude",
			StartedAt: &start, EndedAt: &end, MessageCount: 2, UserMessageCount: 1,
		})
		insertMessages(t, d,
			Message{SessionID: id, Ordinal: 0, Role: "user", Timestamp: start},
			Message{
				SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: end,
				Model: "model-computed", TokenUsage: jsontext.Value(`{"input_tokens":10,"output_tokens":5}`),
			},
		)
	}
	_, err := d.getWriter().Exec(ctx, `ANALYZE`)
	require.NoError(t, err)

	explain := func(q sessionExportQuerier, query string, args ...any) string {
		rows, err := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		defer rows.Close()
		return strings.Join(explainQueryPlanDetails(t, rows), "\n")
	}

	activeSince := base.Add(45 * 12 * time.Hour).Format(time.RFC3339)

	// 1. ActiveSince v7 scan uses idx_sessions_search_recency, never idx_sessions_message_count.
	whereV7, argsV7 := buildSessionExportFilterForAlias(SessionFilter{
		ActiveSince: activeSince, IncludeChildren: true,
	}, "")
	qV7 := `SELECT id, ` + sessionExportLastActivityExpr() + ` AS last_activity_at, ` +
		sessionExportLastActivitySortExpr() + ` AS last_activity_sort FROM sessions WHERE ` +
		whereV7 + ` AND ` + sessionExportLastActivitySortExpr() + ` <= ? ORDER BY last_activity_sort DESC, id ASC`
	planV7 := explain(d.getReader(), qV7, append(append([]any{}, argsV7...), 2461500.0)...)
	assert.Contains(t, planV7, "idx_sessions_search_recency")
	assert.NotContains(t, planV7, "idx_sessions_message_count")

	// 2. Paginated v8 (page 2+) walks primary key order without a top-level temp B-tree sort.
	whereV8, argsV8 := buildSessionExportIDOrderFilterForAlias(SessionFilter{
		ActiveSince: activeSince, IncludeChildren: true,
	}, "")
	qV8, qArgsV8 := sessionExportRowsQuery(sessionExportActivitySource{}, whereV8, argsV8, 0,
		sessionExportCursorPayload{
			Order:     sessionExportIDOrder,
			Watermark: "2026-06-01T00:00:00Z",
			LastID:    "plan-045",
		}, 10)
	v8Rows, err := d.getReader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+qV8, qArgsV8...)
	require.NoError(t, err)
	defer v8Rows.Close()
	var topLevelV8 []string
	var allV8 []string
	for v8Rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, v8Rows.Scan(&id, &parent, &notUsed, &detail))
		allV8 = append(allV8, detail)
		if parent == 0 {
			topLevelV8 = append(topLevelV8, detail)
		}
	}
	require.NoError(t, v8Rows.Err())
	topPlanV8 := strings.Join(topLevelV8, "\n")
	assert.Contains(t, topPlanV8, "SEARCH sessions USING INDEX sqlite_autoindex_sessions_1")
	assert.NotContains(t, topPlanV8, "USE TEMP B-TREE FOR ORDER BY")
	assert.NotContains(t, strings.Join(allV8, "\n"), "idx_sessions_message_count")

	// 3. Batched assistant count uses covering index idx_messages_session_role.
	planAsst := explain(d.getReader(),
		`SELECT session_id, COUNT(*) FROM messages WHERE session_id IN (?, ?) AND role = 'assistant' AND is_system = 0 GROUP BY session_id`,
		"plan-050", "plan-051")
	assert.Contains(t, planAsst, "USING COVERING INDEX idx_messages_session_role")

	// 4. Raw usage messages query uses covering index idx_messages_usage_session_covering.
	planUsage := explain(d.getReader(), `
		SELECT m.session_id, m.ordinal, COALESCE(m.timestamp, ''), m.model,
			m.provider_id, m.token_usage, m.claude_message_id, m.claude_request_id, m.source_uuid
		FROM messages m
		WHERE m.session_id IN (?, ?) AND `+usageMessageSourceEligibility,
		"plan-050", "plan-051")
	assert.Contains(t, planUsage, "USING COVERING INDEX idx_messages_usage_session_covering")

	// 5. Usage cache rollup zone ahead-check seeks usage_rollup_installs_changes.
	warmSessionExportUsageCache(t, d)
	dbID, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	gen, release, ok := d.usageCache.acquireExistingGeneration(dbID)
	require.True(t, ok)
	defer release()
	planZone := explain(gen.db, `
		SELECT EXISTS(
			SELECT 1 FROM usage_rollup_installs
			WHERE timezone_id = ? AND install_revision >= ? AND source_change_revision > ?
		)`, 1, 1, 100)
	assert.Contains(t, planZone, "USING COVERING INDEX usage_rollup_installs_changes (timezone_id=? AND install_revision>?)")
}

func TestSessionExportWorktreeIndexMatching(t *testing.T) {
	ctx := t.Context()
	d := testSessionExportDB(t)

	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for _, obs := range []export.ProjectIdentityObservation{
		{
			Project: "repo", Machine: "local",
			RootPath: "/work/repo", WorktreeName: "main", WorktreeRootPath: "/work/repo",
			GitRemote: "https://github.com/acme/repo.git", ObservedAt: now,
		},
		{
			Project: "repo", Machine: "local",
			RootPath: "/work/repo/wt/feature", WorktreeName: "feature", WorktreeRootPath: "/work/repo/wt/feature",
			GitRemote: "https://github.com/acme/repo.git", ObservedAt: now,
		},
		// Duplicate root with lexicographically later git_remote must lose tie-break.
		{
			Project: "repo", Machine: "local",
			RootPath: "/work/repo/wt/feature", WorktreeName: "feature-late", WorktreeRootPath: "/work/repo/wt/feature",
			GitRemote: "https://github.com/zzz/repo.git", ObservedAt: now,
		},
	} {
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	}

	idx, err := listSessionExportWorktreeIndex(ctx, d.getReader(), []string{"repo"})
	require.NoError(t, err)
	byRoot := idx["repo\x00local"]
	require.NotEmpty(t, byRoot)

	// Nested path picks longest matching worktree prefix and preserves tie-break.
	wt, ok := sessionExportWorktreeForRow(SessionSummaryRow{Cwd: "/work/repo/wt/feature/internal/db"}, byRoot)
	require.True(t, ok)
	require.NotNil(t, wt.Name)
	assert.Equal(t, "feature", *wt.Name)

	// Sibling directory under repo picks outer repo worktree, never sibling prefix.
	wt, ok = sessionExportWorktreeForRow(SessionSummaryRow{Cwd: "/work/repo/wt/feature-other/pkg"}, byRoot)
	require.True(t, ok)
	require.NotNil(t, wt.Name)
	assert.Equal(t, "main", *wt.Name)

	// Outside repo or empty/dot CWD matches nothing.
	_, ok = sessionExportWorktreeForRow(SessionSummaryRow{Cwd: "/work/repo-other"}, byRoot)
	assert.False(t, ok)
	_, ok = sessionExportWorktreeForRow(SessionSummaryRow{Cwd: ""}, byRoot)
	assert.False(t, ok)
	_, ok = sessionExportWorktreeForRow(SessionSummaryRow{Cwd: "."}, byRoot)
	assert.False(t, ok)
}
