//go:build fts5

package usagedb

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkUsageCacheInstallSpoolSessions measures installing a single updated
// session from a fact spool into an analyzed usage cache that already holds
// 20,000 cached sessions. It includes both small and large usage-event
// fingerprints so planner choices that scan usage_cached_sessions or
// overflow-heavy temp tables show up directly in ns/op.
func BenchmarkUsageCacheInstallSpoolSessions(b *testing.B) {
	for _, tc := range []struct {
		name             string
		fingerprintBytes int
	}{
		{name: "empty_fingerprint", fingerprintBytes: 0},
		{name: "large_fingerprint_256kb", fingerprintBytes: 256 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkUsageCacheInstallSpoolSessions(b, tc.fingerprintBytes)
		})
	}
}

func benchmarkUsageCacheInstallSpoolSessions(b *testing.B, fingerprintBytes int) {
	b.Helper()
	ctx := b.Context()
	cache, err := initializeUsageCache(ctx, filepath.Join(b.TempDir(), "usage.db"), "benchmark", true)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, cache.closeHandles()) })

	conn, err := cache.DB.Conn(ctx)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, conn.Close()) })

	_, err = conn.ExecContext(ctx, `
		WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 19999)
		INSERT INTO usage_cached_sessions(
			session_id, source_sync_marker, source_transcript_rev,
			usage_event_fingerprint, install_revision, source_usage_generation
		)
		SELECT printf('session-%05d', i), 'm1', 't1', '', i + 1, 'g1' FROM n`)
	require.NoError(b, err)
	_, err = conn.ExecContext(ctx, `
		WITH RECURSIVE f(k) AS (VALUES(0) UNION ALL SELECT k + 1 FROM f WHERE k < 3)
		INSERT INTO usage_facts(
			cached_session_id, fact_index, source, message_ordinal, timestamp_ms,
			timestamp_ns, raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
			reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
			cache_read_tokens, web_search_requests, reported_cost_microdollars,
			cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
			source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
		)
		SELECT cs.id, f.k, 'message', f.k, 1770000000000 + f.k * 1000,
			0, '2026-08-10T12:00:00Z', 0, 'model-a', 100, 20,
			0, '', 0, 0,
			0, 0, NULL,
			'', '', 0, '', '',
			'', '', 1, 0, 20
		FROM usage_cached_sessions cs CROSS JOIN f`)
	require.NoError(b, err)
	_, err = conn.ExecContext(ctx, `ANALYZE`)
	require.NoError(b, err)

	spool, err := newUsageFactSpool(ctx)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, spool.Close()) })

	const targetSession = "session-00042"
	_, err = spool.db.ExecContext(ctx, `
		INSERT INTO sessions(session_id, install_revision, message_count, activity_count, event_count)
		VALUES (?, 43, 0, 0, 16)`, targetSession)
	require.NoError(b, err)
	_, err = spool.db.ExecContext(ctx, `
		WITH RECURSIVE f(k) AS (VALUES(0) UNION ALL SELECT k + 1 FROM f WHERE k < 15)
		INSERT INTO facts(
			session_id, fact_index, source, message_ordinal, timestamp_ms,
			timestamp_ns, raw_timestamp, uses_session_start, model, input_tokens, output_tokens,
			reasoning_tokens, provider_id, cache_creation_tokens, cache_creation_1h_tokens,
			cache_read_tokens, web_search_requests, reported_cost_microdollars,
			cost_source, cost_status, request_scoped, claude_message_id, claude_request_id,
			source_uuid, usage_dedup_key, token_eligible, activity_eligible, ranking_output_tokens
		)
		SELECT ?, ? + f.k, 'event', NULL, 1770000000000 + f.k * 1000,
			0, '2026-08-10T12:00:00Z', 0, 'model-a', 100 + f.k, 20,
			0, '', 0, 0,
			0, 0, NULL,
			'', '', 0, '', '',
			'', printf('ev-%d', f.k), 1, 0, 20
		FROM f`, targetSession, usageEventFactBase)
	require.NoError(b, err)

	_, err = conn.ExecContext(ctx, `ATTACH DATABASE ? AS usage_fill_spool`, spool.path)
	require.NoError(b, err)
	b.Cleanup(func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE usage_fill_spool`)
	})

	fingerprint := ""
	if fingerprintBytes > 0 {
		fingerprint = strings.Repeat("a", fingerprintBytes)
	}
	versions := []usageSourceVersion{{
		SessionID:             targetSession,
		SyncMarker:            "m2",
		TranscriptRevision:    "t2",
		UsageGeneration:       "g2",
		UsageEventFingerprint: fingerprint,
	}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		versions[0].SyncMarker = fmt.Sprintf("m-%d", i)
		_, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`)
		require.NoError(b, err)
		got, err := installSpoolSessions(ctx, conn, versions)
		require.NoError(b, err)
		require.Contains(b, got, targetSession)
		_, err = conn.ExecContext(ctx, `COMMIT`)
		require.NoError(b, err)
	}
}
