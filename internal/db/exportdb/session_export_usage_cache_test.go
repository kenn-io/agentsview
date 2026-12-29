package exportdb

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func warmSessionExportUsageCache(t *testing.T, d *usagedb.Usage) {
	t.Helper()
	ctx := t.Context()
	d.StartUsageCacheBackfill(ctx)
	require.NoError(t, d.WaitUsageCacheBackfill(ctx))
}

func collectPaginatedSessionExport(
	t *testing.T, d *Export, opts SessionExportOptions,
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

func seedRichUsageCacheExportArchive(t *testing.T) (*usagedb.Usage, string) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	core, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := usagedb.New(core)
	t.Cleanup(func() { _ = d.Close() })

	seedSessionExportPricing(t, d.DB)

	// 1. Standard computed Claude session with 5m + 1h cache writes, web search,
	// reasoning tokens, and intra-session Claude snapshot dedup.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-claude-std", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T10:10:00Z"),
		MessageCount: 4, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-claude-std", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T10:00:05Z"},
		db.Message{
			SessionID: "s-claude-std", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T10:01:00Z", Model: "model-computed",
			ClaudeMessageID: "cm-intra", ClaudeRequestID: "cr-intra",
			TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":50,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_1h_input_tokens":100},"cache_read_input_tokens":500,"server_tool_use":{"web_search_requests":1}}`),
		},
		db.Message{
			SessionID: "s-claude-std", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-05-01T10:01:05Z", Model: "model-computed",
			ClaudeMessageID: "cm-intra", ClaudeRequestID: "cr-intra",
			TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":180,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_1h_input_tokens":100},"cache_read_input_tokens":500,"server_tool_use":{"web_search_requests":2}}`),
		},
		db.Message{
			SessionID: "s-claude-std", Ordinal: 3, Role: "assistant",
			Timestamp: "2026-05-01T10:02:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":400,"output_tokens":120,"reasoning_tokens":80}`),
		},
	)

	// 2 & 3. Cross-session Claude snapshot peers (exercises rollup exceptions -> Tier 2).
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-peer-owner", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T11:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T11:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-peer-child", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T11:01:00Z"), EndedAt: coretest.Ptr("2026-05-01T11:06:00Z"),
		MessageCount: 2, UserMessageCount: 1,
		ParentSessionID: coretest.Ptr("s-peer-owner"), RelationshipType: "subagent",
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-peer-owner", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:00:05Z"},
		db.Message{
			SessionID: "s-peer-owner", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T11:01:00Z", Model: "model-computed",
			ClaudeMessageID: "cm-cross", ClaudeRequestID: "cr-cross",
			TokenUsage: jsontext.Value(`{"input_tokens":600,"output_tokens":40}`),
		},
		db.Message{SessionID: "s-peer-child", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:01:05Z"},
		db.Message{
			SessionID: "s-peer-child", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T11:02:00Z", Model: "model-computed",
			ClaudeMessageID: "cm-cross", ClaudeRequestID: "cr-cross",
			TokenUsage: jsontext.Value(`{"input_tokens":600,"output_tokens":140,"server_tool_use":{"web_search_requests":1}}`),
		},
	)

	// 4. Zero-token non-contributing message mixed with a contributing message
	// (verifies request_count parity when zero-token rows are present).
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-zero-token", Project: "proj-b", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T12:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T12:05:00Z"),
		MessageCount: 3, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-zero-token", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T12:00:05Z"},
		db.Message{
			SessionID: "s-zero-token", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T12:01:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
		db.Message{
			SessionID: "s-zero-token", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-05-01T12:02:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":500,"output_tokens":100}`),
		},
	)

	// 5. Unpriced model with web searches (unpriced web search fee must not be
	// added to session cost and HasCost must stay false).
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-unpriced", Project: "proj-b", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T13:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T13:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-unpriced", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T13:00:05Z"},
		db.Message{
			SessionID: "s-unpriced", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T13:01:00Z", Model: "model-unpriced-xyz",
			TokenUsage: jsontext.Value(`{"input_tokens":200,"output_tokens":50,"server_tool_use":{"web_search_requests":2}}`),
		},
	)

	// 6. Usage events: reported cost, recorded cost beaten by catalog, and
	// recorded cost on an unpriced model.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-events", Project: "proj-c", Machine: "local", Agent: "opencode",
		StartedAt: coretest.Ptr("2026-05-01T14:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T14:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-events", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T14:00:05Z"},
		db.Message{SessionID: "s-events", Ordinal: 1, Role: "assistant", Timestamp: "2026-05-01T14:01:00Z"},
	)
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "s-events", []db.UsageEvent{
		{
			SessionID: "s-events", Source: "provider_event", DedupKey: "ev-reported",
			OccurredAt: "2026-05-01T14:01:00Z", Model: "model-reported",
			InputTokens: 100, OutputTokens: 50,
			Cost: coretest.Ptr(money.Money{Microdollars: 42000}),
		},
		{
			SessionID: "s-events", Source: "provider_event", DedupKey: "ev-recorded-beaten",
			OccurredAt: "2026-05-01T14:02:00Z", Model: "model-computed",
			InputTokens: 0, OutputTokens: 0,
			Cost: coretest.Ptr(money.Money{Microdollars: 99000}), CostStatus: usagefacts.CostStatusRecorded,
		},
		{
			SessionID: "s-events", Source: "provider_event", DedupKey: "ev-recorded-unpriced",
			OccurredAt: "2026-05-01T14:03:00Z", Model: "model-unpriced-ev",
			InputTokens: 300, OutputTokens: 100,
			Cost: coretest.Ptr(money.Money{Microdollars: 77000}), CostStatus: usagefacts.CostStatusRecorded,
		},
	}))

	// 7. Copilot authoritative reported total replacing per-row computed estimates.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-copilot", Project: "proj-c", Machine: "local", Agent: "copilot",
		StartedAt: coretest.Ptr("2026-05-01T15:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T15:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-copilot", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T15:00:05Z"},
		db.Message{
			SessionID: "s-copilot", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T15:01:00Z", Model: "model-computed",
			TokenUsage: jsontext.Value(`{"input_tokens":500,"output_tokens":200}`),
		},
	)
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "s-copilot", []db.UsageEvent{
		{
			SessionID: "s-copilot", Source: "copilot_usage", DedupKey: "cop-total",
			OccurredAt: "2026-05-01T15:02:00Z", Model: "model-computed",
			Cost:       coretest.Ptr(money.Money{Microdollars: 123456}),
			CostSource: usagedb.CopilotReportedCostSource,
		},
	}))

	// 8. Session with zero usage messages.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-no-usage", Project: "proj-c", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T16:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T16:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-no-usage", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T16:00:05Z"},
		db.Message{SessionID: "s-no-usage", Ordinal: 1, Role: "assistant", Timestamp: "2026-05-01T16:01:00Z"},
	)

	return d, path
}

