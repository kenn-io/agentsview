package rebuilddb

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestArchiveAttachmentSchemaPreservesExistingHistory(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	coretest.InsertSession(t, database.DB, "kept-session", "example")
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TABLE archive_session_provenance; DROP TABLE archive_attachment_sources;
			DROP TABLE archive_source_bindings; DROP TABLE archive_attachments`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	reopenedCore, err := db.OpenIsolatedContext(t.Context(), path)
	require.NoError(t, err)
	reopened := New(reopenedCore)
	defer reopened.Close()
	session, err := reopened.GetSessionFull(t.Context(), "kept-session")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "example", session.Project)
	require.NoError(t, reopened.RegisterArchiveAttachment(t.Context(), db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: "snapshot"}, "archive"))
}

func TestArchiveAttachmentOwnershipAndCompletion(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()
	_, err := database.EnsureInstallationIdentity(ctx, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)
	key := db.ArchiveAttachmentKey{RepositoryID: "repository-one", SnapshotID: "snapshot-one"}
	require.NoError(t, database.RegisterArchiveAttachment(ctx, key, "archive-one"))
	require.ErrorIs(t, database.RegisterArchiveAttachment(ctx, db.ArchiveAttachmentKey{RepositoryID: "replacement", SnapshotID: key.SnapshotID}, "archive-one"), db.ErrArchiveSourceConflict)
	require.NoError(t, database.RegisterArchiveAttachment(ctx, key, "archive-one"))
	require.ErrorIs(t, database.RegisterArchiveAttachment(ctx, key, "another-archive"), db.ErrArchiveSourceConflict)
	provenance := db.ArchiveSourceProvenance{
		Attachment: key, ManifestID: "manifest-one",
		Source: db.ArchiveSourceIdentity{ArchiveID: "archive-one", DeviceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RootID: "root-one", SourceKey: "source-one"},
	}
	targets := []ArchiveSourceTarget{{Provenance: provenance, Target: "parser-policy-one"}}
	require.NoError(t, database.SetArchiveAttachmentTargets(ctx, key, "summary-one", targets))
	status, err := database.ArchiveAttachmentStatus(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "summary-one", status.Target)
	assert.Equal(t, int64(1), status.Pending)
	require.NoError(t, database.CompleteArchiveSource(ctx, provenance, "parser-policy-one"))
	require.NoError(t, database.CompleteArchiveSource(ctx, provenance, "parser-policy-one"))
	status, err = database.ArchiveAttachmentStatus(ctx, key)
	require.NoError(t, err)
	assert.Zero(t, status.Pending)

	// Parser/policy upgrades cannot be completed by a stale in-flight parse.
	targets[0].Target = "parser-policy-two"
	require.NoError(t, database.SetArchiveAttachmentTargets(ctx, key, "summary-two", targets))
	require.ErrorIs(t, database.CompleteArchiveSource(ctx, provenance, "parser-policy-one"), db.ErrArchiveSourceConflict)
	require.NoError(t, database.RecordArchiveSourceError(ctx, provenance, "archive unavailable"))
	status, err = database.ArchiveAttachmentStatus(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(1), status.Pending)
	// Re-registering a current source does not clear an error or advance completion.
	require.NoError(t, database.SetArchiveAttachmentTargets(ctx, key, "summary-two", targets))
	pending, err := database.PendingArchiveSources(ctx, key, db.ArchiveSourceIdentity{}, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "archive unavailable", pending[0].LastError)
	assert.Equal(t, "parser-policy-two", pending[0].Target)
	require.NoError(t, database.CompleteArchiveSource(ctx, provenance, "parser-policy-two"))
	status, err = database.ArchiveAttachmentStatus(ctx, key)
	require.NoError(t, err)
	assert.Zero(t, status.Pending)

	// A different snapshot may see the same accepted source, but cannot replace it.
	other := db.ArchiveAttachmentKey{RepositoryID: "repository-two", SnapshotID: "snapshot-two"}
	require.NoError(t, database.RegisterArchiveAttachment(ctx, other, "archive-one"))
	provenance.Attachment = other
	targets[0].Provenance = provenance
	require.NoError(t, database.SetArchiveAttachmentTargets(ctx, other, "summary-two", targets))
	targets[0].Provenance.ManifestID = "conflicting-manifest"
	require.ErrorIs(t, database.SetArchiveAttachmentTargets(ctx, other, "summary-three", targets), db.ErrArchiveSourceConflict)
	pending, err = database.PendingArchiveSources(ctx, other, db.ArchiveSourceIdentity{}, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "manifest-one", pending[0].Provenance.ManifestID)
}

func TestRestoreAttachedSessionsInvalidatesMatchingAttachments(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()
	owner := db.ArchiveSourceProvenance{ManifestID: "manifest", Source: db.ArchiveSourceIdentity{
		ArchiveID: "archive", DeviceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RootID: "root", SourceKey: "shared",
	}}
	attachments := []struct {
		snapshot        string
		shared, pending bool
		want            int64
	}{
		{snapshot: "first", shared: true, want: 1},
		{snapshot: "second", shared: true, want: 1},
		{snapshot: "already-pending", shared: true, pending: true, want: 1},
		{snapshot: "unrelated", want: 0},
	}
	for _, attachment := range attachments {
		p := owner
		p.Attachment = db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: attachment.snapshot}
		if !attachment.shared {
			p.Source.SourceKey, p.ManifestID = "unrelated", "other-manifest"
		}
		require.NoError(t, database.RegisterArchiveAttachment(ctx, p.Attachment, "archive"))
		require.NoError(t, database.SetArchiveAttachmentTargets(ctx, p.Attachment, "target", []ArchiveSourceTarget{{Provenance: p, Target: "target"}}))
		if !attachment.pending {
			require.NoError(t, database.CompleteArchiveSource(ctx, p, "target"))
		}
	}
	owner.Attachment = db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: "first"}
	for _, native := range []string{"one", "two"} {
		id := owner.Source.DeviceID + "~" + native
		_, err := database.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session:           db.Session{ID: id, Machine: owner.Source.DeviceID, Agent: "claude"},
			ArchiveProvenance: &db.ArchiveSessionProvenance{ArchiveSourceProvenance: owner, NativeSessionID: native},
		}})
		require.NoError(t, err)
		require.NoError(t, database.SoftDeleteSession(ctx, id))
	}
	for _, native := range []string{"one", "two"} {
		id := owner.Source.DeviceID + "~" + native
		restored, err := database.RestoreSession(ctx, id)
		require.NoError(t, err)
		require.EqualValues(t, 1, restored)
		for _, attachment := range attachments {
			key := db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: attachment.snapshot}
			status, err := database.ArchiveAttachmentStatus(ctx, key)
			require.NoError(t, err)
			assert.Equal(t, attachment.want, status.Pending, attachment.snapshot)
			pending, err := database.PendingArchiveSources(ctx, key, db.ArchiveSourceIdentity{}, 10)
			require.NoError(t, err)
			assert.Len(t, pending, int(attachment.want), attachment.snapshot)
			if attachment.shared {
				require.Len(t, pending, 1)
				assert.Equal(t, owner.Source, pending[0].Provenance.Source)
			}
		}
	}
	// Completing one membership leaves the others pending; a repeated restore
	// of an already visible session must not invalidate it again.
	require.NoError(t, database.CompleteArchiveSource(ctx, owner, "target"))
	restored, err := database.RestoreSession(ctx, owner.Source.DeviceID+"~one")
	require.NoError(t, err)
	assert.Zero(t, restored)
	status, err := database.ArchiveAttachmentStatus(ctx, owner.Attachment)
	require.NoError(t, err)
	assert.Zero(t, status.Pending)
}

func TestArchiveAttachmentRefusesLocalAuthority(t *testing.T) {
	for _, kind := range []string{"installation", "machine alias", "retained publication authority", "archive-only"} {
		t.Run(kind, func(t *testing.T) {
			database := testDB(t)
			ctx := t.Context()
			const owner = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			const source = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			_, err := database.EnsureInstallationIdentity(ctx, owner)
			require.NoError(t, err)
			key := db.ArchiveAttachmentKey{RepositoryID: "repository-one", SnapshotID: "snapshot-one"}
			if kind == "archive-only" {
				require.NoError(t, database.EnableArchiveOnly(ctx))
				require.ErrorIs(t, database.RegisterArchiveAttachment(ctx, key, "archive-one"), db.ErrArchiveOnly)
				return
			}
			require.NoError(t, database.RegisterArchiveAttachment(ctx, key, "archive-one"))
			device := source
			switch kind {
			case "installation":
				device = owner
			case "machine alias":
				require.NoError(t, database.SetSyncState(ctx, db.MachineAliasKeyPrefix+source, owner))
			case "retained publication authority":
				require.NoError(t, database.SetSyncState(ctx, "artifact_local_machine_name", source))
			}
			provenance := db.ArchiveSourceProvenance{
				Attachment: key, ManifestID: "manifest-one",
				Source: db.ArchiveSourceIdentity{ArchiveID: "archive-one", DeviceID: device, RootID: "root-one", SourceKey: "source-one"},
			}
			require.ErrorIs(t, database.SetArchiveAttachmentTargets(ctx, key, "summary-one",
				[]ArchiveSourceTarget{{Provenance: provenance, Target: "version-one"}}), db.ErrArchiveSourceConflict)
			pending, err := database.PendingArchiveSources(ctx, key, db.ArchiveSourceIdentity{}, 10)
			require.NoError(t, err)
			assert.Empty(t, pending)
		})
	}
}
