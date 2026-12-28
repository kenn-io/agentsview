package remotesync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// DirectoryIdentitySource is an optional Source capability that looks up the
// Git repositories of directories on the remote. The result is keyed by
// directory and omits those without a repository. supported is false when the
// remote's agentsview is too old to do it.
type DirectoryIdentitySource interface {
	DirectoryIdentities(ctx context.Context, dirs []string) (
		identities map[string]db.RemoteOriginSessionIdentity, supported bool, err error,
	)
}

const (
	directoryIdentitiesAskedPrefix = "remote_directory_identities_asked:"
	// directoryIdentityBatch bounds one write transaction, so the first lookup
	// of a large host does not hold the archive writer throughout.
	directoryIdentityBatch = 200
)

// resolveDirectoryIdentities asks the remote for the checkouts of sessions
// that its archive did not identify, such as every session of a remote that
// has no archive. It returns how many sessions changed. Directories the remote
// could not resolve are asked for again only when the set of them changes or
// on a full sync.
func (p *PreparedRemote) resolveDirectoryIdentities(ctx context.Context) (int, error) {
	database, host := p.sync.DB, p.sync.Host
	source, ok := p.sync.Source.(DirectoryIdentitySource)
	if !ok || database == nil {
		return 0, nil
	}
	sessions, err := database.ListRemoteSessionsWithoutCheckout(ctx, host)
	if err != nil {
		return 0, err
	}
	askedKey := directoryIdentitiesAskedPrefix + host
	asked, err := database.GetSyncState(ctx, askedKey)
	if err != nil {
		return 0, err
	}
	key := unresolvedKey(sessions)
	if key == asked && !p.sync.Full {
		return 0, nil
	}
	updated := 0
	if dirs := sessionDirectories(sessions); len(dirs) > 0 {
		started := time.Now()
		identities, supported, err := source.DirectoryIdentities(ctx, dirs)
		logRemotePhase(host, "directory-identities", started)
		if err != nil || !supported {
			return 0, err
		}
		items := directoryIdentityItems(ctx, sessions, identities)
		for batch := range slices.Chunk(items, directoryIdentityBatch) {
			err := serialize(ctx, func() error {
				changed, err := database.ApplyRemoteOriginMetadata(ctx, host,
					rebuilddb.RemoteOriginMetadataSnapshot{Available: true, Sessions: batch}, false)
				updated += changed
				return err
			})
			if err != nil {
				return updated, err
			}
		}
		if len(items) > 0 {
			remaining, err := database.ListRemoteSessionsWithoutCheckout(ctx, host)
			if err != nil {
				return updated, err
			}
			key = unresolvedKey(remaining)
		}
	}
	if key == asked {
		return updated, nil
	}
	return updated, serialize(ctx, func() error { return database.SetSyncState(ctx, askedKey, key) })
}

// directoryIdentityItems pairs each session with the checkout found in its
// directory, keeping what the session itself recorded.
func directoryIdentityItems(
	ctx context.Context,
	sessions []rebuilddb.RemoteSessionDirectory,
	identities map[string]db.RemoteOriginSessionIdentity,
) []db.RemoteOriginSessionIdentity {
	var items []db.RemoteOriginSessionIdentity
	for _, session := range sessions {
		item, ok := identities[session.Cwd]
		if !ok || recordedAnotherRepository(session.RecordedGitRemote, item) {
			continue
		}
		item.SessionID = session.SessionID
		// Some agents name the project themselves, such as a run label.
		if !namedAfterFolder(ctx, session, item.WorktreeRootPath) {
			item.Project = session.Project
		}
		if session.GitBranch != "" {
			item.GitBranch, item.CheckoutState = session.GitBranch, export.CheckoutBranch
		}
		items = append(items, item)
	}
	return items
}

// namedAfterFolder reports whether the session's project is what its folder or
// worktree path alone yields. Parsers differ in which of the two they use, and
// in whether they strip the branch from it.
func namedAfterFolder(ctx context.Context, session rebuilddb.RemoteSessionDirectory, worktree string) bool {
	ctx = parser.WithoutFilesystemProjectDiscovery(ctx)
	project := parser.NormalizeName(session.Project)
	for _, path := range []string{session.Cwd, worktree} {
		for _, branch := range []string{session.GitBranch, ""} {
			if project == parser.ExtractProjectFromCwdWithBranchContext(ctx, path, branch) {
				return true
			}
		}
	}
	return false
}

// recordedAnotherRepository reports whether the directory may now hold a
// different repository than the one the session recorded. A repository without
// a remote does not contradict the recorded one. One with several remotes and
// no clear choice cannot confirm it.
func recordedAnotherRepository(recorded string, found db.RemoteOriginSessionIdentity) bool {
	recordedKey, ok := export.NormalizeGitRemote(recorded)
	if !ok {
		return false
	}
	if found.RemoteResolution == export.ProjectResolutionAmbiguous {
		return true
	}
	foundKey, ok := export.NormalizeGitRemote(found.GitRemote)
	return ok && foundKey != recordedKey
}

// applyDirectoryIdentities reports whether any session changed. A failure is
// logged: the transcripts it follows are already committed.
func (p *PreparedRemote) applyDirectoryIdentities(ctx context.Context) bool {
	updated, err := p.resolveDirectoryIdentities(ctx)
	if err != nil {
		log.Printf("remote sync (%s): resolve session repositories: %v", p.sync.Host, err)
	}
	return updated > 0
}

func sessionDirectories(sessions []rebuilddb.RemoteSessionDirectory) []string {
	dirs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		dirs = append(dirs, session.Cwd)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// unresolvedKey identifies what a lookup could not settle. It covers recorded
// remotes too: a folder can stay unresolved only because an older session
// recorded another repository there, which says nothing about a new session.
// It is empty for no sessions, like a host never asked.
func unresolvedKey(sessions []rebuilddb.RemoteSessionDirectory) string {
	if len(sessions) == 0 {
		return ""
	}
	entries := make([]string, 0, len(sessions))
	for _, session := range sessions {
		entries = append(entries, session.Cwd+"\x00"+session.RecordedGitRemote)
	}
	slices.Sort(entries)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(entries), "\x00\x00")))
	return hex.EncodeToString(sum[:])
}
