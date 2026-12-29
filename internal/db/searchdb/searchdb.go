// Package searchdb searches the transcripts, tool output and session names of
// the SQLite archive.
package searchdb

import "go.kenn.io/agentsview/internal/db"

// Searcher holds the search queries of an open archive.
type Searcher struct {
	*db.DB
	searchState
}

// New returns the search queries of core. Create them once per open archive,
// because they keep results in memory.
func New(core *db.DB) *Searcher {
	store := &Searcher{DB: core}
	store.followArchive()
	return store
}
