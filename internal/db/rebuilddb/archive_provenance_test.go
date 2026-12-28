package rebuilddb

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func archiveProvenanceWrite(t *testing.T, database *Rebuild) db.SessionBatchWrite {
	t.Helper()
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	key := db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: "snapshot"}
	require.NoError(t, database.RegisterArchiveAttachment(t.Context(), key, "archive"))
	p := db.ArchiveSessionProvenance{
		Attachment: key, Source: db.ArchiveSourceIdentity{
			ArchiveID: "archive", DeviceID: device, RootID: "root", SourceKey: "source",
		}, ManifestID: "manifest", NativeSessionID: "codex:session",
	}
	require.NoError(t, database.SetArchiveAttachmentTargets(t.Context(), key, "target", []ArchiveSourceTarget{{Provenance: p.ArchiveSourceProvenance, Target: "target"}}))
	id := device + "~" + p.NativeSessionID
	return db.SessionBatchWrite{
		Session:         db.Session{ID: id, Machine: device, Agent: "codex", Project: "original", FilePath: new("archive://source/session")},
		Messages:        []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "original question"}},
		ReplaceMessages: true, DataVersion: 7, ArchiveProvenance: &p,
	}
}

func TestArchiveProvenanceCommitsWithContent(t *testing.T) {
	for _, mode := range []string{"batch", "staged"} {
		t.Run(mode, func(t *testing.T) {
			for _, fault := range []string{"success", "content failure", "existing unowned", "different source", "different manifest", "receiver alias", "publication authority", "cancelled"} {
				t.Run(fault, func(t *testing.T) {
					database := testDB(t)
					_, err := database.EnsureInstallationIdentity(t.Context(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
					require.NoError(t, err)
					write := archiveProvenanceWrite(t, database)
					publish := func(ctx context.Context, w db.SessionBatchWrite) error {
						if mode == "staged" {
							return database.WriteSessionBatchStaged(ctx, w, coretest.NewScratchStagedResults(t), nil, nil)
						}
						result, err := database.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{w})
						return errors.Join(append(result.Errors, err)...)
					}
					if fault == "existing unowned" {
						w := write
						w.ArchiveProvenance = nil
						require.NoError(t, publish(t.Context(), w))
					} else {
						require.NoError(t, publish(t.Context(), write))
					}
					before, err := database.GetSessionFull(t.Context(), write.Session.ID)
					require.NoError(t, err)
					beforeMessages, err := database.GetAllMessages(t.Context(), write.Session.ID)
					require.NoError(t, err)
					var beforeCount int
					require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT count(*) FROM archive_session_provenance`).Scan(&beforeCount))
					write.Session.Project = "replacement"
					write.Messages = []db.Message{{SessionID: write.Session.ID, Ordinal: 0, Role: "user", Content: "replacement question"}}
					ctx := t.Context()
					switch fault {
					case "content failure":
						_, err = database.Writer().Exec(t.Context(), `CREATE TRIGGER fail_archive_message BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'injected content failure'); END`)
						require.NoError(t, err)
					case "different source":
						other := *write.ArchiveProvenance
						other.Source.SourceKey = "other-source"
						require.NoError(t, database.SetArchiveAttachmentTargets(ctx, other.Attachment, "target", []ArchiveSourceTarget{
							{Provenance: write.ArchiveProvenance.ArchiveSourceProvenance, Target: "target"},
							{Provenance: other.ArchiveSourceProvenance, Target: "target"},
						}))
						write.ArchiveProvenance = &other
					case "different manifest":
						write.ArchiveProvenance.ManifestID = "other-manifest"
					case "receiver alias":
						require.NoError(t, database.SetSyncState(ctx, db.MachineAliasKeyPrefix+write.Session.Machine, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
					case "publication authority":
						require.NoError(t, database.SetSyncState(ctx, "artifact_local_machine_name", write.Session.Machine))
					case "cancelled":
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						cancel()
					}
					err = publish(ctx, write)
					if fault == "success" {
						require.NoError(t, err)
						// A repeat must still commit metadata and parser checkpoints.
						write.Session.Project = "metadata-only"
						write.Checkpoint = &db.ParserCheckpoint{Agent: "codex", FilePath: *write.Session.FilePath, Offset: 42, NextOrdinal: 1}
						write.CheckpointBlobs = &db.ParserCheckpointBlobs{Cursor: []byte("cursor"), HashState: []byte("hash state")}
						require.NoError(t, publish(ctx, write))
						after, err := database.GetSessionFull(ctx, write.Session.ID)
						require.NoError(t, err)
						assert.Equal(t, "metadata-only", after.Project)
						assert.Equal(t, 7, after.DataVersion)
						var native, source string
						require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT native_session_id,source_key FROM archive_session_provenance WHERE session_id=?`, write.Session.ID).Scan(&native, &source))
						assert.Equal(t, "codex:session", native)
						assert.Equal(t, "source", source)
						checkpoint, ok, err := database.GetParserCheckpoint(ctx, write.Session.ID)
						require.NoError(t, err)
						require.True(t, ok)
						assert.Equal(t, int64(42), checkpoint.Offset)
						assert.Equal(t, 1, checkpoint.NextOrdinal)
						blobs, ok, err := database.GetParserCheckpointBlobs(ctx, write.Session.ID)
						require.NoError(t, err)
						require.True(t, ok)
						assert.Equal(t, write.CheckpointBlobs.Cursor, blobs.Cursor)
						assert.Equal(t, write.CheckpointBlobs.HashState, blobs.HashState)
						return
					}
					require.Error(t, err)
					if fault != "content failure" && fault != "cancelled" {
						require.ErrorIs(t, err, db.ErrArchiveSourceConflict)
					}
					after, err := database.GetSessionFull(t.Context(), write.Session.ID)
					require.NoError(t, err)
					messages, err := database.GetAllMessages(t.Context(), write.Session.ID)
					require.NoError(t, err)
					assert.Equal(t, before, after)
					assert.Equal(t, beforeMessages, messages)
					var afterCount int
					require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT count(*) FROM archive_session_provenance`).Scan(&afterCount))
					assert.Equal(t, beforeCount, afterCount)
				})
			}
		})
	}
}

func TestArchiveProvenanceNewWriteRollsBack(t *testing.T) {
	for _, mode := range []string{"batch", "staged"} {
		t.Run(mode, func(t *testing.T) {
			database := testDB(t)
			write := archiveProvenanceWrite(t, database)
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_archive_message BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'injected content failure'); END`)
				return err
			}))
			var err error
			if mode == "staged" {
				err = database.WriteSessionBatchStaged(t.Context(), write, coretest.NewScratchStagedResults(t), nil, nil)
			} else {
				result, writeErr := database.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{write})
				err = errors.Join(append(result.Errors, writeErr)...)
			}
			require.ErrorContains(t, err, "injected content failure")
			session, err := database.GetSessionFull(t.Context(), write.Session.ID)
			require.NoError(t, err)
			assert.Nil(t, session)
			var count int
			require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT count(*) FROM archive_session_provenance`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestArchiveProvenanceRefusesOrdinaryWriters(t *testing.T) {
	for _, mode := range []string{"upsert", "project identity", "incremental"} {
		t.Run(mode, func(t *testing.T) {
			database := testDB(t)
			write := archiveProvenanceWrite(t, database)
			_, err := database.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
			require.NoError(t, err)
			before, err := database.GetSessionFull(t.Context(), write.Session.ID)
			require.NoError(t, err)
			messages, err := database.GetAllMessages(t.Context(), write.Session.ID)
			require.NoError(t, err)
			write.Session.Project = "replacement"
			switch mode {
			case "upsert":
				err = database.UpsertSession(t.Context(), write.Session)
			case "project identity":
				err = projectdb.New(database.DB).UpsertSessionWithProjectIdentity(t.Context(), write.Session, export.ProjectIdentityObservation{SessionID: write.Session.ID, Project: "replacement", Machine: write.Session.Machine}, "replacement")
			case "incremental":
				_, err = database.WriteSessionIncremental(t.Context(), write.Session.ID, []db.Message{{SessionID: write.Session.ID, Ordinal: 1, Role: "user", Content: "another route"}}, db.IncrementalSessionUpdate{MsgCount: 2, NextOrdinal: 2})
			}
			require.ErrorIs(t, err, db.ErrArchiveSourceConflict)
			after, err := database.GetSessionFull(t.Context(), write.Session.ID)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			afterMessages, err := database.GetAllMessages(t.Context(), write.Session.ID)
			require.NoError(t, err)
			assert.Equal(t, messages, afterMessages)
		})
	}
}

func TestArchiveRebuildReservesAttachedSessionOwnership(t *testing.T) {
	for _, mode := range []string{"batch", "atomic", "staged", "upsert", "project identity", "incremental", "parser exclusion"} {
		t.Run(mode, func(t *testing.T) {
			original := testDB(t)
			write := archiveProvenanceWrite(t, original)
			_, err := original.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
			require.NoError(t, err)
			replacement := testDB(t)
			require.NoError(t, projectdb.New(replacement.DB).CopyArchiveIdentityFrom(t.Context(), original.Path()))
			require.NoError(t, replacement.CopyAttachedArchiveStateFrom(t.Context(), original.Path()))

			write.ArchiveProvenance = nil
			write.Session.Project = "colliding contributor"
			write.Messages[0].Content = "colliding transcript"
			switch mode {
			case "batch":
				result, writeErr := replacement.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{write})
				err = errors.Join(append(result.Errors, writeErr)...)
			case "atomic":
				_, err = replacement.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
			case "staged":
				err = replacement.WriteSessionBatchStaged(t.Context(), write, coretest.NewScratchStagedResults(t), nil, nil)
			case "upsert":
				err = replacement.UpsertSession(t.Context(), write.Session)
			case "project identity":
				err = projectdb.New(replacement.DB).UpsertSessionWithProjectIdentity(t.Context(), write.Session, export.ProjectIdentityObservation{SessionID: write.Session.ID, Project: "replacement", Machine: write.Session.Machine}, "replacement")
			case "incremental":
				_, err = replacement.WriteSessionIncremental(t.Context(), write.Session.ID, write.Messages, db.IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1})
			case "parser exclusion":
				_, err = replacement.DeleteParserExcludedSessions(t.Context(), []string{write.Session.ID})
			}
			require.ErrorIs(t, err, db.ErrArchiveSourceConflict)
			require.NoError(t, original.CloseConnections(t.Context()))
			_, err = replacement.CopyOrphanedDataFrom(t.Context(), original.Path())
			require.NoError(t, err)
			session, err := replacement.GetSessionFull(t.Context(), write.Session.ID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, "original", session.Project)
			messages, err := replacement.GetAllMessages(t.Context(), write.Session.ID)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "original question", messages[0].Content)
			var source string
			require.NoError(t, replacement.Reader().QueryRow(t.Context(), `SELECT source_key FROM archive_session_provenance WHERE session_id=?`, write.Session.ID).Scan(&source))
			assert.Equal(t, "source", source)
		})
	}
}

func TestParserExclusionPreservesAttachedArchiveAtomically(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	write := archiveProvenanceWrite(t, database)
	_, err := database.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write, {
		Session:  db.Session{ID: "local", Project: "local", Machine: "local", Agent: "claude"},
		Messages: []db.Message{{SessionID: "local", Ordinal: 0, Role: "user", Content: "local question"}},
	}})
	require.NoError(t, err)

	deleted, err := database.DeleteParserExcludedSessions(t.Context(), []string{"local", write.Session.ID})
	require.ErrorIs(t, err, db.ErrArchiveSourceConflict)
	assert.Zero(t, deleted)
	for _, fixture := range []struct{ id, content string }{{"local", "local question"}, {write.Session.ID, "original question"}} {
		messages, err := database.GetAllMessages(t.Context(), fixture.id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, fixture.content, messages[0].Content)
	}
	ids, err := database.ArchiveSourceSessionIDs(t.Context(), write.ArchiveProvenance.Source)
	require.NoError(t, err)
	assert.Equal(t, []string{write.Session.ID}, ids)
}

func TestArchiveRebuildRetainsOwnerAuthority(t *testing.T) {
	for _, source := range []string{"source", "other-source"} {
		t.Run(source, func(t *testing.T) {
			sameOwner := source == "source"
			original := testDB(t)
			write := archiveProvenanceWrite(t, original)
			_, err := original.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
			require.NoError(t, err)
			replacement := testDB(t)
			require.NoError(t, replacement.CopyAttachedArchiveStateFrom(t.Context(), original.Path()))
			if !sameOwner {
				previous := write.ArchiveProvenance.ArchiveSourceProvenance
				write.ArchiveProvenance.Source.SourceKey = source
				require.NoError(t, replacement.SetArchiveAttachmentTargets(t.Context(), write.ArchiveProvenance.Attachment, "target", []ArchiveSourceTarget{
					{Provenance: previous, Target: "target"},
					{Provenance: write.ArchiveProvenance.ArchiveSourceProvenance, Target: "target"},
				}))
			}
			write.Messages[0].Content = "reparsed attached history"
			_, err = replacement.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
			if sameOwner {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, db.ErrArchiveSourceConflict)
			}
			messages, err := replacement.GetAllMessages(t.Context(), write.Session.ID)
			require.NoError(t, err)
			if sameOwner {
				require.Len(t, messages, 1)
				assert.Equal(t, "reparsed attached history", messages[0].Content)
			} else {
				assert.Empty(t, messages)
			}
		})
	}
}

func TestArchiveSessionOwnersAcceptsEquivalentMemberships(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	write := archiveProvenanceWrite(t, database)
	_, err := database.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
	require.NoError(t, err)
	owner, err := database.ArchiveSessionOwners(t.Context(), write.Session.ID)
	require.NoError(t, err)
	require.Equal(t, []db.ArchiveSessionProvenance{*write.ArchiveProvenance}, owner)
	absent, err := database.ArchiveSessionOwners(t.Context(), "missing")
	require.NoError(t, err)
	assert.Nil(t, absent)
	second := write.ArchiveProvenance.ArchiveSourceProvenance
	second.Attachment = db.ArchiveAttachmentKey{RepositoryID: "another-repository", SnapshotID: "another-snapshot"}
	require.NoError(t, database.RegisterArchiveAttachment(t.Context(), second.Attachment, second.Source.ArchiveID))
	require.NoError(t, database.SetArchiveAttachmentTargets(t.Context(), second.Attachment, "target", []ArchiveSourceTarget{{Provenance: second, Target: "target"}}))
	owners, err := database.ArchiveSessionOwners(t.Context(), write.Session.ID)
	require.NoError(t, err)
	require.Len(t, owners, 2)
	assert.Equal(t, second.Attachment, owners[0].Attachment)
	assert.Equal(t, write.ArchiveProvenance.Attachment, owners[1].Attachment)
}

func TestArchiveSessionOwnersRejectsMissingMembership(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	write := archiveProvenanceWrite(t, database)
	_, err := database.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
	require.NoError(t, err)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM archive_attachment_sources WHERE repository_id=? AND snapshot_id=?`, write.ArchiveProvenance.Attachment.RepositoryID, write.ArchiveProvenance.Attachment.SnapshotID)
		return err
	}))
	_, err = database.ArchiveSessionOwners(t.Context(), write.Session.ID)
	require.ErrorIs(t, err, db.ErrArchiveSourceConflict)
	require.ErrorContains(t, err, "missing snapshot ownership")
}
