//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPushWidensSessionTokenCounters(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_token_counters_test"
	// An empty database: this test rewinds the schema to a legacy shape.
	pgURL := testPGURL(t)
	_, store := prepareUsageSchema(t, schema)
	local := testDB(t)
	push := func() storage.PushResult {
		t.Helper()
		syncer, err := New(t.Context(), pgURL, schema, local, "laptop", true, storage.PusherOptions{})
		require.NoError(t, err)
		defer func() { require.NoError(t, syncer.Close()) }()
		result, err := syncer.Push(t.Context(), false, nil)
		require.NoError(t, err)
		return result
	}
	seed := func(id string, tokens int) {
		t.Helper()
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "app", Machine: "laptop", Agent: "codex",
			TotalOutputTokens: tokens, HasTotalOutputTokens: true, PeakContextTokens: tokens, HasPeakContextTokens: true,
		}))
		require.NoError(t, local.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{{
			SessionID: id, Source: "session", Model: "gpt-5", OccurredAt: "2026-08-12T13:00:00Z", DedupKey: "total",
			InputTokens: tokens, OutputTokens: tokens, CacheReadInputTokens: tokens, CacheCreationInputTokens: tokens, ReasoningTokens: tokens,
		}}))
	}
	seed("before", 12)
	push()
	_, err := store.DB().ExecContext(t.Context(), `
		ALTER TABLE usage_events ALTER COLUMN input_tokens TYPE INT, ALTER COLUMN output_tokens TYPE INT,
			ALTER COLUMN cache_creation_input_tokens TYPE INT, ALTER COLUMN cache_read_input_tokens TYPE INT,
			ALTER COLUMN reasoning_tokens TYPE INT;
		ALTER TABLE sessions ALTER COLUMN total_output_tokens TYPE INT, ALTER COLUMN peak_context_tokens TYPE INT`)
	require.NoError(t, err)
	require.False(t, tokenColumnsWidePG(t.Context(), store.DB(), wideTokenTablesPG...))

	seed("after", 5_000_000_000)
	assert.Zero(t, push().Errors)

	assert.True(t, tokenColumnsWidePG(t.Context(), store.DB(), wideTokenTablesPG...))
	for id, want := range map[string]int64{"before": 12, "after": 5_000_000_000} {
		var got [7]int64
		require.NoError(t, store.DB().QueryRowContext(t.Context(), `
			SELECT s.total_output_tokens, s.peak_context_tokens, e.input_tokens, e.output_tokens,
				e.cache_creation_input_tokens, e.cache_read_input_tokens, e.reasoning_tokens
			FROM sessions s JOIN usage_events e ON e.session_id = s.id WHERE s.id = $1`, id).
			Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6]))
		assert.Equal(t, [7]int64{want, want, want, want, want, want, want}, got, id)
	}
	remote, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	filter := usagedb.UsageFilter{From: "2026-08-12", To: "2026-08-12", Timezone: "UTC", Breakdowns: true}
	localDay, err := local.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	remoteDay, err := remote.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 5_000_000_012, remoteDay.Totals.CacheReadTokens)
	assert.Equal(t, localDay.Totals, remoteDay.Totals)
	assert.Equal(t, localDay.Daily, remoteDay.Daily)
}
