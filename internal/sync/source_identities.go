package sync

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	gosync "sync"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// sourceIdentityCache holds the project identity files that filesystem
// session sources name, keyed by file path.
type sourceIdentityCache struct {
	mu    gosync.RWMutex
	files map[string]*sourceIdentityFile
}

// sourceIdentityFile is one loaded identities file. Its size and
// modification time detect replacement; applied records whether the
// archive's existing sessions have taken this version.
type sourceIdentityFile struct {
	machine string
	size    int64
	modTime time.Time
	byID    map[string]db.RemoteOriginSessionIdentity
	applied bool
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

func (c *sourceIdentityCache) markApplied(file *sourceIdentityFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	file.applied = true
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
// pass and applies them to sessions already in the archive. Later writes of
// those sessions read the loaded file, so a re-parse keeps the identity. A
// missing or unreadable file keeps the last version loaded.
func (e *Engine) refreshSourceIdentities(ctx context.Context) {
	files := e.sources().sourceIdentityFiles
	for _, machine := range slices.Sorted(maps.Keys(files)) {
		if ctx.Err() != nil {
			return
		}
		path := files[machine]
		info, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("sync: checking identities %s for machine %s: %v", path, machine, err)
			}
			continue
		}
		file := e.sourceIdentities.get(path)
		if file == nil || file.machine != machine ||
			file.size != info.Size() || !file.modTime.Equal(info.ModTime()) {
			loaded, err := db.ReadProjectIdentityFile(path)
			if err != nil {
				log.Printf("sync: reading identities for machine %s: %v", machine, err)
				continue
			}
			file = &sourceIdentityFile{
				machine: machine,
				size:    info.Size(),
				modTime: info.ModTime(),
				byID:    make(map[string]db.RemoteOriginSessionIdentity, len(loaded.Sessions)),
			}
			for _, item := range loaded.Sessions {
				if id := strings.TrimSpace(item.SessionID); id != "" && item.HasIdentity() {
					file.byID[id] = item
				}
			}
			e.sourceIdentities.set(path, file)
		}
		if file.applied || e.forceParse || e.db == nil || e.db.ReadOnly() {
			continue
		}
		updated, err := e.db.ApplySourceOriginIdentities(
			ctx, machine, slices.Collect(maps.Values(file.byID)),
		)
		if err != nil {
			log.Printf("sync: applying identities for machine %s: %v", machine, err)
			continue
		}
		e.sourceIdentities.markApplied(file)
		if updated > 0 {
			log.Printf("sync: applied %d project identities for machine %s from %s", updated, machine, path)
		}
	}
}
