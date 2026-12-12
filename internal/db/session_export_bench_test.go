package db

import (
	"fmt"
	"slices"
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
				CASE WHEN n.i = 1 AND CAST(substr(s.id, 5) AS INTEGER) %% 48 = 2
					THEN printf('cmsg-exp-%%05d-1', CAST(substr(s.id, 5) AS INTEGER) - 1)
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

	// Verify cross-session Claude snapshot pairs were seeded as intended.
	var sharedPairs int
	require.NoError(b, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT claude_message_id, claude_request_id
			FROM messages
			WHERE claude_message_id != ''
			GROUP BY claude_message_id, claude_request_id
			HAVING COUNT(DISTINCT session_id) > 1
		)`).Scan(&sharedPairs))
	require.Positive(b, sharedPairs)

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
	runAll := func(b *testing.B, d *DB, activeSince string, includeChildren bool, want int) {
		b.Helper()
		opts := SessionExportOptions{
			Filter: SessionFilter{
				ActiveSince:     activeSince,
				IncludeChildren: includeChildren,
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

	runPaginated := func(b *testing.B, d *DB, activeSince string, want, schemaVersion int) {
		b.Helper()
		baseOpts := SessionExportOptions{
			SchemaVersion: schemaVersion,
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
		runAll(b, ro, f.activeSince, true, f.activeCount)
	})
	b.Run("all_cold_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, false)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runAll(b, ro, f.activeSince, true, f.activeCount)
	})
	// Root-only windows that include one-shot and automated sessions, as
	// reporting clients request them. The wide window matches more roots
	// than sessionExportBulkUsageMinRows and preloads the whole cache zone
	// alongside archive reads; the narrow one cancels that preload and reads
	// the cache per session.
	b.Run("all_warm_cache_roots_wide", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		// Sessions 2000..7999 are active; every fifth one is a child.
		since := time.Date(2026, 4, 1, 0, 10, 0, 0, time.UTC).
			Add(2000 * 11 * time.Minute).Format(time.RFC3339)
		runAll(b, ro, since, false, 4800)
	})
	b.Run("all_warm_cache_roots_tiny", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		// Sessions 7800..7999 are active, a small share of the cached zone,
		// so the export loads their rollups in chunks.
		since := time.Date(2026, 4, 1, 0, 10, 0, 0, time.UTC).
			Add(7800 * 11 * time.Minute).Format(time.RFC3339)
		runAll(b, ro, since, false, 160)
	})
	b.Run("all_warm_cache_roots_narrow", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runAll(b, ro, f.activeSince, false, f.activeCount*4/5)
	})
	b.Run("fields_start_folder", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, false)
		_, err := f.db.getWriter().Exec(b.Context(),
			`INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'bench-machine')`)
		require.NoError(b, err)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		ro.SetReportingMachine("bench-machine")
		opts := SessionExportOptions{
			Filter: SessionFilter{ActiveSince: f.activeSince, IncludeChildren: true},
			Fields: []string{"id", "start_folder", "last_activity_at"},
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			pages, err := ro.ExportAllSessionSummaries(b.Context(), opts)
			require.NoError(b, err)
			total := 0
			for _, p := range pages {
				total += len(p.Rows)
			}
			require.Equal(b, f.activeCount, total)
		}
	})
	b.Run("v7_paginated_warm_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runPaginated(b, ro, f.activeSince, f.activeCount, 0)
	})
	b.Run("v8_paginated_warm_cache", func(b *testing.B) {
		f := buildSessionExportBenchFixture(b, true)
		ro, err := OpenReadOnly(b.Context(), f.path)
		require.NoError(b, err)
		b.Cleanup(func() { _ = ro.Close() })
		runPaginated(b, ro, f.activeSince, f.activeCount, export.SessionSummaryIDOrderSchemaVersion)
	})
}

func BenchmarkSessionExportStartingFolderWarmCache(b *testing.B) {
	f := buildSessionExportBenchFixture(b, true)
	ctx := b.Context()
	require.NoError(b, f.db.SetSyncState(ctx, "artifact_local_installation_id", "bench-machine"))
	f.db.SetReportingMachine("bench-machine")
	_, err := f.db.getWriter().ExecContext(ctx, `UPDATE sessions SET start_cwd = '/selected' WHERE id = 'exp-00000'`)
	require.NoError(b, err)
	opts := SessionExportOptions{Filter: SessionFilter{StartFolders: []string{"/selected"}, IncludeChildren: true}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		pages, err := f.db.ExportAllSessionSummaries(ctx, opts)
		require.NoError(b, err)
		require.Len(b, pages, 1)
		require.Len(b, pages[0].Rows, 1)
		require.Equal(b, "exp-00000", pages[0].Rows[0].ID)
		require.NotEmpty(b, pages[0].Rows[0].ModelUsage.ByModel)
	}
}

func BenchmarkSessionExportFolderFields(b *testing.B) {
	fixture := buildSessionExportBenchFixture(b, false)
	ctx := b.Context()
	_, err := fixture.db.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET git_remote = '', git_remote_name = '', normalized_remote = '', remote_resolution = '', remote_candidate_count = 0`)
	require.NoError(b, err)
	for project := range 20 {
		for worktree := range 3 {
			root := fmt.Sprintf("/work/proj-%02d/wt-%d", project, worktree)
			identity := export.BuildProjectIdentity(export.ProjectIdentityInput{RootPath: root})
			_, err := fixture.db.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET key_source = ?, key = ? WHERE root_path = ?`, identity.KeySource, identity.Key, root)
			require.NoError(b, err)
		}
	}
	_, err = fixture.db.getWriter().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'bench-machine')`)
	require.NoError(b, err)
	fixture.db.SetReportingMachine("bench-machine")

	type benchCase struct {
		name    string
		fields  []string
		project string
		rows    int
	}
	folderFields := []string{"id", "start_folder", "last_activity_at"}
	rootFields := []string{"id", "start_folder", "last_activity_at", "project_root"}
	projectFields := []string{"id", "start_folder", "last_activity_at", "project", "project_root"}
	run := func(tc benchCase) {
		b.Run(tc.name, func(b *testing.B) {
			opts := SessionExportOptions{Fields: tc.fields, Filter: SessionFilter{Project: tc.project}}
			pages, err := fixture.db.ExportAllSessionSummaries(b.Context(), opts)
			require.NoError(b, err)
			total := 0
			for _, page := range pages {
				for _, row := range page.Rows {
					total++
					if slices.Contains(tc.fields, "project_root") {
						require.Equal(b, "/work/"+row.Project, row.ProjectRoot)
					}
				}
			}
			require.Equal(b, tc.rows, total)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, err := fixture.db.ExportAllSessionSummaries(b.Context(), opts)
				require.NoError(b, err)
			}
		})
	}
	for _, tc := range []benchCase{
		{"folders", folderFields, "", 6400},
		{"folders_and_root", rootFields, "", 6400},
		{"folders_and_projects", projectFields, "", 6400},
		{"filtered_folders", folderFields, "proj-01", 400},
		{"filtered_folders_and_root", rootFields, "proj-01", 400},
		{"filtered_folders_and_projects", projectFields, "proj-01", 400},
	} {
		run(tc)
	}
	// Compare the same 400 sessions with and without the other projects.
	_, err = fixture.db.getWriter().ExecContext(ctx, `DELETE FROM sessions WHERE project != 'proj-01'`)
	require.NoError(b, err)
	for _, tc := range []benchCase{
		{"filtered_alone_folders", folderFields, "proj-01", 400},
		{"filtered_alone_folders_and_root", rootFields, "proj-01", 400},
		{"filtered_alone_folders_and_projects", projectFields, "proj-01", 400},
	} {
		run(tc)
	}
}