func TestSessionExportWarmCacheParityWithUncached(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, path := seedRichUsageCacheExportArchive(t)

	filter := db.SessionFilter{IncludeChildren: true}
	allOpts := SessionExportOptions{Filter: filter, Limit: 3}
	v7Opts := SessionExportOptions{SchemaVersion: export.SessionSummarySchemaVersion, Filter: filter, Limit: 3}
	v8Opts := SessionExportOptions{SchemaVersion: export.SessionSummaryIDOrderSchemaVersion, Filter: filter, Limit: 3}

	// Capture pure uncached raw baseline before any usage cache exists.
	roColdCore, err := db.OpenReadOnly(ctx, path)
	roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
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
	roWarmCore, err := db.OpenReadOnly(ctx, path)
	roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
	require.NoError(t, err)
	defer func() { _ = roWarm.Close() }()

	// Confirm the usage cache is actually engaged for this read-only handle.
	tx, err := roWarm.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	dbID, err := roWarm.GetDatabaseID(ctx)
	require.NoError(t, err)
	pRows, pDigest, err := roWarm.SnapshotPricing(ctx, tx, dbID)
	require.NoError(t, err)
	uc := roWarm.openSessionExportUsageCache(ctx, tx, roWarm.pinSessionExportUsageCache(ctx, dbID), dbID, pRows, pDigest)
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
		require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
			ModelPattern:         "model-computed",
			InputPerMTok:         money.Money{Microdollars: 9_000_000},
			OutputPerMTok:        money.Money{Microdollars: 27_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 11_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 900_000},
		}}))

		roWarmCore, err := db.OpenReadOnly(ctx, path)
		roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()

		opts := SessionExportOptions{
			Filter: db.SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		// Remove the cache file to compute the authoritative uncached result.
		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		require.NoError(t, roWarm.Close())
		require.NoError(t, d.Close())
		cachePath := usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)
		require.NoError(t, os.Remove(cachePath))

		roColdCore, err := db.OpenReadOnly(ctx, path)
		roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
		require.NoError(t, err)
		defer func() { _ = roCold.Close() }()
		wantCold, err := roCold.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		assertSessionExportPagesEqual(t, wantCold, gotWarm, "pricing change must bypass stale Tier 1 rollups and match uncached export")
	})

	t.Run("dirty_session_and_claude_peer_invalidation", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)

		// Add a solo Claude session with NO cross-session peer before warming so
		// it is installed cleanly in Tier 1 (not excluded by usage_rollup_exceptions).
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID: "s-peer-clean", Project: "proj-peer", Machine: "local", Agent: "claude",
			StartedAt: coretest.Ptr("2026-05-01T17:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T17:05:00Z"),
			MessageCount: 2, UserMessageCount: 1,
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "s-peer-clean", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T17:00:05Z"},
			db.Message{
				SessionID: "s-peer-clean", Ordinal: 1, Role: "assistant",
				Timestamp: "2026-05-01T17:01:00Z", Model: "model-computed",
				ClaudeMessageID: "cm-solo", ClaudeRequestID: "cr-solo",
				TokenUsage: jsontext.Value(`{"input_tokens":500,"output_tokens":40}`),
			},
		)
		warmSessionExportUsageCache(t, d)

		// Close d and reopen without opening a cache generation so mutations
		// write only to sessions.db + usage_session_changes and leave the
		// on-disk usage-cache-v24 file untouched.
		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		require.NoError(t, d.Close())

		writer, err := db.Open(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = writer.Close() })

		// Introduce a late peer sharing (cm-solo, cr-solo) with higher output;
		// s-peer-clean itself is never modified, so only dirty Claude peer
		// propagation invalidates its clean Tier 1 rollup.
		coretest.InsertExportSession(t, writer, db.Session{
			ID: "s-peer-late", Project: "proj-peer", Machine: "local", Agent: "claude",
			StartedAt: coretest.Ptr("2026-05-01T17:01:30Z"), EndedAt: coretest.Ptr("2026-05-01T17:06:00Z"),
			MessageCount: 2, UserMessageCount: 1,
		})
		coretest.InsertMessages(t, writer,
			db.Message{SessionID: "s-peer-late", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T17:01:35Z"},
			db.Message{
				SessionID: "s-peer-late", Ordinal: 1, Role: "assistant",
				Timestamp: "2026-05-01T17:02:00Z", Model: "model-computed",
				ClaudeMessageID: "cm-solo", ClaudeRequestID: "cr-solo",
				TokenUsage: jsontext.Value(`{"input_tokens":500,"output_tokens":500,"server_tool_use":{"web_search_requests":2}}`),
			},
		)
		require.NoError(t, usagedb.New(writer).ReplaceSessionUsageEvents(ctx, "s-events", []db.UsageEvent{
			{
				SessionID: "s-events", Source: "provider_event", DedupKey: "ev-reported",
				OccurredAt: "2026-05-01T14:01:00Z", Model: "model-reported",
				InputTokens: 100, OutputTokens: 50,
				Cost: coretest.Ptr(money.Money{Microdollars: 88000}),
			},
		}))

		roWarmCore, err := db.OpenReadOnly(ctx, path)
		roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()

		opts := SessionExportOptions{
			Filter: db.SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		// Verify s-peer-clean actually absorbed the late peer's 500 output tokens.
		var cleanRow *SessionSummaryRow
		for i := range gotWarm[0].Rows {
			if gotWarm[0].Rows[i].ID == "s-peer-clean" {
				cleanRow = &gotWarm[0].Rows[i]
				break
			}
		}
		require.NotNil(t, cleanRow)
		assert.Equal(t, 500, cleanRow.ModelUsage.OutputTokens,
			"dirty Claude peer must invalidate unmodified Tier 1 peer session")

		require.NoError(t, roWarm.Close())
		require.NoError(t, writer.Close())
		require.NoError(t, os.Remove(usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)))

		roColdCore, err := db.OpenReadOnly(ctx, path)
		roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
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

		roWarmCore, err := db.OpenReadOnly(ctx, path)
		roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()

		opts := SessionExportOptions{
			Filter: db.SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)

		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		require.NoError(t, roWarm.Close())
		require.NoError(t, d.Close())
		require.NoError(t, os.Remove(usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)))

		roColdCore, err := db.OpenReadOnly(ctx, path)
		roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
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

		roCore, err := db.OpenReadOnly(ctx, path)
		ro := New(analyticsdb.New(usagedb.New(roCore)))
		require.NoError(t, err)
		defer func() { _ = ro.Close() }()

		opts := SessionExportOptions{
			Filter: db.SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		wantBefore, err := ro.ExportSessionSummaries(ctx, opts)
		require.NoError(t, err)

		// Pin a read snapshot BEFORE soft-deleting s-peer-child and rebuilding
		// the usage cache. s-peer-owner's own sync_marker and transcript_revision
		// never change, yet the rebuilt cache installs s-peer-owner cleanly in
		// Tier 1 with only its lower solo output tokens (40 instead of 140).
		// Only the revision gate in openSessionExportUsageCache prevents the
		// pinned export from reading that future cache state.
		tx, err := ro.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var pin int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&pin))

		require.NoError(t, d.SoftDeleteSession(ctx, "s-peer-child"))
		_, err = d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-05-01", To: "2026-05-01"})
		require.NoError(t, err)

		dbID, err := ro.GetDatabaseID(ctx)
		require.NoError(t, err)
		pRows, pDigest, err := ro.SnapshotPricing(ctx, tx, dbID)
		require.NoError(t, err)
		uc := ro.openSessionExportUsageCache(ctx, tx, ro.pinSessionExportUsageCache(ctx, dbID), dbID, pRows, pDigest)
		if uc != nil {
			uc.Close()
		}
		assert.Nil(t, uc, "future cache ahead of pinned snapshot must be rejected")

		gotPinned, err := ro.exportSessionSummariesTx(
			ctx, tx, opts, true, sessionExportActivitySource{},
		)
		require.NoError(t, err)
		assert.Equal(t, wantBefore, gotPinned,
			"export transaction pinned before a cache update must ignore future cache state")
	})

	t.Run("local_fact_install_advances_mutation_revision_for_pinned_snapshot", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		roCore, err := db.OpenReadOnly(ctx, path)
		ro := New(analyticsdb.New(usagedb.New(roCore)))
		require.NoError(t, err)
		defer func() { _ = ro.Close() }()

		opts := SessionExportOptions{
			Filter: db.SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		wantBefore, err := ro.ExportSessionSummaries(ctx, opts)
		require.NoError(t, err)

		// Pin a read snapshot BEFORE mutating s-peer-child so it no longer
		// shares (cm-cross, cr-cross) and refreshing the local usage cache.
		tx, err := ro.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var pinnedRev int64
		require.NoError(t, tx.QueryRowContext(ctx,
			`SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?`,
			db.ArchiveMetadataUsageChangeRevisionKey,
		).Scan(&pinnedRev))

		// Replace s-peer-child's message without the shared Claude snapshot ID,
		// then refresh the local usage cache. Local fact installation must
		// advance source_mutation_revision past pinnedRev even if an in-flight
		// rollup rebuild stamped s-peer-owner's rollup with pinnedRev.
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s-peer-child", []db.Message{
			{SessionID: "s-peer-child", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:01:05Z"},
			{
				SessionID: "s-peer-child", Ordinal: 1, Role: "assistant",
				Timestamp: "2026-05-01T11:02:00Z", Model: "model-computed",
				TokenUsage: jsontext.Value(`{"input_tokens":600,"output_tokens":140,"server_tool_use":{"web_search_requests":1}}`),
			},
		}))
		_, err = d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-05-01", To: "2026-05-01"})
		require.NoError(t, err)

		dbID, err := ro.GetDatabaseID(ctx)
		require.NoError(t, err)
		cachePath := usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)
		rawCache, err := sql.Open("sqlite3", cachePath)
		require.NoError(t, err)
		// Stamp zone and installs back to pinnedRev to simulate an in-flight
		// rebuild that captured pinnedRev while observing the newer peer facts.
		_, err = rawCache.ExecContext(ctx,
			`UPDATE usage_rollup_timezones SET change_revision = ?`, pinnedRev)
		require.NoError(t, err)
		_, err = rawCache.ExecContext(ctx,
			`UPDATE usage_rollup_installs SET source_change_revision = ?`, pinnedRev)
		require.NoError(t, err)
		var mutationRev int64
		require.NoError(t, rawCache.QueryRowContext(ctx,
			`SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key = ?`,
			usagedb.UsageCacheMetadataSourceMutation,
		).Scan(&mutationRev))
		require.Greater(t, mutationRev, pinnedRev,
			"local fact installation must advance source_mutation_revision")
		require.NoError(t, rawCache.Close())

		pRows, pDigest, err := ro.SnapshotPricing(ctx, tx, dbID)
		require.NoError(t, err)
		uc := ro.openSessionExportUsageCache(ctx, tx, ro.pinSessionExportUsageCache(ctx, dbID), dbID, pRows, pDigest)
		if uc != nil {
			uc.Close()
		}
		assert.Nil(t, uc, "source_mutation_revision ahead of pinned snapshot must reject cache")

		gotPinned, err := ro.exportSessionSummariesTx(
			ctx, tx, opts, true, sessionExportActivitySource{},
		)
		require.NoError(t, err)
		assert.Equal(t, wantBefore, gotPinned)
	})

	t.Run("stale_rollup_fact_install_revision_falls_back_to_archive", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)

		coretest.InsertExportSession(t, d.DB, db.Session{
			ID: "s-zero-only-stale", Project: "proj-stale", Machine: "local", Agent: "codex",
			StartedAt: coretest.Ptr("2026-05-01T18:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T18:05:00Z"),
			MessageCount: 2, UserMessageCount: 1,
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "s-zero-only-stale", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T18:00:05Z"},
			db.Message{
				SessionID: "s-zero-only-stale", Ordinal: 1, Role: "assistant",
				Timestamp: "2026-05-01T18:01:00Z", Model: "model-computed",
				TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
			},
		)
		warmSessionExportUsageCache(t, d)

		opts := SessionExportOptions{
			Filter: db.SessionFilter{Project: "proj-stale", IncludeChildren: true},
			Limit:  50,
		}
		roBaselineCore, err := db.OpenReadOnly(ctx, path)
		roBaseline := New(analyticsdb.New(usagedb.New(roBaselineCore)))
		require.NoError(t, err)
		want, err := roBaseline.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		require.NoError(t, roBaseline.Close())
		require.Len(t, want[0].Rows, 1)
		require.Empty(t, want[0].Rows[0].ModelUsage.Models)

		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		cachePath := usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)
		require.NoError(t, d.Close())

		// Simulate cached facts updating (zero-token message gains tokens and
		// install_revision advances) before usage_rollup_installs rebuilds, so
		// zero-token adjustment disappears while the old rollup remains at an
		// older fact_install_revision.
		rawCache, err := sql.Open("sqlite3", cachePath)
		require.NoError(t, err)
		_, err = rawCache.ExecContext(ctx, `
			UPDATE usage_facts SET input_tokens = 100
			WHERE cached_session_id = (
				SELECT id FROM usage_cached_sessions WHERE session_id = 's-zero-only-stale'
			)`)
		require.NoError(t, err)
		_, err = rawCache.ExecContext(ctx, `
			UPDATE usage_cached_sessions
			SET install_revision = install_revision + 1
			WHERE session_id = 's-zero-only-stale'`)
		require.NoError(t, err)
		require.NoError(t, rawCache.Close())

		roWarmCore, err := db.OpenReadOnly(ctx, path)
		roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
		require.NoError(t, err)
		defer func() { _ = roWarm.Close() }()
		got, err := roWarm.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		assertSessionExportPagesEqual(t, want, got,
			"rollup whose fact_install_revision lags usage_cached_sessions must fall back to archive")
	})

	t.Run("cache_read_failure_falls_back_to_archive", func(t *testing.T) {
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		// Broad time filter enables speculative bulk preload while excluding
		// s-zero-token (ended_at 12:05:00Z), so bulk preload reads the damaged
		// row and skips only that install.
		opts := SessionExportOptions{
			Filter: db.SessionFilter{ActiveSince: "2026-05-01T13:00:00Z", IncludeChildren: true},
			Limit:  50,
		}
		roBaselineCore, err := db.OpenReadOnly(ctx, path)
		roBaseline := New(analyticsdb.New(usagedb.New(roBaselineCore)))
		require.NoError(t, err)
		want, err := roBaseline.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		require.NoError(t, roBaseline.Close())

		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		cachePath := usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)
		require.NoError(t, d.Close())

		// Subcase A: corrupt pricing_inputs on an unrelated session outside the
		// export filter; bulk preload must skip only the damaged install.
		rawCache, err := sql.Open("sqlite3", cachePath)
		require.NoError(t, err)
		_, err = rawCache.ExecContext(ctx,
			`UPDATE usage_rollup_installs SET pricing_inputs = 'not-json' WHERE session_id = ?`,
			"s-zero-token",
		)
		require.NoError(t, err)
		require.NoError(t, rawCache.Close())

		roDamagedInstallCore, err := db.OpenReadOnly(ctx, path)
		roDamagedInstall := New(analyticsdb.New(usagedb.New(roDamagedInstallCore)))
		require.NoError(t, err)
		gotDamagedInstall, err := roDamagedInstall.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		assertSessionExportPagesEqual(t, want, gotDamagedInstall,
			"corrupt pricing_inputs on an unrelated session must not fail export")

		// Subcase B: fail a cache query after openSessionExportUsageCache
		// succeeded; attachSessionExportUsageWithCache must clear
		// txCache.usageCache and match the pinned archive transaction.
		tx, err := roDamagedInstall.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		pRows, pDigest, err := roDamagedInstall.SnapshotPricing(ctx, tx, dbID)
		require.NoError(t, err)
		uc := roDamagedInstall.openSessionExportUsageCache(ctx, tx, roDamagedInstall.pinSessionExportUsageCache(ctx, dbID), dbID, pRows, pDigest)
		require.NotNil(t, uc)
		require.NoError(t, uc.tx.Rollback())

		txCache := &sessionExportTxCache{
			identity:        projectdb.ExportArchiveIdentity{DatabaseID: dbID},
			pricingRows:     pRows,
			pricingDigest:   pDigest,
			pricingLoaded:   true,
			usageCache:      uc,
			usageCacheTried: true,
		}
		defer txCache.close()

		rows := make([]SessionSummaryRow, len(want[0].Rows))
		for i, r := range want[0].Rows {
			r.ModelUsage = nil
			rows[i] = r
		}
		gotPricing, err := roDamagedInstall.attachSessionExportUsageWithCache(ctx, tx, rows, txCache)
		require.NoError(t, err)
		assert.Nil(t, txCache.usageCache, "failed usage cache must be cleared after fallback")
		assert.Equal(t, want[0].Pricing, gotPricing)
		for i := range rows {
			assert.Equal(t, want[0].Rows[i].ModelUsage, rows[i].ModelUsage)
		}
		require.NoError(t, tx.Rollback())
		require.NoError(t, roDamagedInstall.Close())
	})

	t.Run("readonly_directory_does_not_fail_or_create_files", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory read-only permissions")
		}
		ctx := t.Context()
		d, path := seedRichUsageCacheExportArchive(t)
		warmSessionExportUsageCache(t, d)

		roBeforeCore, err := db.OpenReadOnly(ctx, path)
		roBefore := New(analyticsdb.New(usagedb.New(roBeforeCore)))
		require.NoError(t, err)
		opts := SessionExportOptions{
			Filter: db.SessionFilter{IncludeChildren: true},
			Limit:  50,
		}
		want, err := roBefore.ExportAllSessionSummaries(ctx, opts)
		require.NoError(t, err)
		dbID, err := d.GetDatabaseID(ctx)
		require.NoError(t, err)
		cachePath := usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID)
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

		roAfterCore, err := db.OpenReadOnly(ctx, path)
		roAfter := New(analyticsdb.New(usagedb.New(roAfterCore)))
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

