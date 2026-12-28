// Package rebuilddb maintains the SQLite archive as a whole. It copies what a
// rebuild cannot read again from source files, compacts the database file, and
// migrates and checks stored images.
package rebuilddb

import "go.kenn.io/agentsview/internal/db"

// Rebuild holds the maintenance operations of an open archive.
type Rebuild struct {
	*db.DB
}

// New returns the maintenance operations of core.
func New(core *db.DB) *Rebuild { return &Rebuild{DB: core} }
