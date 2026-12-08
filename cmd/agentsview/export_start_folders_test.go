package main

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func decodeExportStartFoldersDocument(t *testing.T, raw string) db.StartFoldersExportResult {
	t.Helper()
	var doc db.StartFoldersExportResult
	require.NoError(t, json.Unmarshal([]byte(raw), &doc))
	return doc
}

func TestExportStartFoldersCLI(t *testing.T) {
	database := seedExportSessionsArchive(t)
	ctx := t.Context()
	const host = "0123456789abcdef0123456789abcdef"
	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(database.Path()), "telemetry-install-id"),
		[]byte(host), 0o600,
	))
	require.NoError(t, database.SetSyncState(ctx, "artifact_local_installation_id", host))
	require.NoError(t, database.SetArchiveIdentityForTest(ctx, "stable-archive", strings.Repeat("b", 64)))

	for _, s := range []db.Session{
		{
			ID: "sf-main-1", Project: "alpha", Machine: "local", Agent: "claude",
			StartCwd: "/work/repo-a", StartedAt: dbtest.Ptr("2026-06-05T09:00:00Z"),
			EndedAt: dbtest.Ptr("2026-06-05T10:00:00Z"), MessageCount: 4, UserMessageCount: 2,
		},
		{
			ID: "sf-main-2", Project: "alpha", Machine: host, Agent: "codex",
			StartCwd: "/work/repo-a", StartedAt: dbtest.Ptr("2026-06-06T09:00:00Z"),
			EndedAt: dbtest.Ptr("2026-06-06T10:00:00Z"), MessageCount: 4, UserMessageCount: 2,
		},
		{
			ID: "sf-oneshot", Project: "beta", Machine: "local", Agent: "claude",
			StartCwd: "/work/repo-oneshot", StartedAt: dbtest.Ptr("2026-06-05T12:00:00Z"),
			EndedAt: dbtest.Ptr("2026-06-05T12:05:00Z"), MessageCount: 2, UserMessageCount: 1,
		},
		{
			ID: "sf-auto", Project: "beta", Machine: "local", Agent: "codex",
			StartCwd: "/work/repo-auto", StartedAt: dbtest.Ptr("2026-06-04T12:00:00Z"),
			EndedAt: dbtest.Ptr("2026-06-04T12:05:00Z"), MessageCount: 4, UserMessageCount: 2,
			IsAutomated: true,
		},
		{
			ID: "sf-child", Project: "alpha", Machine: "local", Agent: "claude",
			StartCwd: "/work/repo-child", ParentSessionID: dbtest.Ptr("sf-main-1"),
			RelationshipType: "subagent", StartedAt: dbtest.Ptr("2026-06-03T12:00:00Z"),
			EndedAt: dbtest.Ptr("2026-06-03T12:05:00Z"), MessageCount: 2, UserMessageCount: 1,
		},
		{
			ID: "sf-old", Project: "alpha", Machine: "local", Agent: "claude",
			StartCwd: "/work/repo-old", StartedAt: dbtest.Ptr("2026-05-01T12:00:00Z"),
			EndedAt: dbtest.Ptr("2026-05-01T12:05:00Z"), MessageCount: 4, UserMessageCount: 2,
		},
		{
			ID: "sf-foreign", Project: "alpha", Machine: "fedcba9876543210fedcba9876543210", Agent: "claude",
			StartCwd: "/work/repo-foreign", StartedAt: dbtest.Ptr("2026-06-07T12:00:00Z"),
			EndedAt: dbtest.Ptr("2026-06-07T12:05:00Z"), MessageCount: 4, UserMessageCount: 2,
		},
	} {
		insertExportSessionsTestSession(t, database, s)
	}

	stdout, stderr, err := executeExportSessionsCommand(
		newRootCommand(), "export", "start-folders",
		"--active-since", "2026-06-01T00:00:00Z",
	)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	doc := decodeExportStartFoldersDocument(t, stdout)
	assert.Equal(t, db.StartFoldersExportSchemaVersion, doc.SchemaVersion)
	assert.Equal(t, "stable-archive", doc.ArchiveID)
	assert.Equal(t, "export-sessions-test-db", doc.DatabaseID)
	assert.Equal(t, []db.StartFolderSummary{
		{StartFolder: "/work/repo-a", SessionCount: 2, LastActivityAt: "2026-06-06T10:00:00Z"},
	}, doc.Folders)

	stdout, stderr, err = executeExportSessionsCommand(
		newRootCommand(), "export", "start-folders",
		"--active-since", "2026-06-01T00:00:00Z",
		"--include-one-shot", "--include-automated", "--include-children",
	)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	doc = decodeExportStartFoldersDocument(t, stdout)
	assert.Equal(t, []db.StartFolderSummary{
		{StartFolder: "/work/repo-a", SessionCount: 2, LastActivityAt: "2026-06-06T10:00:00Z"},
		{StartFolder: "/work/repo-oneshot", SessionCount: 1, LastActivityAt: "2026-06-05T12:05:00Z"},
		{StartFolder: "/work/repo-auto", SessionCount: 1, LastActivityAt: "2026-06-04T12:05:00Z"},
		{StartFolder: "/work/repo-child", SessionCount: 1, LastActivityAt: "2026-06-03T12:05:00Z"},
	}, doc.Folders)

	// Future cutoff emits an empty JSON array, not null.
	stdout, stderr, err = executeExportSessionsCommand(
		newRootCommand(), "export", "start-folders",
		"--active-since", "2027-01-01T00:00:00Z",
	)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, `"folders":[]`)
}