func TestSessionExportZeroTokenRollupAdjustment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	core, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := usagedb.New(core)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "zero-token-export-db"))
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "model-multi",
			InputPerMTok:         money.Money{Microdollars: 1_000_000},
			OutputPerMTok:        money.Money{Microdollars: 2_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 1_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 100_000},
		},
		{
			ModelPattern:         "model-zero-only",
			InputPerMTok:         money.Money{Microdollars: 1_000_000},
			OutputPerMTok:        money.Money{Microdollars: 2_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 1_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 100_000},
		},
		{
			ModelPattern:         "model-dedup",
			InputPerMTok:         money.Money{Microdollars: 1_000_000},
			OutputPerMTok:        money.Money{Microdollars: 2_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 1_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 100_000},
		},
	}))

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-multiday-zero", Project: "proj", Machine: "local", Agent: "codex",
		StartedAt: coretest.Ptr("2026-08-14T10:00:00Z"), EndedAt: coretest.Ptr("2026-08-17T12:00:00Z"),
		MessageCount: 7, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-multiday-zero", Ordinal: 0, Role: "user", Timestamp: "2026-08-14T10:00:00Z"},
		// Day 1 has 1 real request; subtracting zero-token counts from Day 2 must never drop Day 1's tokens.
		db.Message{
			SessionID: "s-multiday-zero", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-14T10:01:00Z", Model: "model-multi",
			TokenUsage: jsontext.Value(`{"input_tokens":25000,"output_tokens":100}`),
		},
		db.Message{
			SessionID: "s-multiday-zero", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-08-17T10:00:00Z", Model: "model-multi",
			TokenUsage: jsontext.Value(`{"input_tokens":10000,"output_tokens":50}`),
		},
		db.Message{
			SessionID: "s-multiday-zero", Ordinal: 3, Role: "assistant",
			Timestamp: "2026-08-17T10:01:00Z", Model: "model-multi",
			TokenUsage: jsontext.Value(`{"input_tokens":10000,"output_tokens":50}`),
		},
		db.Message{
			SessionID: "s-multiday-zero", Ordinal: 4, Role: "assistant",
			Timestamp: "2026-08-17T10:02:00Z", Model: "model-multi",
			TokenUsage: jsontext.Value(`{"input_tokens":10000,"output_tokens":50}`),
		},
		db.Message{
			SessionID: "s-multiday-zero", Ordinal: 5, Role: "assistant",
			Timestamp: "2026-08-17T10:03:00Z", Model: "model-multi",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
		db.Message{
			SessionID: "s-multiday-zero", Ordinal: 6, Role: "assistant",
			Timestamp: "2026-08-17T10:04:00Z", Model: "model-multi",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
	)

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-zero-only", Project: "proj", Machine: "local", Agent: "codex",
		StartedAt: coretest.Ptr("2026-08-16T10:00:00Z"), EndedAt: coretest.Ptr("2026-08-16T10:05:00Z"),
		MessageCount: 3, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-zero-only", Ordinal: 0, Role: "user", Timestamp: "2026-08-16T10:00:00Z"},
		db.Message{
			SessionID: "s-zero-only", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-16T10:01:00Z", Model: "model-zero-only",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
		db.Message{
			SessionID: "s-zero-only", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-08-16T10:02:00Z", Model: "model-zero-only",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
	)

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-zero-dedup", Project: "proj", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-08-15T10:00:00Z"), EndedAt: coretest.Ptr("2026-08-15T10:05:00Z"),
		MessageCount: 3, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-zero-dedup", Ordinal: 0, Role: "user", Timestamp: "2026-08-15T10:00:00Z"},
		db.Message{
			SessionID: "s-zero-dedup", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-15T10:01:00Z", Model: "model-dedup",
			TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":20}`),
		},
		db.Message{
			SessionID: "s-zero-dedup", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-08-15T10:02:00Z", Model: "model-dedup",
			ClaudeMessageID: "zero-msg", ClaudeRequestID: "zero-req",
			TokenUsage: jsontext.Value(`{"input_tokens":0,"output_tokens":0}`),
		},
	)

	opts := SessionExportOptions{
		Filter: db.SessionFilter{IncludeChildren: true},
		Limit:  50,
	}

	roColdCore, err := db.OpenReadOnly(ctx, path)
	roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
	require.NoError(t, err)
	wantAll, err := roCold.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	wantPage, err := roCold.ExportSessionSummaries(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, roCold.Close())

	warmSessionExportUsageCache(t, d)

	roWarmCore, err := db.OpenReadOnly(ctx, path)
	roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
	require.NoError(t, err)
	defer func() { _ = roWarm.Close() }()

	gotAll, err := roWarm.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	gotPage, err := roWarm.ExportSessionSummaries(ctx, opts)
	require.NoError(t, err)

	assertSessionExportPagesEqual(t, wantAll, gotAll, "bulk warm export with zero-token facts must match uncached")
	assertSessionExportPagesEqual(t, []SessionExportResult{wantPage}, []SessionExportResult{gotPage}, "chunked warm export with zero-token facts must match uncached")

	byID := make(map[string]SessionSummaryRow, len(gotAll[0].Rows))
	for _, r := range gotAll[0].Rows {
		byID[r.ID] = r
	}
	require.Contains(t, byID, "s-multiday-zero")
	assert.Equal(t, 55000, byID["s-multiday-zero"].ModelUsage.InputTokens)
	assert.Equal(t, 250, byID["s-multiday-zero"].ModelUsage.OutputTokens)
	require.Contains(t, byID, "s-zero-only")
	assert.Empty(t, byID["s-zero-only"].ModelUsage.Models)
	require.Contains(t, byID, "s-zero-dedup")
	assert.Equal(t, 1000, byID["s-zero-dedup"].ModelUsage.InputTokens)
	assert.Equal(t, 20, byID["s-zero-dedup"].ModelUsage.OutputTokens)

	require.Contains(t, gotAll[0].Pricing.Models, "model-multi")
	require.Len(t, gotAll[0].Pricing.Models["model-multi"].Resolutions, 1)
	assert.Equal(t, 4, gotAll[0].Pricing.Models["model-multi"].Resolutions[0].Application.BaseRequestCount)
	assert.NotContains(t, gotAll[0].Pricing.Models, "model-zero-only")
	require.Contains(t, gotAll[0].Pricing.Models, "model-dedup")
	require.Len(t, gotAll[0].Pricing.Models["model-dedup"].Resolutions, 1)
	assert.Equal(t, 1, gotAll[0].Pricing.Models["model-dedup"].Resolutions[0].Application.BaseRequestCount)
}

