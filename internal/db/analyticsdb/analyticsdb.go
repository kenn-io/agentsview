// Package analyticsdb reads activity, tool, skill and trend analytics from the
// SQLite archive and keeps their results between requests.
package analyticsdb

import "go.kenn.io/agentsview/internal/db/usagedb"

// Analytics holds the analytics queries of an open archive.
type Analytics struct {
	*usagedb.Usage
	analyticsState
}

// New returns the analytics queries of an archive. Create them once per open
// archive, because they keep results in memory.
func New(usage *usagedb.Usage) *Analytics {
	store := &Analytics{Usage: usage}
	store.followArchive()
	return store
}
