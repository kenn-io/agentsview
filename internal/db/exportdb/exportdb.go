// Package exportdb builds the session and daily reporting exports from the
// SQLite archive.
package exportdb

import "go.kenn.io/agentsview/internal/db"

// Export holds the export queries of an open archive.
type Export struct {
	*db.DB
}

// New returns the export queries of core.
func New(core *db.DB) *Export { return &Export{DB: core} }
