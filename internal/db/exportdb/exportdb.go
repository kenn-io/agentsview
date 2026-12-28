// Package exportdb builds the session and daily reporting exports from the
// SQLite archive.
package exportdb

import "go.kenn.io/agentsview/internal/db/analyticsdb"

// Export holds the export queries of an open archive.
type Export struct {
	*analyticsdb.Analytics
}

// New returns the export queries of an archive. They share the results that its
// analytics queries keep.
func New(analytics *analyticsdb.Analytics) *Export { return &Export{Analytics: analytics} }