func TestSessionExportRecordedCostOnUnpricedModel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	core, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := usagedb.New(core)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "recorded-cost-export-db"))

	recordedJSON := func(inTok, outTok, costMicro int) jsontext.Value {
		return jsontext.Value(fmt.Sprintf(
			`{"input_tokens":%d,"output_tokens":%d,%q:%d}`,
			inTok, outTok, usagefacts.RecordedCostKey, costMicro,
		))
	}

	// Solo session with recorded cost on an unpriced model.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-rec-solo", Project: "proj", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T10:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-rec-solo", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T10:00:05Z"},
		db.Message{
			SessionID: "s-rec-solo", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T10:01:00Z", Model: "model-unpriced-rec",
			TokenUsage: recordedJSON(200, 80, 54321),
		},
	)

	// Cross-session Claude snapshot pair where the peer carries the higher-output
	// surviving snapshot and its harness-recorded cost.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-rec-owner", Project: "proj", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T11:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T11:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-rec-peer", Project: "proj", Machine: "local", Agent: "claude",
		StartedAt: coretest.Ptr("2026-05-01T11:01:00Z"), EndedAt: coretest.Ptr("2026-05-01T11:06:00Z"),
		MessageCount: 2, UserMessageCount: 1,
		ParentSessionID: coretest.Ptr("s-rec-owner"), RelationshipType: "subagent",
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-rec-owner", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:00:05Z"},
		db.Message{
			SessionID: "s-rec-owner", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T11:01:00Z", Model: "model-unpriced-rec",
			ClaudeMessageID: "cm-rec", ClaudeRequestID: "cr-rec",
			TokenUsage: recordedJSON(300, 20, 11111),
		},
		db.Message{SessionID: "s-rec-peer", Ordinal: 0, Role: "user", Timestamp: "2026-05-01T11:01:05Z"},
		db.Message{
			SessionID: "s-rec-peer", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T11:02:00Z", Model: "model-unpriced-rec",
			ClaudeMessageID: "cm-rec", ClaudeRequestID: "cr-rec",
			TokenUsage: recordedJSON(300, 150, 98765),
		},
	)

	opts := SessionExportOptions{
		Filter: db.SessionFilter{IncludeChildren: true},
		Limit:  50,
	}
	assertRecorded := func(t *testing.T, label string, pages []SessionExportResult) {
		t.Helper()
		require.Len(t, pages, 1)
		byID := make(map[string]SessionSummaryRow, len(pages[0].Rows))
		for _, r := range pages[0].Rows {
			byID[r.ID] = r
		}
		solo := byID["s-rec-solo"]
		require.NotNil(t, solo.ModelUsage, label)
		assert.True(t, solo.ModelUsage.HasCost, label)
		assert.Equal(t, int64(54321), solo.ModelUsage.Cost.Microdollars, label)
		assert.Equal(t, export.CostSourceReported, solo.ModelUsage.ByModel["model-unpriced-rec"].CostSource, label)

		owner := byID["s-rec-owner"]
		require.NotNil(t, owner.ModelUsage, label)
		assert.True(t, owner.ModelUsage.HasCost, label)
		assert.Equal(t, int64(98765), owner.ModelUsage.Cost.Microdollars, label)
		assert.Equal(t, export.CostSourceReported, owner.ModelUsage.ByModel["model-unpriced-rec"].CostSource, label)
	}

	roColdCore, err := db.OpenReadOnly(ctx, path)
	roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
	require.NoError(t, err)
	wantCold, err := roCold.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, roCold.Close())
	assertRecorded(t, "cold", wantCold)

	warmSessionExportUsageCache(t, d)

	roWarmCore, err := db.OpenReadOnly(ctx, path)
	roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
	require.NoError(t, err)
	gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, roWarm.Close())
	assertRecorded(t, "warm", gotWarm)
	assertSessionExportPagesEqual(t, wantCold, gotWarm, "warm cache must match cold recorded message cost")
}

