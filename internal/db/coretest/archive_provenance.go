package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func ArchiveProvenanceWrite(t *testing.T, database *db.DB) db.SessionBatchWrite {
	t.Helper()
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	key := db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: "snapshot"}
	require.NoError(t, database.RegisterArchiveAttachment(t.Context(), key, "archive"))
	p := db.ArchiveSessionProvenance{
		Attachment: key, Source: db.ArchiveSourceIdentity{
			ArchiveID: "archive", DeviceID: device, RootID: "root", SourceKey: "source",
		}, ManifestID: "manifest", NativeSessionID: "codex:session",
	}
	require.NoError(t, database.SetArchiveAttachmentTargets(t.Context(), key, "target", []db.ArchiveSourceTarget{{Provenance: p.ArchiveSourceProvenance, Target: "target"}}))
	id := device + "~" + p.NativeSessionID
	return db.SessionBatchWrite{
		Session:         db.Session{ID: id, Machine: device, Agent: "codex", Project: "original", FilePath: new("archive://source/session")},
		Messages:        []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "original question"}},
		ReplaceMessages: true, DataVersion: 7, ArchiveProvenance: &p,
	}
}
