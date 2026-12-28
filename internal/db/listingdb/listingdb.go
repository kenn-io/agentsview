// Package listingdb lists the sessions of the SQLite archive. It filters, sorts
// and pages them for the sidebar and the session list.
package listingdb

import "go.kenn.io/agentsview/internal/db"

// Listing holds the session list queries of an open archive.
type Listing struct {
	*db.DB
}

// New returns the session list queries of core.
func New(core *db.DB) *Listing { return &Listing{DB: core} }
