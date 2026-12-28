// Package analyticsdb reads activity, tool, skill and trend analytics from the
// SQLite archive and keeps their results between requests.
package analyticsdb

import "go.kenn.io/agentsview/internal/db"

// Analytics holds the analytics queries of an open archive.
type Analytics struct {
	*db.DB
	analyticsState
}

// New returns the analytics queries of core. Create them once per open archive,
// because they keep results in memory.
func New(core *db.DB) *Analytics {
	store := &Analytics{DB: core}
	store.followArchive()
	return store
}