func TestSessionExportWarmCacheParityAcrossPricingEras(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	core, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := usagedb.New(core)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "rate-window-export-db"))
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "kimi-k2.6",
			InputPerMTok:         money.Money{Microdollars: 1_000_000},
			OutputPerMTok:        money.Money{Microdollars: 2_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 1_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 100_000},
		},
		{
			ModelPattern:         "kimi-k3",
			InputPerMTok:         money.Money{Microdollars: 4_000_000},
			OutputPerMTok:        money.Money{Microdollars: 8_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 4_000_000},
			CacheReadPerMTok:     money.Money{Microdollars: 400_000},
		},
	}))

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-old-era", Project: "proj", Machine: "local", Agent: "kimi",
		StartedAt: coretest.Ptr("2025-01-10T10:00:00Z"), EndedAt: coretest.Ptr("2025-01-10T10:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-old-era", Ordinal: 0, Role: "user", Timestamp: "2025-01-10T10:00:00Z"},
		db.Message{
			SessionID: "s-old-era", Ordinal: 1, Role: "assistant",
			Timestamp: "2025-01-10T10:01:00Z", Model: "kimi-for-coding",
			TokenUsage: jsontext.Value(`{"input_tokens":1000000,"output_tokens":0}`),
		},
	)

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s-new-era", Project: "proj", Machine: "local", Agent: "kimi",
		StartedAt: coretest.Ptr("2026-09-10T10:00:00Z"), EndedAt: coretest.Ptr("2026-09-10T10:05:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s-new-era", Ordinal: 0, Role: "user", Timestamp: "2026-09-10T10:00:00Z"},
		db.Message{
			SessionID: "s-new-era", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-09-10T10:01:00Z", Model: "kimi-for-coding",
			TokenUsage: jsontext.Value(`{"input_tokens":1000000,"output_tokens":0}`),
		},
	)

	opts := SessionExportOptions{
		Filter: db.SessionFilter{IncludeChildren: true},
		Limit:  50,
	}
	roColdCore, err := db.OpenReadOnly(ctx, path)
	roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
	require.NoError(t, err)
	wantCold, err := roCold.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, roCold.Close())

	warmSessionExportUsageCache(t, d)

	roWarmCore, err := db.OpenReadOnly(ctx, path)
	roWarm := New(analyticsdb.New(usagedb.New(roWarmCore)))
	require.NoError(t, err)
	defer func() { _ = roWarm.Close() }()
	gotWarm, err := roWarm.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)

	assertSessionExportPagesEqual(t, wantCold, gotWarm, "warm export spanning >1 year must match uncached era pricing")
	require.Len(t, gotWarm, 1)
	require.Len(t, gotWarm[0].Rows, 2)
	assert.Equal(t, "s-new-era", gotWarm[0].Rows[0].ID)
	assert.Equal(t, "s-old-era", gotWarm[0].Rows[1].ID)
	assert.Positive(t, gotWarm[0].Rows[0].ModelUsage.Cost.Microdollars)
	assert.Positive(t, gotWarm[0].Rows[1].ModelUsage.Cost.Microdollars)
	assert.NotEqual(t,
		gotWarm[0].Rows[0].ModelUsage.Cost.Microdollars,
		gotWarm[0].Rows[1].ModelUsage.Cost.Microdollars,
		"pre-cutoff and post-cutoff Kimi sessions must resolve distinct era rates",
	)
	require.Contains(t, gotWarm[0].Pricing.Models, "kimi-for-coding")
	resolutions := gotWarm[0].Pricing.Models["kimi-for-coding"].Resolutions
	require.Len(t, resolutions, 2)
	pricedModels := []string{resolutions[0].PricedModel, resolutions[1].PricedModel}
	assert.ElementsMatch(t, []string{"moonshot/kimi-k2.6", "kimi-k3"}, pricedModels)
}

