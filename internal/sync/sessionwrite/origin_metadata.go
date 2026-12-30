package sessionwrite

import (
	"context"
	"log"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// OriginMetadataProvider supplies originating-machine session identity
// snapshots captured on a remote source host so remote imports preserve
// repository and worktree attribution without probing the collector's
// filesystem.
type OriginMetadataProvider interface {
	SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool)
	SessionIdentityByFilePath(remoteFilePath string) (db.RemoteOriginSessionIdentity, bool)
}

func (w *Writer) rawSessionID(storedID string) string {
	if w.IDPrefix == "" {
		return storedID
	}
	return strings.TrimPrefix(storedID, w.IDPrefix)
}

func (w *Writer) remoteFilePath(filePath *string) string {
	if filePath == nil {
		return ""
	}
	raw := strings.TrimSpace(*filePath)
	if raw == "" {
		return ""
	}
	if w.Machine != "" && strings.HasPrefix(raw, w.Machine+":") {
		return strings.TrimPrefix(raw, w.Machine+":")
	}
	return raw
}

// hasOriginIdentities reports whether sessions attributed to machine can take
// identities captured on their originating machine: every session of a remote
// sync import, or a filesystem source machine with an identities file.
func (w *Writer) hasOriginIdentities(machine string) bool {
	if w.IDPrefix != "" {
		return true
	}
	_, ok := w.Sources().SourceIdentityFiles[strings.TrimSpace(machine)]
	return ok
}

func (w *Writer) lookupOriginSession(machine, rawSessionID string, filePath *string) (db.RemoteOriginSessionIdentity, bool) {
	if orig, ok := w.lookupSourceIdentity(machine, rawSessionID); ok {
		return orig, true
	}
	if w.OriginMetadata == nil {
		return db.RemoteOriginSessionIdentity{}, false
	}
	if orig, ok := w.OriginMetadata.SessionIdentity(rawSessionID); ok && orig.HasIdentity() {
		return orig, true
	}
	if fp := w.remoteFilePath(filePath); fp != "" {
		if orig, ok := w.OriginMetadata.SessionIdentityByFilePath(fp); ok && orig.HasIdentity() {
			return orig, true
		}
	}
	return db.RemoteOriginSessionIdentity{}, false
}

// originSessionProject returns the originating repository project label for a
// remote session, preferring the current sync's fetched snapshot and falling
// back to an already-stored resolved snapshot in the collector archive so
// incremental transcript updates do not regress a worktree session back to its
// directory basename.
func (w *Writer) originSessionProject(
	ctx context.Context,
	machine string,
	rawSessionID string,
	storedSessionID string,
	filePath *string,
) (string, bool) {
	if orig, ok := w.lookupOriginSession(machine, rawSessionID, filePath); ok {
		if proj := strings.TrimSpace(orig.Project); proj != "" {
			return proj, true
		}
	}
	// A stored resolved snapshot keeps the label when the current identities
	// file lacks the session or could not be read.
	if !w.hasOriginIdentities(machine) || w.DB == nil {
		return "", false
	}
	proj, ok, err := w.HistoryDB().GetRemoteSessionOriginSnapshotProject(ctx, storedSessionID)
	if err != nil {
		log.Printf("origin snapshot project lookup %s: %v", storedSessionID, err)
		return "", false
	}
	return proj, ok
}

func (w *Writer) snapshotProjectForWrite(ctx context.Context, pw PendingWrite, s db.Session) string {
	if !pw.sourceIdentityUnverified && !pw.Sess.RecordedProject && w.hasOriginIdentities(s.Machine) {
		if proj, ok := w.originSessionProject(ctx, s.Machine, pw.Sess.ID, s.ID, s.FilePath); ok {
			return proj
		}
	}
	return pw.Sess.Project
}

