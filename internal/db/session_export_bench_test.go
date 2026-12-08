package db

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

type sessionExportBenchFixture struct {
	db          *DB
	path        string
	activeSince string
	activeCount int
}

// buildSessionExportBenchFixture creates a synthetic archive with 8,000
// sessions (4,000 active in the last 30 days, including child sessions and
// cross-session Claude snapshot peers), ~48,000 assistant usage messages with
// multi-KB message bodies, usage events, project identity snapshots, and
// worktree observations.
func buildSessionExportBenchFixture(b *testing.B, warmCache bool) sessionExportBenchFixture {
	b.Helper()
	ctx := b.Context()
	d := testDB(b)
	require.NoError(b, d.UpsertModelPricing([]ModelPricing{
		{
			ModelPattern:         "claude-sonnet-4-5",
			InputPerMTok:         money.MustParseDollars("3"),
			OutputPerMTok:        money.MustParseDollars("15"),
			CacheCreationPerMTok: money.MustParseDollars("3.75"),
			CacheReadPerMTok:     money.MustParseDollars("0.3"),
		},
		{
			ModelPattern:         "gpt-5-codex",
			InputPerMTok:         money.MustParseDollars("2"),
			OutputPerMTok:        money.MustParseDollars("8"),
			CacheCreationPerMTok: money.MustParseDollars("0.5"),
			CacheReadPerMTok:     money.MustParseDollars("0.2"),
		},
	}))

	// 8,000 sessions: 0..3999 older than 30 days, 4000..7999 within last 30 days.
	// Every 5th session is a subagent child of the preceding root session.
	// Every session has 12 messages (6 user + 6 assistant with usage JSON and
	// 1.5 KiB content bodies so non-covering table lookups pay realistic I/O).
	body := strings.Repeat("synthetic transcript payload ", 55)
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 7999)
		INSERT INTO sessions(
			id, project, machine, agent, cwd, start_cwd, git_branch,
			started_at, ended_at, created_at,
			message_count, user_message_count,
			parent_session_id, relationship_type,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens
		)
		SELECT
			printf('exp-%05d', i),
			printf('proj-%02d', i % 20),
			'local',
			CASE WHEN i % 4 = 0 THEN 'codex' ELSE 'claude' END,
			printf('/work/proj-%02d/wt-%d/sub', i % 20, i % 3),
			printf('/work/proj-%02d/wt-%d/sub', i % 20, i % 3),
			printf('branch-%d', i % 5),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-04-01T00:00:00Z', printf('+%d minutes', i * 11)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-04-01T00:10:00Z', printf('+%d minutes', i * 11)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-04-01T00:00:00Z', printf('+%d minutes', i * 11)),
			12, 6,
			CASE WHEN i % 5 = 4 THEN printf('exp-%05d', i - 1) ELSE NULL END,
			CASE WHEN i % 5 = 4 THEN 'subagent' ELSE '' END,
			600, 12000, 1, 1
		FROM n`,
		fmt.Sprintf(`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 11)
		INSERT INTO messages(
			session_id, ordinal, role, content, timestamp, content_length,
			is_system, model, token_usage, claude_message_id, claude_request_id
		)
		SELECT
			s.id, n.i,
			CASE WHEN n.i %% 2 = 0 THEN 'user' ELSE 'assistant' END,
			'%s',
			strftime('%%Y-%%m-%%dT%%H:%%M:%%SZ', s.started_at, printf('+%%d seconds', n.i * 30)),
			%d,
			0,
			CASE WHEN n.i %% 2 = 1 THEN
				CASE WHEN s.agent = 'claude' THEN 'claude-sonnet-4-5' ELSE 'gpt-5-codex' END
			ELSE '' END,
			CASE WHEN n.i %% 2 = 1 THEN
				printf('{"input_tokens":%%d,"output_tokens":%%d,"cache_creation_input_tokens":50,"cache_read_input_tokens":2000}',
					100 + n.i * 10, 40 + n.i * 5)
			ELSE '' END,
			CASE WHEN n.i %% 2 = 1 AND s.agent = 'claude' THEN
				CASE WHEN n.i = 1 AND CAST(substr(s.id, 5) AS INTEGER) %% 50 = 1
					THEN printf('cmsg-%%05d-1', CAST(substr(s.id, 5) AS INTEGER) - 1)
					ELSE printf('cmsg-%%s-%%d', s.id, n.i)
				END
			ELSE '' END,
			CASE WHEN n.i %% 2 = 1 AND s.agent = 'claude' THEN
				printf('creq-%%d', n.i)
			ELSE '' END
		FROM sessions s CROSS JOIN n`, body, len(body)),
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 59)
		INSERT OR REPLACE INTO project_identity_observations(
			source_archive_id, source_archive_salt, project, machine, root_path,
			git_remote, git_remote_name, repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch, remote_resolution,
			remote_candidate_count, observed_at, normalized_remote, key_source, key
		)
		SELECT
			'', '',
			printf('proj-%02d', i / 3),
			'local',
			printf('/work/proj-%02d/wt-%d', i / 3, i % 3),
			printf('https://github.com/example/proj-%02d.git', i / 3),
			'origin',
			printf('/work/proj-%02d', i / 3),
			printf('wt-%d', i % 3),
			printf('/work/proj-%02d/wt-%d', i / 3, i % 3),
			'linked', 'branch', 'main', 'resolved', 1,
			'2026-05-01T00:00:00Z',
			printf('github.com/example/proj-%02d', i / 3),
			'remote',
			printf('git:github.com/example/proj-%02d', i / 3)
		FROM n`,
		`INSERT OR REPLACE INTO session_project_identity_snapshots(
			session_id, project, machine, root_path, git_remote, git_remote_name,
			repository_path, worktree_name, worktree_root_path, worktree_relationship,
			checkout_state, git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		)
		SELECT
			s.id, s.project, s.machine,
			printf('/work/%s/wt-%d', s.project, CAST(substr(s.id, 5) AS INTEGER) % 3),
			printf('https://github.com/example/%s.git', s.project),
			'origin',
			printf('/work/%s', s.project),
			printf('wt-%d', CAST(substr(s.id, 5) AS INTEGER) % 3),
			printf('/work/%s/wt-%d', s.project, CAST(substr(s.id, 5) AS INTEGER) % 3),
			'linked', 'branch', s.git_branch, 'resolved', 1,
			'2026-05-01T00:00:00Z',
			printf('github.com/example/%s', s.project),
			'remote',
			printf('git:github.com/example/%s', s.project)
		FROM sessions s`,
		`ANALYZE`,
	} {
		_, err := d.getWriter().Exec(ctx, stmt)
		require.NoError(b, err)
	}

	// Add a few usage_events rows so event-backed sessions are also exercised.
	require.NoError(b, d.ReplaceSessionUsageEvents(ctx, "exp-07990", []UsageEvent{{
		Source: "request", Model: "gpt-5-codex",
		InputTokens: 500, OutputTokens: 200,
		OccurredAt: "2026-06-01T00:00:00Z", DedupKey: "ev-1",
	}}))

	// Session 4000 started_at = 2026-04-01T00:00:00Z + 4000*11m = 2026-05-01T13:20:00Z.
	// ActiveSince = session 4000's ended_at so exactly 4,000 sessions match.
	activeSince := time.Date(2026, 4, 1, 0, 10, 0, 0, time.UTC).
		Add(4000 * 11 * time.Minute).Format(time.RFC3339)

	if warmCache {
		require.NoError(b, d.StartUsageCacheBackfill(ctx))
		require.NoError(b, d.WaitUsageCacheBackfill(ctx))
	}

	return sessionExportBenchFixture{
		db:          d,
		path:        d.path,
		activeSince: activeSince,
		activeCount: 4000,
	}
}

