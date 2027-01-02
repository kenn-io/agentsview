// Package rebuilddb maintains the SQLite archive as a whole. It copies what a
// rebuild cannot read again from source files, compacts the database file, and
// migrates and checks stored images.
package rebuilddb

import (
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
)

// Rebuild holds the maintenance operations of an open archive.
type Rebuild struct {
	*db.DB
	conversations *conversationdb.Conversation
	// A scratch copy shares files still owned by the installed archive.
	DeferToolImageCleanup bool
}

// New returns the maintenance operations of core.
func New(core *db.DB) *Rebuild {
	return &Rebuild{DB: core, conversations: conversationdb.New(core)}
}