func TestSessionExportWorktreeIndexMatching(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.TestSessionExportDB(t)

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
		{
			Project: "winrepo", Machine: "winbox",
			RootPath: "C:/Work/Repo/WT/Feature", WorktreeName: "Feature-Main", WorktreeRootPath: "C:/Work/Repo/WT/Feature",
			GitRemote: "https://github.com/acme/winrepo.git", ObservedAt: now,
		},
	} {
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	}

	idx, err := listSessionExportWorktreeIndex(ctx, d.Reader(), []string{"repo"})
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

	// Outside repo matches nothing.
	_, ok = sessionExportWorktreeForRow(SessionSummaryRow{Cwd: "/work/repo-other"}, byRoot)
	assert.False(t, ok)

	// Windows folds drive-letter and directory case while preserving stored
	// worktree metadata; POSIX platforms remain case-sensitive.
	winIdx, err := listSessionExportWorktreeIndexForGOOS(ctx, d.Reader(), []string{"winrepo"}, "windows")
	require.NoError(t, err)
	winByRoot := winIdx["winrepo\x00winbox"]
	wt, ok = sessionExportWorktreeForRowForGOOS(
		SessionSummaryRow{Cwd: "c:/work/repo/wt/feature/internal/db"}, winByRoot, "windows",
	)
	require.True(t, ok)
	require.NotNil(t, wt.Name)
	require.NotNil(t, wt.RootPath)
	assert.Equal(t, "Feature-Main", *wt.Name)
	assert.Equal(t, "C:/Work/Repo/WT/Feature", *wt.RootPath)

	linuxIdx, err := listSessionExportWorktreeIndexForGOOS(ctx, d.Reader(), []string{"winrepo"}, "linux")
	require.NoError(t, err)
	_, ok = sessionExportWorktreeForRowForGOOS(
		SessionSummaryRow{Cwd: "c:/work/repo/wt/feature/internal/db"}, linuxIdx["winrepo\x00winbox"], "linux",
	)
	assert.False(t, ok)
}

