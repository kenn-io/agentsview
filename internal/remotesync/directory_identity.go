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
	"go.kenn.io/agentsview/internal/export"
)

// DirectoryIdentitySource is an optional Source capability that looks up the
// Git repositories of directories on the remote. The result is keyed by
// directory and omits those without a repository.
type DirectoryIdentitySource interface {
	DirectoryIdentities(
		ctx context.Context, dirs []string,
	) (map[string]db.RemoteOriginSessionIdentity, error)
}

const directoryIdentitiesAskedPrefix = "remote_directory_identities_asked:"

// resolveDirectoryIdentities asks the remote for the repositories of sessions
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
	sessions, err := database.ListRemoteSessionsWithoutRepository(ctx, host)
	if err != nil || len(sessions) == 0 {
		return 0, err
	}
	askedKey := directoryIdentitiesAskedPrefix + host
	asked, err := database.GetSyncState(ctx, askedKey)
	if err != nil {
		return 0, err
	}
	dirs := sessionDirectories(sessions)
	if !p.sync.Full && asked == directorySetKey(dirs) {
		return 0, nil
	}

	started := time.Now()
	identities, err := source.DirectoryIdentities(ctx, dirs)
	logRemotePhase(host, "directory-identities", started)
	if err != nil {
		return 0, err
	}
	var items []db.RemoteOriginSessionIdentity
	for _, session := range sessions {
		item, ok := identities[session.Cwd]
		if !ok {
			continue
		}
		item.SessionID = session.SessionID
		// The branch recorded with the session outlives the checkout's HEAD.
		if session.GitBranch != "" {
			item.GitBranch, item.CheckoutState = session.GitBranch, export.CheckoutBranch
		}
		items = append(items, item)
	}
	updated := 0
	if len(items) > 0 {
		updated, err = database.ApplyRemoteOriginMetadata(ctx, host,
			db.RemoteOriginMetadataSnapshot{Available: true, Sessions: items}, false)
		if err != nil {
			return updated, err
		}
	}
	remaining, err := database.ListRemoteSessionsWithoutRepository(ctx, host)
	if err != nil {
		return updated, err
	}
	return updated, database.SetSyncState(ctx, askedKey, directorySetKey(sessionDirectories(remaining)))
}

func (p *PreparedRemote) applyDirectoryIdentities(ctx context.Context, stats *SyncStats) {
	updated, err := p.resolveDirectoryIdentities(ctx)
	if err != nil {
		log.Printf("remote sync (%s): resolve session repositories: %v", p.sync.Host, err)
	}
	if updated > 0 {
		stats.ArchiveChanged = true
	}
}

func sessionDirectories(sessions []db.RemoteSessionDirectory) []string {
	dirs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		dirs = append(dirs, session.Cwd)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

func directorySetKey(dirs []string) string {
	sum := sha256.Sum256([]byte(strings.Join(dirs, "\x00")))
	return hex.EncodeToString(sum[:])
}
