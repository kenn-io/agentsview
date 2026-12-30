//go:build pgtest

package postgres

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestPushLeavesOutIdentitiesItCannotStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const schema = "agentsview_identity_clean_test"
	pg, err := Open(ctx, testPGSchemaURL(t, schema), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	local, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "s1", Project: "app", Machine: "laptop", Agent: "codex"}))
	for _, root := range []string{"/work/a\x00b", "/work/ab", "/work/\xff", "/work/a\x01b"} {
		require.NoError(t, local.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "app", Machine: "laptop", RootPath: root,
			GitBranch: "main\x00", CheckoutState: "branch\x00", RemoteCandidateCount: 1 << 40,
		}))
	}
	// Cleaned, these paths would name another repository.
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s1", Project: "app", Machine: "laptop", RootPath: "/work/linked", RepositoryPath: "/work/repo\xff",
	}))
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s1", Project: "app", Machine: "laptop", RootPath: "/work/tree", WorktreeRootPath: "/work/tree\xff",
	}))
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO pg_sync_state(key, value) VALUES (?, ?), (?, ?), (?, ?), (?, ?), (?, ?)`,
			db.MachineLabelKeyPrefix+"m\x00", "wrong", db.MachineLabelKeyPrefix+"m", "lap\xfftop",
			db.MachineAliasKeyPrefix+"old", "m\x00", db.MachineAliasKeyPrefix+"older", "m",
			db.MachineAliasKeyPrefix+"oldest", "m\x01")
		return err
	}))
	syncer := &Sync{pg: pg, local: local, machine: "laptop", schema: schema, schemaDone: true}

	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, true, nil))
	require.NoError(t, syncer.syncMachineMetadata(ctx))

	metadata := map[string]string{}
	rows, err := pg.QueryContext(ctx, `SELECT key, value FROM sync_metadata WHERE key LIKE 'machine%'`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var key, value string
		require.NoError(t, rows.Scan(&key, &value))
		metadata[key] = value
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{
		db.MachineLabelKeyPrefix + "m": "laptop", db.MachineAliasKeyPrefix + "older": "m",
		db.MachineAliasKeyPrefix + "oldest": "m\x01",
	}, metadata)

	var roots []string
	for _, row := range readIdentityRows(t, ctx, pg) {
		roots = append(roots, row.RootPath)
	}
	assert.ElementsMatch(t, []string{"/work/ab", "/work/a\x01b"}, roots)
}

func TestPushRemovesIdentityThatCannotBeStoredAnyMore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const schema = "agentsview_identity_snapshot_test"
	pg, err := Open(ctx, testPGSchemaURL(t, schema), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	local, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "s1", Project: "app", Machine: "laptop", Agent: "codex"}))
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s1", Project: "app", Machine: "laptop", RootPath: "/work/app",
	}))
	syncer := &Sync{pg: pg, local: local, machine: "laptop", schema: schema, schemaDone: true}
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, true, nil))
	const count = `SELECT COUNT(*) FROM source_session_project_identity_snapshots`
	require.Equal(t, 1, countRows(t, pg, count))
	require.Len(t, readIdentityRows(t, ctx, pg), 1)

	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ? WHERE session_id = 's1'`, "/work/\xff")
		return err
	}))
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s1", Project: "app", Machine: "laptop", RootPath: "/work/app", RepositoryPath: "/work/repo\xff",
	}))
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))
	assert.Zero(t, countRows(t, pg, count))
	assert.Empty(t, readIdentityRows(t, ctx, pg))
}
