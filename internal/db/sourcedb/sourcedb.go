// Package sourcedb tracks the files that sessions of the SQLite archive were
// read from. Sync uses it to find changed, moved, skipped and missing sources.
package sourcedb

import "go.kenn.io/agentsview/internal/db"

// Source holds the source tracking queries of an open archive.
type Source struct {
	*db.DB
}

// New returns the source tracking queries of core.
func New(core *db.DB) *Source { return &Source{DB: core} }
