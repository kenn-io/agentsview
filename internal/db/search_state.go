package db

import "go.kenn.io/agentsview/internal/kept"

// searchState holds search pages in memory between requests.
type searchState struct {
	searchKept      kept.Reads[SearchPage]
	afterSearchRead func()
}

// followArchive keeps pages only while the archive they came from is open.
func (db *DB) followArchive() {
	db.Follow(Follower{
		SwapReader: func(swap func()) {
			db.searchKept.Clear()
			swap()
		},
		Stop: db.searchKept.Stop,
	})
}
