package db

import "context"

// Follower lets a query area keep results in memory beside the archive. The
// archive calls it when those results stop being valid. PricingChanged and
// CancelHeld may be nil.
type Follower struct {
	// SwapReader drops results of the old reader pool. It calls swap, which
	// installs the new pool, while no older result can be kept.
	SwapReader func(swap func())
	// PricingChanged drops results that hold costs.
	PricingChanged func()
	// CancelHeld stops reads that outlived their requests, because the pools
	// are about to close.
	CancelHeld func()
	// Stop waits for background reads when the archive closes.
	Stop func(ctx context.Context) error
}

// Follow registers f for the life of the archive. Call it before the archive is
// shared.
func (db *DB) Follow(f Follower) { db.followers = append(db.followers, f) }

func (db *DB) pricingChanged() {
	db.cacheGeneration.Add(1)
	for _, f := range db.followers {
		if f.PricingChanged != nil {
			f.PricingChanged()
		}
	}
}

func (db *DB) swapReader(swap func()) {
	for _, f := range db.followers {
		inner := swap
		swap = func() { f.SwapReader(inner) }
	}
	swap()
	db.cacheGeneration.Add(1)
}
