package db

import (
	"cmp"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExportStartFoldersAggregationAndOrdering(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()

	_, err := d.getWriter().ExecContext(ctx, `
		INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES
			('artifact_local_installation_id', 'this-machine'),
			('machine_alias:old-host', 'this-machine'),
			('machine_alias:redirected', 'other-machine')`)
	require.NoError(t, err)
	d.SetReportingMachine("this-machine")

	for _, s := range []Session{
		{
			ID: "alpha-1", Project: "alpha", Machine: "local", Agent: "claude",
			StartCwd: "/work/alpha", StartedAt: Ptr("2026-06-01T08:00:00Z"),
			EndedAt: Ptr("2026-06-01T09:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "alpha-2", Project: "alpha", Machine: "old-host", Agent: "codex",
			StartCwd: "/work/alpha", StartedAt: Ptr("2026-06-03T09:00:00Z"),
			EndedAt: Ptr("2026-06-03T10:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "beta-msg-fallback", Project: "beta", Machine: "this-machine", Agent: "claude",
			StartCwd: "/work/beta", StartedAt: Ptr("2026-06-01T00:00:00Z"),
			MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "tie-b", Project: "tie", Machine: "local", Agent: "claude",
			StartCwd: "/work/tie-b", StartedAt: Ptr("2026-06-04T00:00:00Z"),
			EndedAt: Ptr("2026-06-04T00:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "tie-a", Project: "tie", Machine: "local", Agent: "claude",
			StartCwd: "/work/tie-a", StartedAt: Ptr("2026-06-04T00:00:00Z"),
			EndedAt: Ptr("2026-06-04T00:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "foreign", Project: "foreign", Machine: "other-machine", Agent: "codex",
			StartCwd: "/work/foreign", StartedAt: Ptr("2026-06-06T00:00:00Z"),
			EndedAt: Ptr("2026-06-06T00:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "redirected", Project: "foreign", Machine: "redirected", Agent: "codex",
			StartCwd: "/work/redirected", StartedAt: Ptr("2026-06-06T00:00:00Z"),
			EndedAt: Ptr("2026-06-06T00:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "no-start-folder", Project: "alpha", Machine: "local", Agent: "claude",
			StartCwd: "", Cwd: "/work/cwd-only", StartedAt: Ptr("2026-06-06T00:00:00Z"),
			EndedAt: Ptr("2026-06-06T00:00:00Z"), MessageCount: 2, UserMessageCount: 2,
		},
		{
			ID: "empty-session", Project: "alpha", Machine: "local", Agent: "claude",
			StartCwd: "/work/empty", StartedAt: Ptr("2026-06-06T00:00:00Z"),
			EndedAt: Ptr("2026-06-06T00:00:00Z"), MessageCount: 0, UserMessageCount: 0,
		},
	} {
		insertExportSession(t, d, s)
	}
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "beta-msg-fallback", Ordinal: 0, Role: "user", Content: "hi", Timestamp: "2026-06-05T12:00:00Z"},
	}))
	insertExportSession(t, d, Session{
		ID: "deleted-session", Project: "alpha", Machine: "local", Agent: "claude",
		StartCwd: "/work/deleted", StartedAt: Ptr("2026-06-06T00:00:00Z"),
		EndedAt: Ptr("2026-06-06T00:00:00Z"), MessageCount: 2, UserMessageCount: 2,
	})
	_, err = d.getWriter().ExecContext(ctx,
		`UPDATE sessions SET deleted_at = '2026-06-06T01:00:00Z' WHERE id = 'deleted-session'`)
	require.NoError(t, err)
	// Clear message_count directly because insertExportSession defaults 0 -> 2.
	_, err = d.getWriter().ExecContext(ctx,
		`UPDATE sessions SET message_count = 0 WHERE id = 'empty-session'`)
	require.NoError(t, err)

	got, err := d.ExportStartFolders(ctx, StartFolderExportOptions{})
	require.NoError(t, err)

	assert.Equal(t, StartFoldersExportSchemaVersion, got.SchemaVersion)
	assert.NotEmpty(t, got.ArchiveID)
	assert.Equal(t, "session-export-db", got.DatabaseID)
	assert.Equal(t, []StartFolderSummary{
		{StartFolder: "/work/beta", SessionCount: 1, LastActivityAt: "2026-06-05T12:00:00Z"},
		{StartFolder: "/work/tie-a", SessionCount: 1, LastActivityAt: "2026-06-04T00:00:00Z"},
		{StartFolder: "/work/tie-b", SessionCount: 1, LastActivityAt: "2026-06-04T00:00:00Z"},
		{StartFolder: "/work/alpha", SessionCount: 2, LastActivityAt: "2026-06-03T10:00:00Z"},
	}, got.Folders)
}

func TestExportStartFoldersFiltersAndParityWithSessionExport(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()

	_, err := d.getWriter().ExecContext(ctx,
		`INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	d.SetReportingMachine("this-machine")

	for _, s := range []Session{
		{
			ID: "active-root", Project: "p", Machine: "local", Agent: "claude",
			StartCwd: "/work/root", StartedAt: Ptr("2026-06-05T10:00:00Z"),
			EndedAt: Ptr("2026-06-05T11:00:00Z"), MessageCount: 4, UserMessageCount: 2,
		},
		{
			ID: "older-child-of-active-root", Project: "p", Machine: "local", Agent: "claude",
			StartCwd: "/work/child-of-active", ParentSessionID: Ptr("active-root"),
			RelationshipType: "subagent", StartedAt: Ptr("2026-05-01T10:00:00Z"),
			EndedAt: Ptr("2026-05-01T11:00:00Z"), MessageCount: 2, UserMessageCount: 1,
		},
		{
			ID: "inactive-root", Project: "p", Machine: "local", Agent: "claude",
			StartCwd: "/work/old-root", StartedAt: Ptr("2026-05-01T10:00:00Z"),
			EndedAt: Ptr("2026-05-01T11:00:00Z"), MessageCount: 4, UserMessageCount: 2,
		},
		{
			ID: "active-child-of-inactive-root", Project: "p", Machine: "local", Agent: "claude",
			StartCwd: "/work/child-of-inactive", ParentSessionID: Ptr("inactive-root"),
			RelationshipType: "subagent", StartedAt: Ptr("2026-06-05T12:00:00Z"),
			EndedAt: Ptr("2026-06-05T12:30:00Z"), MessageCount: 2, UserMessageCount: 1,
		},
		{
			ID: "one-shot", Project: "p", Machine: "local", Agent: "codex",
			StartCwd: "/work/one-shot", StartedAt: Ptr("2026-06-04T10:00:00Z"),
			EndedAt: Ptr("2026-06-04T10:05:00Z"), MessageCount: 2, UserMessageCount: 1,
		},
		{
			ID: "automated", Project: "p", Machine: "local", Agent: "codex",
			StartCwd: "/work/automated", StartedAt: Ptr("2026-06-03T10:00:00Z"),
			EndedAt: Ptr("2026-06-03T10:05:00Z"), MessageCount: 4, UserMessageCount: 2,
			IsAutomated: true,
		},
	} {
		insertExportSession(t, d, s)
	}

	const cutoff = "2026-06-01T00:00:00Z"
	cases := []struct {
		name string
		opts StartFolderExportOptions
		want []StartFolderSummary
	}{
		{
			name: "default excludes one-shot automated and children",
			opts: StartFolderExportOptions{},
			want: []StartFolderSummary{
				{StartFolder: "/work/root", SessionCount: 1, LastActivityAt: "2026-06-05T11:00:00Z"},
				{StartFolder: "/work/old-root", SessionCount: 1, LastActivityAt: "2026-05-01T11:00:00Z"},
			},
		},
		{
			name: "active-since with default exclusions",
			opts: StartFolderExportOptions{ActiveSince: cutoff},
			want: []StartFolderSummary{
				{StartFolder: "/work/root", SessionCount: 1, LastActivityAt: "2026-06-05T11:00:00Z"},
			},
		},
		{
			name: "active-since with one-shot automated and children",
			opts: StartFolderExportOptions{
				ActiveSince:      cutoff,
				IncludeOneShot:   true,
				IncludeAutomated: true,
				IncludeChildren:  true,
			},
			want: []StartFolderSummary{
				{StartFolder: "/work/root", SessionCount: 1, LastActivityAt: "2026-06-05T11:00:00Z"},
				{StartFolder: "/work/one-shot", SessionCount: 1, LastActivityAt: "2026-06-04T10:05:00Z"},
				{StartFolder: "/work/automated", SessionCount: 1, LastActivityAt: "2026-06-03T10:05:00Z"},
				{StartFolder: "/work/child-of-active", SessionCount: 1, LastActivityAt: "2026-05-01T11:00:00Z"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.ExportStartFolders(ctx, tc.opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Folders)

			// Verify parity with ExportAllSessionSummaries(..., StartFolders: true).
			pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{
				StartFolders: true,
				Filter: SessionFilter{
					ActiveSince:      tc.opts.ActiveSince,
					ExcludeOneShot:   !tc.opts.IncludeOneShot,
					ExcludeAutomated: !tc.opts.IncludeAutomated,
					IncludeChildren:  tc.opts.IncludeChildren,
				},
			})
			require.NoError(t, err)
			byFolder := map[string]StartFolderSummary{}
			for _, page := range pages {
				for _, row := range page.Rows {
					if row.StartFolder == "" {
						continue
					}
					cur := byFolder[row.StartFolder]
					cur.StartFolder = row.StartFolder
					cur.SessionCount++
					if cur.LastActivityAt == "" || row.LastActivityAt > cur.LastActivityAt {
						cur.LastActivityAt = row.LastActivityAt
					}
					byFolder[row.StartFolder] = cur
				}
			}
			fromSessions := make([]StartFolderSummary, 0, len(byFolder))
			for _, item := range byFolder {
				fromSessions = append(fromSessions, item)
			}
			slices.SortFunc(fromSessions, func(a, b StartFolderSummary) int {
				if c := cmp.Compare(b.LastActivityAt, a.LastActivityAt); c != 0 {
					return c
				}
				return cmp.Compare(a.StartFolder, b.StartFolder)
			})
			assert.Equal(t, fromSessions, got.Folders)
		})
	}
}

func TestExportStartFoldersMachineIdentityAndValidation(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()

	_, err := d.getWriter().ExecContext(ctx,
		`INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	for _, s := range []Session{
		{ID: "local-row", Project: "p", Machine: "local", Agent: "claude", StartCwd: "/work/local", EndedAt: Ptr("2026-06-02T00:00:00Z"), MessageCount: 2, UserMessageCount: 2},
		{ID: "host-row", Project: "p", Machine: "this-machine", Agent: "codex", StartCwd: "/work/host", EndedAt: Ptr("2026-06-03T00:00:00Z"), MessageCount: 2, UserMessageCount: 2},
	} {
		insertExportSession(t, d, s)
	}

	// Unknown reporting machine yields empty non-nil folders slice.
	unknown, err := d.ExportStartFolders(ctx, StartFolderExportOptions{})
	require.NoError(t, err)
	require.NotNil(t, unknown.Folders)
	assert.Empty(t, unknown.Folders)

	// Invalid active-since timestamp fails fast.
	_, err = d.ExportStartFolders(ctx, StartFolderExportOptions{ActiveSince: "not-a-timestamp"})
	require.ErrorContains(t, err, "invalid active-since")

	// Restored archive with a different origin excludes machine='local' rows
	// while retaining rows explicitly tagged with the current host.
	d.SetReportingMachine("this-machine")
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, "origin-a"))
	restored, err := d.ExportStartFolders(ctx, StartFolderExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, []StartFolderSummary{
		{StartFolder: "/work/host", SessionCount: 1, LastActivityAt: "2026-06-03T00:00:00Z"},
	}, restored.Folders)
}

func seedStartFoldersBenchmarkDB(b *testing.B, total, oldCount, folders int) (*DB, time.Time) {
	b.Helper()
	d := testDB(b)
	ctx := b.Context()
	require.NoError(b, d.SetDatabaseIDForTest(ctx, "bench-db-id"))
	_, err := d.getWriter().ExecContext(ctx,
		`INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'bench-machine')`)
	require.NoError(b, err)
	d.SetReportingMachine("bench-machine")

	tx, err := d.getWriter().BeginTx(ctx, nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO sessions (
			id, project, machine, agent, started_at, ended_at,
			message_count, user_message_count, start_cwd,
			parent_session_id, relationship_type, is_automated
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	require.NoError(b, err)
	defer func() { _ = stmt.Close() }()

	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	childStart := total / 2
	for i := range total {
		id := fmt.Sprintf("sess-%06d", i)
		folder := fmt.Sprintf("/work/repo-%03d", i%folders)
		var ts time.Time
		if i < oldCount {
			ts = base.Add(-time.Duration(i+1) * time.Minute)
		} else {
			ts = base.Add(time.Duration(i-oldCount) * time.Minute)
		}
		tsStr := ts.Format(time.RFC3339)
		var parent any
		rel := ""
		if i >= childStart {
			parent = fmt.Sprintf("sess-%06d", oldCount+(i-childStart)%(childStart-oldCount))
			rel = "subagent"
		}
		automated := 0
		if i%10 == 0 {
			automated = 1
		}
		_, err = stmt.ExecContext(ctx,
			id, "proj", "local", "claude", tsStr, tsStr,
			4, 2, folder, parent, rel, automated,
		)
		require.NoError(b, err)
	}
	require.NoError(b, stmt.Close())
	require.NoError(b, tx.Commit())
	return d, base
}

func BenchmarkExportStartFolders40k(b *testing.B) {
	const folders = 100
	d, base := seedStartFoldersBenchmarkDB(b, 40000, 2000, folders)
	ctx := b.Context()
	opts := StartFolderExportOptions{
		ActiveSince:      base.Format(time.RFC3339),
		IncludeOneShot:   true,
		IncludeAutomated: true,
		IncludeChildren:  true,
	}
	b.ResetTimer()
	for b.Loop() {
		res, err := d.ExportStartFolders(ctx, opts)
		require.NoError(b, err)
		require.Len(b, res.Folders, folders)
	}
}

func BenchmarkExportStartFoldersVsPaginated5k(b *testing.B) {
	const folders = 100
	d, base := seedStartFoldersBenchmarkDB(b, 5000, 250, folders)
	ctx := b.Context()
	cutoff := base.Format(time.RFC3339)

	b.Run("paginated_sessions", func(b *testing.B) {
		for b.Loop() {
			seen := make(map[string]int, folders)
			cursor := ""
			for {
				page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
					StartFolders:    true,
					Cursor:          cursor,
					UseCursorFilter: cursor != "",
					Limit:           MaxSessionLimit,
					Filter: SessionFilter{
						ActiveSince:     cutoff,
						IncludeChildren: true,
					},
				})
				require.NoError(b, err)
				for _, row := range page.Rows {
					if row.StartFolder != "" {
						seen[row.StartFolder]++
					}
				}
				if page.NextCursor == "" {
					break
				}
				cursor = page.NextCursor
			}
			require.Len(b, seen, folders)
		}
	})

	b.Run("export_start_folders", func(b *testing.B) {
		opts := StartFolderExportOptions{
			ActiveSince:      cutoff,
			IncludeOneShot:   true,
			IncludeAutomated: true,
			IncludeChildren:  true,
		}
		for b.Loop() {
			res, err := d.ExportStartFolders(ctx, opts)
			require.NoError(b, err)
			require.Len(b, res.Folders, folders)
		}
	})
}
