package db

import (
	"context"
	"errors"
)

// Follower lets a query area keep results or background work beside the
// archive. The archive calls it when results stop being valid or work must
// stop. Every step except SwapReader and Stop may be nil.
type Follower struct {
	// SwapReader drops results of the old reader pool. It calls swap, which
	// installs the new pool, while no older result can be kept.
	SwapReader func(swap func())
	// PricingChanged drops results that hold costs.
	PricingChanged func()
	// SessionsChanged learns which sessions a committed write changed.
	SessionsChanged func(sessionIDs []string)
	// CancelHeld stops reads that outlived their requests, because the pools
	// are about to close.
	CancelHeld func()
	// Pause stops background work and waits for it before the pools close.
	Pause func()
	// Retire drops what belongs to another database after a reopen, which can
	// follow a full replacement of the archive.
	Retire func(databaseID string) error
	// Resume restarts the background work that Pause stopped.
	Resume func() error
	// Stop waits for background reads when the archive closes.
	Stop func(ctx context.Context) error
	// Close releases files after the background reads of every area stopped.
	Close func() error
}

// Follow registers f for the life of the archive. Call it before the archive is
// shared.
func (db *DB) Follow(f Follower) { db.followers = append(db.followers, f) }

// NotifyUsageSessions reports sessions whose usage a committed write may have
// changed.
func (db *DB) NotifyUsageSessions(sessionIDs []string) {
	if len(sessionIDs) == 0 {
		return
	}
	for _, f := range db.followers {
		if f.SessionsChanged != nil {
			f.SessionsChanged(sessionIDs)
		}
	}
}

// PauseBackground stops the background work of every area, so that the pools
// can close.
func (db *DB) PauseBackground() {
	for _, f := range db.followers {
		if f.Pause != nil {
			f.Pause()
		}
	}
}

// ResumeBackground restarts what PauseBackground stopped.
func (db *DB) ResumeBackground() error {
	var err error
	for _, f := range db.followers {
		if f.Resume != nil {
			err = errors.Join(err, f.Resume())
		}
	}
	return err
}

func (db *DB) retireOtherDatabases(databaseID string) error {
	var err error
	for _, f := range db.followers {
		if f.Retire != nil {
			err = errors.Join(err, f.Retire(databaseID))
		}
	}
	return err
}

func (db *DB) stopFollowers(ctx context.Context) error {
	var err error
	for _, f := range db.followers {
		err = errors.Join(err, f.Stop(ctx))
	}
	return err
}

func (db *DB) closeFollowers() error {
	var err error
	for _, f := range db.followers {
		if f.Close != nil {
			err = errors.Join(err, f.Close())
		}
	}
	return err
}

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
