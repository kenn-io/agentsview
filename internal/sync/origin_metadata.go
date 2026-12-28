package sync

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

func (e *Engine) rawSessionID(storedID string) string {
	if e.idPrefix == "" {
		return storedID
	}
	return strings.TrimPrefix(storedID, e.idPrefix)
}

func (e *Engine) remoteFilePath(filePath *string) string {
	if filePath == nil {
		return ""
	}
	raw := strings.TrimSpace(*filePath)
	if raw == "" {
		return ""
	}
	if e.machine != "" && strings.HasPrefix(raw, e.machine+":") {
		return strings.TrimPrefix(raw, e.machine+":")
	}
	return raw
}

// hasOriginIdentities reports whether sessions attributed to machine can take
// identities captured on their originating machine: every session of a remote
// sync import, or a filesystem source machine with an identities file.
func (e *Engine) hasOriginIdentities(machine string) bool {
	if e.idPrefix != "" {
		return true
	}
	_, ok := e.sources().sourceIdentityFiles[strings.TrimSpace(machine)]
	return ok
}

func (e *Engine) lookupOriginSession(machine, rawSessionID string, filePath *string) (db.RemoteOriginSessionIdentity, bool) {
	if orig, ok := e.lookupSourceIdentity(machine, rawSessionID); ok {
		return orig, true
	}
	if e.originMetadata == nil {
		return db.RemoteOriginSessionIdentity{}, false
	}
	if orig, ok := e.originMetadata.SessionIdentity(rawSessionID); ok && orig.HasIdentity() {
		return orig, true
	}
	if fp := e.remoteFilePath(filePath); fp != "" {
		if orig, ok := e.originMetadata.SessionIdentityByFilePath(fp); ok && orig.HasIdentity() {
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
func (e *Engine) originSessionProject(
	ctx context.Context,
	machine string,
	rawSessionID string,
	storedSessionID string,
	filePath *string,
) (string, bool) {
	if orig, ok := e.lookupOriginSession(machine, rawSessionID, filePath); ok {
		if proj := strings.TrimSpace(orig.Project); proj != "" {
			return proj, true
		}
	}
	// A stored resolved snapshot keeps the label when the current identities
	// file lacks the session or could not be read.
	if !e.hasOriginIdentities(machine) || e.db == nil {
		return "", false
	}
	proj, ok, err := e.historyDB().GetRemoteSessionOriginSnapshotProject(ctx, storedSessionID)
	if err != nil {
		log.Printf("origin snapshot project lookup %s: %v", storedSessionID, err)
		return "", false
	}
	return proj, ok
}

func (e *Engine) snapshotProjectForWrite(ctx context.Context, pw pendingWrite, s db.Session) string {
	if !pw.sourceIdentityUnverified && !pw.sess.RecordedProject && e.hasOriginIdentities(s.Machine) {
		if proj, ok := e.originSessionProject(ctx, s.Machine, pw.sess.ID, s.ID, s.FilePath); ok {
			return proj
		}
	}
	return pw.sess.Project
}

// storedOriginCheckout returns the checkout that the originating machine
// verified for a session earlier. A reparse here cannot verify it again and
// would publish the working directory as an unverified folder instead.
func (e *Engine) storedOriginCheckout(
	ctx context.Context, s db.Session, recordedRemote string,
) (db.RemoteOriginSessionIdentity, bool) {
	if !e.hasOriginIdentities(s.Machine) || e.db == nil {
		return db.RemoteOriginSessionIdentity{}, false
	}
	snapshots, err := e.historyDB().ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
	if err != nil {
		log.Printf("stored origin checkout %s: %v", s.ID, err)
		return db.RemoteOriginSessionIdentity{}, false
	}
	stored, ok := snapshots[s.ID]
	if !ok || stored.WorktreeRelationship != export.WorktreeMain && stored.WorktreeRelationship != export.WorktreeLinked {
		return db.RemoteOriginSessionIdentity{}, false
	}
	recorded, hasRecorded := export.NormalizeGitRemote(recordedRemote)
	known, hasKnown := export.NormalizeGitRemote(stored.GitRemote)
	if hasRecorded && hasKnown && recorded != known {
		return db.RemoteOriginSessionIdentity{}, false
	}
	return db.RemoteOriginSessionIdentity{
		Project:              stored.Project,
		RootPath:             stored.RootPath,
		GitRemote:            stored.GitRemote,
		GitRemoteName:        stored.GitRemoteName,
		RepositoryPath:       stored.RepositoryPath,
		WorktreeName:         stored.WorktreeName,
		WorktreeRootPath:     stored.WorktreeRootPath,
		WorktreeRelationship: stored.WorktreeRelationship,
		CheckoutState:        stored.CheckoutState,
		GitBranch:            stored.GitBranch,
		RemoteResolution:     stored.RemoteResolution,
		RemoteCandidateCount: stored.RemoteCandidateCount,
		ObservedAt:           stored.ObservedAt.UTC().Format(time.RFC3339Nano),
	}, true
}

func (e *Engine) originProjectIdentityObservation(
	ctx context.Context,
	s db.Session,
	parserRecordedRemote string,
) (export.ProjectIdentityObservation, bool) {
	if e.originMetadata == nil && !e.hasOriginIdentities(s.Machine) {
		return export.ProjectIdentityObservation{}, false
	}
	project := strings.TrimSpace(s.Project)
	machine := strings.TrimSpace(s.Machine)
	if project == "" || machine == "" {
		return export.ProjectIdentityObservation{}, false
	}
	orig, ok := e.lookupOriginSession(machine, e.rawSessionID(s.ID), s.FilePath)
	if !ok {
		orig, ok = e.storedOriginCheckout(ctx, s, parserRecordedRemote)
	}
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
