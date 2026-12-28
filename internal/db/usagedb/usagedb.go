// Package usagedb reports token usage and cost from the SQLite archive. It keeps
// a cache of usage facts beside the archive and fills it in the background.
package usagedb

import "go.kenn.io/agentsview/internal/db"

// Usage holds the usage queries of an open archive.
type Usage struct {
	*db.DB
	usageState
}

// New returns the usage queries of core. Create them once per open archive,
// because they own the usage cache.
func New(core *db.DB) *Usage {
	store := &Usage{DB: core}
	store.followArchive()
	if core.TemporaryUsageCache {
		store.UseTemporaryUsageCache()
	}
	return store
}