// A live daemon commits archive writes and then advances usage-cache-v24 while
// an export opens. Pinning the cache before the archive snapshot keeps the
// cache at or behind the archive, so the export still uses it wherever the
// writes land.
func TestSessionExportUsageCacheSurvivesWritesDuringOpen(t *testing.T) {
	for _, tc := range []struct {
		name string
		// archiveFirst reads the archive before the writes land, the window
		// in which an export that opened the cache after its archive
		// snapshot saw the cache ahead and fell back to raw messages.
		archiveFirst bool
	}{
		{name: "writes before archive snapshot"},
		{name: "writes after archive snapshot", archiveFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d, path := seedRichUsageCacheExportArchive(t)
			warmSessionExportUsageCache(t, d)

			roCore, err := db.OpenReadOnly(ctx, path)
			ro := New(analyticsdb.New(usagedb.New(roCore)))
			require.NoError(t, err)
			defer func() { _ = ro.Close() }()
			dbID, err := ro.GetDatabaseID(ctx)
			require.NoError(t, err)

			tx, pin, err := ro.beginSessionExportSnapshot(ctx, true)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NotNil(t, pin, "a warmed cache must be pinned")
			var pRows []export.EffectivePricingRow
			var pDigest string
			if tc.archiveFirst {
				pRows, pDigest, err = ro.SnapshotPricing(ctx, tx, dbID)
				require.NoError(t, err)
			}

			require.NoError(t, d.SoftDeleteSession(ctx, "s-peer-child"))
			_, err = d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-05-01", To: "2026-05-01"})
			require.NoError(t, err)
			rawCache, err := sql.Open("sqlite3", usagedb.UsageCacheGenerationPath(path, usagedb.UsageCacheFormatVersion, dbID))
			require.NoError(t, err)
			var cacheMutationRev int64
			require.NoError(t, rawCache.QueryRowContext(ctx,
				`SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key = ?`,
				usagedb.UsageCacheMetadataSourceMutation,
			).Scan(&cacheMutationRev))
			require.NoError(t, rawCache.Close())
			require.Greater(t, cacheMutationRev, pin.mutationRevision,
				"the cache must have advanced past the pin while the export opened")

			if !tc.archiveFirst {
				pRows, pDigest, err = ro.SnapshotPricing(ctx, tx, dbID)
				require.NoError(t, err)
			}
			uc := ro.openSessionExportUsageCache(ctx, tx, pin, dbID, pRows, pDigest)
			require.NotNil(t, uc, "a cache pinned before the archive snapshot must stay usable")

			opts := SessionExportOptions{Filter: db.SessionFilter{IncludeChildren: true}, Limit: 50}
			cached := &sessionExportTxCache{usageCache: uc, usageCacheTried: true}
			defer cached.close()
			got, err := ro.exportSessionSummariesTx(ctx, tx, opts, true, sessionExportActivitySource{cache: cached})
			require.NoError(t, err)
			want, err := ro.exportSessionSummariesTx(ctx, tx, opts, true,
				sessionExportActivitySource{cache: &sessionExportTxCache{usageCacheTried: true}})
			require.NoError(t, err)
			assert.Equal(t, want, got, "cache-backed usage must match the raw archive snapshot")
			assert.Equal(t, tc.archiveFirst, slices.Contains(sessionExportIDs(got.Rows), "s-peer-child"),
				"the export must reflect the archive snapshot, not the cache refresh")
		})
	}
}