func TestExportStartFoldersRestoredArchiveCLI(t *testing.T) {
	const installation = "00112233445566778899aabbccddeeff"
	const override = "ffeeddccbbaa99887766554433221100"
	for _, tc := range []struct{ name, reporting, want, other string }{
		{"installation", "", "/current-host", "/override-host"},
		{"override", override, "/override-host", "/current-host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testDataDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "telemetry-install-id"), []byte(installation), 0o600))
			if tc.reporting != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("reporting_machine_id = \""+tc.reporting+"\"\n"), 0o600))
			}
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			require.NoError(t, database.SetDatabaseIDForTest(t.Context(), "export-db"))
			for _, session := range []db.Session{
				{ID: "host", Project: "project", Machine: installation, Agent: "codex", StartCwd: "/current-host", EndedAt: dbtest.Ptr("2026-06-02T00:00:00Z"), MessageCount: 2, UserMessageCount: 2},
				{ID: "override", Project: "project", Machine: override, Agent: "claude", StartCwd: "/override-host", EndedAt: dbtest.Ptr("2026-06-02T00:00:00Z"), MessageCount: 2, UserMessageCount: 2},
			} {
				insertExportSessionsTestSession(t, database, session)
			}
			require.NoError(t, database.Close())

			stdout, stderr, err := executeExportSessionsCommand(newRootCommand(), "export", "start-folders")
			require.NoError(t, err)
			assert.Empty(t, stderr)
			doc := decodeExportStartFoldersDocument(t, stdout)
			assert.Equal(t, []db.StartFolderSummary{
				{StartFolder: tc.want, SessionCount: 1, LastActivityAt: "2026-06-02T00:00:00Z"},
			}, doc.Folders)
			assert.NotContains(t, stdout, tc.other)
		})
	}
}

func TestExportStartFoldersInvalidActiveSinceCLI(t *testing.T) {
	seedExportSessionsArchive(t)

	stdout, _, err := executeExportSessionsCommand(
		newRootCommand(), "export", "start-folders", "--active-since", "not-a-timestamp",
	)
	require.ErrorContains(t, err, "invalid active-since")
	assert.Empty(t, stdout)
}

func TestExportStartFoldersSkipsProjectBackfillAndWarnsWhenStaleCLI(t *testing.T) {
	dataDir := testDataDir(t)
	const host = "0123456789abcdef0123456789abcdef"
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "telemetry-install-id"), []byte(host), 0o600))
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	ctx := t.Context()
	require.NoError(t, database.SetDatabaseIDForTest(ctx, "stale-db"))
	require.NoError(t, database.SetSyncState(ctx, "artifact_local_installation_id", host))
	insertExportSessionsTestSession(t, database, db.Session{
		ID: "s1", Project: "alpha", Machine: "local", Agent: "claude",
		StartCwd: "/work/stale", EndedAt: dbtest.Ptr("2026-06-05T10:00:00Z"),
		MessageCount: 2, UserMessageCount: 2,
	})
	// Leave project identity backfill pending and mark a scoped upgrade pending.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO background_migrations (name, state, total_items, completed_items)
			VALUES ('project_identity_backfill', 'pending', 10, 0)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO stats (key, value) VALUES ('scoped_upgrade_pending', 1)`)
		return err
	}))
	require.NoError(t, database.Close())

	stdout, stderr, err := executeExportSessionsCommand(newRootCommand(), "export", "start-folders")
	require.NoError(t, err)
	assert.Equal(t, apiclient.ArchiveStaleWarning+"\n", stderr)
	doc := decodeExportStartFoldersDocument(t, stdout)
	assert.Equal(t, []db.StartFolderSummary{
		{StartFolder: "/work/stale", SessionCount: 1, LastActivityAt: "2026-06-05T10:00:00Z"},
	}, doc.Folders)
}
