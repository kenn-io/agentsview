//go:build pgtest

package postgres

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	local, err := db.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "s1", Project: "app", Machine: "laptop", Agent: "codex"}))
	for _, root := range []string{"/work/a\x00b", "/work/ab", "/work/\xff", "/work/a\x01b"} {
		require.NoError(t, local.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "app", Machine: "laptop", RootPath: root,
			GitBranch: "main\x00", CheckoutState: "branch\x00", RemoteCandidateCount: 1 << 40,
		}))
	}
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO pg_sync_state(key, value) VALUES (?, ?)`, db.MachineLabelKeyPrefix+"m\x00", "lap\xfftop")
		return err
	}))
	syncer := &Sync{pg: pg, local: local, machine: "laptop", schema: schema, schemaDone: true}

	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, true, nil))
	require.NoError(t, syncer.syncMachineMetadata(ctx))

	var roots []string
	for _, row := range readIdentityRows(t, ctx, pg) {
		roots = append(roots, row.RootPath)
	}
	assert.ElementsMatch(t, []string{"/work/ab", "/work/a\x01b"}, roots)
}
