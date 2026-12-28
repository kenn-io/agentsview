package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// refreshSourceIdentities loads identities files that changed since the last
// pass and applies new content to sessions already in the archive. Later
// writes of those sessions read the loaded file, so a re-parse keeps the
// identity. A missing or unreadable file keeps the last version loaded. The
// caller holds syncMu.
func (e *Engine) refreshSourceIdentities(ctx context.Context) {
	files := e.writer.Sources().SourceIdentityFiles
	for _, machine := range slices.Sorted(maps.Keys(files)) {
		if ctx.Err() != nil {
			return
		}
		path := files[machine]
		file, err := e.loadSourceIdentityFile(machine, path)
		if err != nil {
			log.Printf("sync: identities for machine %s: %v", machine, err)
		}
		if file == nil || file.AppliedTo == e.writer.DB || e.writer.ForceParse || e.writer.DB == nil || e.writer.DB.ReadOnly() {
			continue
		}
		updated, err := e.writer.DB.ApplySourceOriginIdentities(
			ctx, machine, slices.Collect(maps.Values(file.ByID)),
		)
		if err != nil {
			log.Printf("sync: applying identities for machine %s: %v", machine, err)
			continue
		}
		file.AppliedTo = e.writer.DB
		if updated > 0 {
			log.Printf("sync: applied %d project identities for machine %s from %s", updated, machine, path)
		}
	}
}

// RefreshSourceIdentities applies identities files that changed since the
// last pass. The daemon's scheduled pass calls it so a file that arrives
// without any transcript change still reaches the archive.
func (e *Engine) RefreshSourceIdentities(ctx context.Context) {
	if len(e.writer.Sources().SourceIdentityFiles) == 0 {
		return
	}
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	e.refreshSourceIdentities(ctx)
}

// applySourceIdentitiesTo applies every loaded identities file to database,
// whatever the archive already took. A rebuild uses it after copying the old
// archive's snapshots, which predate the current files.
func (e *Engine) applySourceIdentitiesTo(ctx context.Context, database *archivedb.DB) error {
	files := e.writer.Sources().SourceIdentityFiles
	for _, machine := range slices.Sorted(maps.Keys(files)) {
		file := e.writer.SourceIdentities.Get(files[machine])
		if file == nil || file.Machine != machine {
			continue
		}
		if _, err := database.ApplySourceOriginIdentities(
			ctx, machine, slices.Collect(maps.Values(file.ByID)),
		); err != nil {
			return fmt.Errorf("applying identities for machine %s: %w", machine, err)
		}
	}
	return nil
}

// loadSourceIdentityFile returns the current content of path, reading it
// again only when its size or modification time changed.
func (e *Engine) loadSourceIdentityFile(machine, path string) (*sessionwrite.SourceIdentityFile, error) {
	current := e.writer.SourceIdentities.Get(path)
	if current != nil && current.Machine != machine {
		current = nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return current, nil
		}
		return current, err
	}
	if current != nil && current.Size == info.Size() && current.ModTime.Equal(info.ModTime()) {
		return current, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return current, err
	}
	digest := sha256.Sum256(data)
	if current != nil && current.Digest == digest {
		current.Size, current.ModTime = info.Size(), info.ModTime()
		return current, nil
	}
	parsed, err := projectdb.ParseProjectIdentityFile(data)
	if err != nil {
		return current, fmt.Errorf("%s: %w", path, err)
	}
	file := &sessionwrite.SourceIdentityFile{
		Machine: machine,
		Size:    info.Size(),
		ModTime: info.ModTime(),
		Digest:  digest,
		ByID:    make(map[string]db.RemoteOriginSessionIdentity, len(parsed.Sessions)),
	}
	for _, item := range parsed.Sessions {
		if id := strings.TrimSpace(item.SessionID); id != "" && item.HasIdentity() {
			file.ByID[id] = item
		}
	}
	e.writer.SourceIdentities.Set(path, file)
	return file, nil
}
