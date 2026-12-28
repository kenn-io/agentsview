package coretest

import (
	"go.kenn.io/agentsview/internal/db"
)

// ArchiveProvenanceWrite is a Codex session that came from an attached archive.
// Its attachment still needs registration.
func ArchiveProvenanceWrite() db.SessionBatchWrite {
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	p := db.ArchiveSessionProvenance{
		Attachment: db.ArchiveAttachmentKey{RepositoryID: "repository", SnapshotID: "snapshot"}, Source: db.ArchiveSourceIdentity{
			ArchiveID: "archive", DeviceID: device, RootID: "root", SourceKey: "source",
		}, ManifestID: "manifest", NativeSessionID: "codex:session",
	}
	id := device + "~" + p.NativeSessionID
	return db.SessionBatchWrite{
		Session:         db.Session{ID: id, Machine: device, Agent: "codex", Project: "original", FilePath: new("archive://source/session")},
		Messages:        []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "original question"}},
		ReplaceMessages: true, DataVersion: 7, ArchiveProvenance: &p,
	}
}