// A window matching a small share of the cached sessions cancels the
// whole-zone preload and reads the same pinned cache in chunks.
func TestSessionExportSmallWindowCancelsWholeZoneLoad(t *testing.T) {
	ctx := t.Context()
	d, path := seedRichUsageCacheExportArchive(t)
	opts := SessionExportOptions{
		Filter: db.SessionFilter{ActiveSince: "2026-05-01T13:00:00Z", IncludeChildren: true},
		Limit:  50,
	}
	roColdCore, err := db.OpenReadOnly(ctx, path)
	roCold := New(analyticsdb.New(usagedb.New(roColdCore)))
	require.NoError(t, err)
	want, err := roCold.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, roCold.Close())
	require.NotEmpty(t, want[0].Rows)

	warmSessionExportUsageCache(t, d)
	saved := sessionExportChunkedUsageCost
	sessionExportChunkedUsageCost = 0
	t.Cleanup(func() { sessionExportChunkedUsageCost = saved })

	roCore, err := db.OpenReadOnly(ctx, path)
	ro := New(analyticsdb.New(usagedb.New(roCore)))
	require.NoError(t, err)
	defer func() { _ = ro.Close() }()
	got, err := ro.ExportAllSessionSummaries(ctx, opts)
	require.NoError(t, err)
	assertSessionExportPagesEqual(t, want, got,
		"cancelling the whole-zone preload must not change exported usage")
}
