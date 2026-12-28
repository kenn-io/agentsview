package usagedb

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestArtifactQueueUsesAdoptedInstallationOwnership(t *testing.T) {
	database := testDB(t)
	coretest.SeedArtifactOrigin(t, database.DB)
	require.NoError(t, database.SetSyncState(t.Context(), "artifact_local_machine_name", "workstation.example"))
	for _, session := range []struct{ id, machine string }{
		{"hostname", "workstation.example"},
		{"installation", "00000000-0000-4000-8000-000000000001"},
		{"legacy", "local"},
		{"foreign", "peer.example"},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: session.id, Project: "project", Machine: session.machine, Agent: "claude",
		}))
	}
	_, err := database.EnsureInstallationIdentity(t.Context(), "00000000-0000-4000-8000-000000000001")
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "retired-key-peer", Project: "project", Machine: "workstation.example", Agent: "claude"}))
	want := []string{"hostname", "installation", "legacy"}
	assert.Equal(t, want, coretest.ArtifactExportQueueIDs(t, database.DB), "inserts")
	owned, err := database.ListOwnedSessionIDsForExport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, owned)

	for _, operation := range []struct {
		name string
		run  func() error
	}{
		{"bootstrap", func() error { return database.BootstrapArtifactExportQueue(t.Context()) }},
		{"requeue", func() error { return database.RequeueAllArtifactExports(t.Context()) }},
		{"origin", func() error { return database.AdoptArtifactOrigin(t.Context(), "replacement-a1b2c3") }},
		{"update", func() error {
			for _, id := range []string{"hostname", "installation", "legacy", "foreign"} {
				if err := database.RenameSession(t.Context(), id, new("renamed")); err != nil {
					return err
				}
			}
			return nil
		}},
		{"child rows", func() error {
			for _, id := range []string{"hostname", "installation", "legacy", "foreign"} {
				if err := database.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{{
					SessionID: id, Source: "event", Model: "model", DedupKey: id,
				}}); err != nil {
					return err
				}
			}
			return nil
		}},
		{"delete", func() error {
			for _, id := range []string{"hostname", "installation", "legacy", "foreign"} {
				if err := database.DeleteSession(t.Context(), id); err != nil {
					return err
				}
			}
			return nil
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `DELETE FROM artifact_export_queue`)
				return err
			}))
			require.NoError(t, operation.run())
			assert.Equal(t, want, coretest.ArtifactExportQueueIDs(t, database.DB))
		})
	}
}
