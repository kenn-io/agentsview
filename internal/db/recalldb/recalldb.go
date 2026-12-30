// Package recalldb stores recall entries, their evidence, and the progress of
// their extraction in the SQLite archive.
package recalldb

import "go.kenn.io/agentsview/internal/db"

// Recall holds the recall queries of an open archive.
type Recall struct {
	*db.DB
}

// New returns the recall queries of core.
func New(core *db.DB) *Recall { return &Recall{DB: core} }
