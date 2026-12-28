// Package frictiondb reads and records friction findings, their daily digests,
// their filing state, and diagnostics in the SQLite archive.
package frictiondb

import "go.kenn.io/agentsview/internal/db"

// Friction holds the friction queries of an open archive.
type Friction struct {
	*db.DB
}

// New returns the friction queries of core.
func New(core *db.DB) *Friction { return &Friction{DB: core} }