// storedOriginCheckout returns the checkout that the originating machine
// verified for a session earlier. A reparse here cannot verify it again and
// would publish the working directory as an unverified folder instead.
func (w *Writer) storedOriginCheckout(
	ctx context.Context, pw PendingWrite, s db.Session,
) (export.ProjectIdentityObservation, bool) {
	if !w.hasOriginIdentities(s.Machine) || w.DB == nil {
		return export.ProjectIdentityObservation{}, false
	}
	snapshots, err := w.HistoryDB().ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
	if err != nil {
		log.Printf("stored origin checkout %s: %v", s.ID, err)
		return export.ProjectIdentityObservation{}, false
	}
	obs, ok := snapshots[s.ID]
	if !ok || obs.WorktreeRelationship != export.WorktreeMain && obs.WorktreeRelationship != export.WorktreeLinked {
		return export.ProjectIdentityObservation{}, false
	}
	root, _, exact := sourceRecordedRoot(pw, s)
	obs.PathExact = exact && lexicalPathContains(obs.RootPath, root)
	obs.Project, obs.OriginImported = s.Project, true
	obs.NormalizedRemote, obs.KeySource, obs.Key = "", "", ""
	if branch := strings.TrimSpace(s.GitBranch); branch != "" {
		obs.GitBranch, obs.CheckoutState = branch, export.CheckoutBranch
	}
	return export.WithRecordedGitRemote(obs, pw.Sess.GitRemote), true
}

func (w *Writer) originProjectIdentityObservation(
	s db.Session,
	parserRecordedRemote string,
) (export.ProjectIdentityObservation, bool) {
	if w.OriginMetadata == nil && !w.hasOriginIdentities(s.Machine) {
		return export.ProjectIdentityObservation{}, false
	}
	project := strings.TrimSpace(s.Project)
	machine := strings.TrimSpace(s.Machine)
	if project == "" || machine == "" {
		return export.ProjectIdentityObservation{}, false
	}
	orig, ok := w.lookupOriginSession(machine, w.rawSessionID(s.ID), s.FilePath)
	if !ok {
		return export.ProjectIdentityObservation{}, false
	}
	root := orig.RootPath
	if root == "" {
		root = s.Cwd
	}
	observedAt := time.Now().UTC()
	if orig.ObservedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, orig.ObservedAt); err == nil {
			observedAt = parsed.UTC()
		}
	}
	obs := export.ProjectIdentityObservation{
		SessionID:            s.ID,
		Project:              project,
		Machine:              machine,
		RootPath:             root,
		GitRemote:            export.SanitizeGitRemoteForStorage(orig.GitRemote),
		GitRemoteName:        strings.TrimSpace(orig.GitRemoteName),
		RepositoryPath:       orig.RepositoryPath,
		WorktreeName:         strings.TrimSpace(orig.WorktreeName),
		WorktreeRootPath:     orig.WorktreeRootPath,
		WorktreeRelationship: orig.WorktreeRelationship,
		CheckoutState:        orig.CheckoutState,
		GitBranch:            strings.TrimSpace(orig.GitBranch),
		RemoteResolution:     orig.RemoteResolution,
		RemoteCandidateCount: orig.RemoteCandidateCount,
		ObservedAt:           observedAt,
		OriginImported:       true,
	}
	if obs.GitBranch == "" {
		obs.GitBranch = strings.TrimSpace(s.GitBranch)
	}
	if obs.CheckoutState == "" || obs.CheckoutState == export.CheckoutUnknown {
		if obs.GitBranch != "" {
			obs.CheckoutState = export.CheckoutBranch
		}
	}
	recordedRemote := export.SanitizeGitRemoteForStorage(parserRecordedRemote)
	if recordedRemote == "" {
		recordedRemote = export.SanitizeGitRemoteForStorage(orig.RecordedGitRemote)
	}
	if recordedRemote != "" && obs.GitRemote == "" {
		obs = export.WithRecordedGitRemote(obs, recordedRemote)
	}
	return obs, true
}
