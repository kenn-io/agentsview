package searchdb

import (
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

// searchState holds search pages in memory between requests.
type searchState struct {
	searchKept      kept.Reads[SearchPage]
	afterSearchRead func()
}

// followArchive keeps pages only while the archive they came from is open.
func (store *Searcher) followArchive() {
	store.Follow(db.Follower{
		SwapReader: func(swap func()) {
			store.searchKept.Clear()
			swap()
		},
		Stop: store.searchKept.Stop,
	})
}
