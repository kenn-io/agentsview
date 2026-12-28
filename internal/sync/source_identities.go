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
	gosync "sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
)

// sourceIdentityCache holds the project identity files that filesystem
// session sources name, keyed by file path.
type sourceIdentityCache struct {
	mu    gosync.RWMutex
	files map[string]*sourceIdentityFile
}

// sourceIdentityFile is one loaded identities file. Size and modification
// time decide when to read the file again; the content digest decides
// whether a rewritten file changed. appliedTo is the database whose existing
// sessions have taken this content: a rebuild applies it to a replacement
// database that an abort discards, so the archive still needs it then.
type sourceIdentityFile struct {
	machine   string
	size      int64
	modTime   time.Time
	digest    [sha256.Size]byte
	byID      map[string]db.RemoteOriginSessionIdentity
	appliedTo *archivedb.DB
}

func (c *sourceIdentityCache) get(path string) *sourceIdentityFile {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.files[path]
}

func (c *sourceIdentityCache) set(path string, file *sourceIdentityFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.files == nil {
		c.files = make(map[string]*sourceIdentityFile)
	}
	c.files[path] = file
}

// lookupSourceIdentity returns the identity machine's own archive recorded
// for one of its sessions, when a filesystem source names machine's
// identities file.
func (e *Engine) lookupSourceIdentity(
	machine, sessionID string,
) (db.RemoteOriginSessionIdentity, bool) {
	machine = strings.TrimSpace(machine)
	path, ok := e.sources().sourceIdentityFiles[machine]
	if !ok {
		return db.RemoteOriginSessionIdentity{}, false
	}
	file := e.sourceIdentities.get(path)
	if file == nil || file.machine != machine {
		return db.RemoteOriginSessionIdentity{}, false
	}
	item, ok := file.byID[strings.TrimSpace(sessionID)]
	return item, ok
}

// refreshSourceIdentities loads identities files that changed since the last
// pass and applies new content to sessions already in the archive. Later
// writes of those sessions read the loaded file, so a re-parse keeps the
// identity. A missing or unreadable file keeps the last version loaded. The
// caller holds syncMu.
func (e *Engine) refreshSourceIdentities(ctx context.Context) {
	files := e.sources().sourceIdentityFiles
	for _, machine := range slices.Sorted(maps.Keys(files)) {
		if ctx.Err() != nil {
			return
		}
		path := files[machine]
		file, err := e.loadSourceIdentityFile(machine, path)
		if err != nil {
			log.Printf("sync: identities for machine %s: %v", machine, err)
		}
		if file == nil || file.appliedTo == e.db || e.forceParse || e.db == nil || e.db.ReadOnly() {
			continue
		}
		updated, err := e.db.ApplySourceOriginIdentities(
			ctx, machine, slices.Collect(maps.Values(file.byID)),
		)
		if err != nil {
			log.Printf("sync: applying identities for machine %s: %v", machine, err)
			continue
		}
		file.appliedTo = e.db
		if updated > 0 {
			log.Printf("sync: applied %d project identities for machine %s from %s", updated, machine, path)
		}
	}
}

// RefreshSourceIdentities applies identities files that changed since the
// last pass. The daemon's scheduled pass calls it so a file that arrives
// without any transcript change still reaches the archive.
func (e *Engine) RefreshSourceIdentities(ctx context.Context) {
	if len(e.sources().sourceIdentityFiles) == 0 {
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
	files := e.sources().sourceIdentityFiles
	for _, machine := range slices.Sorted(maps.Keys(files)) {
		file := e.sourceIdentities.get(files[machine])
		if file == nil || file.machine != machine {
			continue
		}
		if _, err := database.ApplySourceOriginIdentities(
			ctx, machine, slices.Collect(maps.Values(file.byID)),
		); err != nil {
			return fmt.Errorf("applying identities for machine %s: %w", machine, err)
		}
	}
	return nil
}

// loadSourceIdentityFile returns the current content of path, reading it
// again only when its size or modification time changed.
func (e *Engine) loadSourceIdentityFile(machine, path string) (*sourceIdentityFile, error) {
	current := e.sourceIdentities.get(path)
	if current != nil && current.machine != machine {
		current = nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return current, nil
		}
		return current, err
	}
	if current != nil && current.size == info.Size() && current.modTime.Equal(info.ModTime()) {
		return current, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return current, err
	}
	digest := sha256.Sum256(data)
	if current != nil && current.digest == digest {
		current.size, current.modTime = info.Size(), info.ModTime()
		return current, nil
	}
	parsed, err := projectdb.ParseProjectIdentityFile(data)
	if err != nil {
		return current, fmt.Errorf("%s: %w", path, err)
	}
	file := &sourceIdentityFile{
		machine: machine,
		size:    info.Size(),
		modTime: info.ModTime(),
		digest:  digest,
		byID:    make(map[string]db.RemoteOriginSessionIdentity, len(parsed.Sessions)),
	}
	for _, item := range parsed.Sessions {
		if id := strings.TrimSpace(item.SessionID); id != "" && item.HasIdentity() {
			file.byID[id] = item
		}
	}
	e.sourceIdentities.set(path, file)
	return file, nil
}