func BenchmarkSessionExportLargeArchive(b *testing.B) {
	runAll := func(b *testing.B, d *DB, activeSince string, want int) {
		b.Helper()
		opts := SessionExportOptions{
			Filter: SessionFilter{
				ActiveSince:     activeSince,
				IncludeChildren: true,
			},
			Limit:  MaxSessionLimit,
			Format: "ndjson",
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			pages, err := d.ExportAllSessionSummaries(b.Context(), opts)
			require.NoError(b, err)
			total := 0
			for _, p := range pages {
				total += len(p.Rows)
			}
			require.Equal(b, want, total)
		}
	}

	runV7Paginated := func(b *testing.B, d *DB, activeSince string, want int) {
		b.Helper()
		baseOpts := SessionExportOptions{
			Filter: SessionFilter{
				ActiveSince:     activeSince,
				IncludeChildren: true,
			},
			Limit:  MaxSessionLimit,
			Format: "json",
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			opts := baseOpts
			total := 0
			for {
				res, err := d.ExportSessionSummaries(b.Context(), opts)
				require.NoError(b, err)
				total += len(res.Rows)
				if res.NextCursor == "" {
					break
				}
				opts.Cursor = res.NextCursor
				opts.UseCursorFilter = true
			}
			require.Equal(b, want, total)
		}
	}

	runV8Paginated := func(b *testing.B, d *DB, activeSince string, want int) {
		b.Helper()
		baseOpts := SessionExportOptions{
			SchemaVersion: export.SessionSummaryIDOrderSchemaVersion,
			Filter: SessionFilter{
				ActiveSince:     activeSince,
				IncludeChildren: true,
			},
			Limit:  MaxSessionLimit,
			Format: "json",
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			opts := baseOpts
			total := 0
			for {
				res, err := d.ExportSessionSummaries(b.Context(), opts)
				require.NoError(b, err)
				total += len(res.Rows)
				if res.NextCursor == "" {
					break
				}
				opts.Cursor = res.NextCursor
				opts.UseCursorFilter = true
			}
			require.Equal(b, want, total)
		}
	}

	b.Run("all_warm_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runAll(b, ro, f.activeSince, f.activeCount)
	})
	b.Run("all_cold_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, false)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runAll(b, ro, f.activeSince, f.activeCount)
	})
	b.Run("v7_paginated_warm_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runV7Paginated(b, ro, f.activeSince, f.activeCount)
	})
	b.Run("v8_paginated_warm_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runV8Paginated(b, ro, f.activeSince, f.activeCount)
	})
}
