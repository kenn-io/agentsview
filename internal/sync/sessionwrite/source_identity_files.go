package sessionwrite

import (
	"crypto/sha256"
	"strings"
	gosync "sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/db"
)

// sourceIdentityCache holds the project identity files that filesystem
// session sources name, keyed by file path.
type sourceIdentityCache struct {
	mu    gosync.RWMutex
	files map[string]*SourceIdentityFile
}

// SourceIdentityFile is one loaded identities file. Size and modification
// time decide when to read the file again; the content digest decides
// whether a rewritten file changed. AppliedTo is the database whose existing
// sessions have taken this content: a rebuild applies it to a replacement
// database that an abort discards, so the archive still needs it then.
type SourceIdentityFile struct {
	Machine   string
	Size      int64
	ModTime   time.Time
	Digest    [sha256.Size]byte
	ByID      map[string]db.RemoteOriginSessionIdentity
	AppliedTo *archivedb.DB
}

func (c *sourceIdentityCache) Get(path string) *SourceIdentityFile {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.files[path]
}

func (c *sourceIdentityCache) Set(path string, file *SourceIdentityFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.files == nil {
		c.files = make(map[string]*SourceIdentityFile)
	}
	c.files[path] = file
}

// lookupSourceIdentity returns the identity machine's own archive recorded
// for one of its sessions, when a filesystem source names machine's
// identities file.
func (w *Writer) lookupSourceIdentity(
	machine, sessionID string,
) (db.RemoteOriginSessionIdentity, bool) {
	machine = strings.TrimSpace(machine)
	path, ok := w.Sources().SourceIdentityFiles[machine]
	if !ok {
		return db.RemoteOriginSessionIdentity{}, false
	}
	file := w.SourceIdentities.Get(path)
	if file == nil || file.Machine != machine {
		return db.RemoteOriginSessionIdentity{}, false
	}
	item, ok := file.ByID[strings.TrimSpace(sessionID)]
	return item, ok
}
