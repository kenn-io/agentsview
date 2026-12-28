package db

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
)

// Test databases are thrown away, so waiting for the disk to flush them protects
// nothing. Only a power loss can tell the difference, and no test cuts power.
func init() {
	if testing.Testing() {
		sqliteSynchronous = "OFF"
	}
}

// OpenPreparedTestDB opens a private test database file that has already been
// initialized with the current schema and data version. It is intentionally
// test-only so production code cannot bypass the normal open/migration path.
func OpenPreparedTestDB(path string) (*DB, error) {
	if !testing.Testing() {
		return nil, errors.New("prepared databases require a test binary")
	}
	writer := openArchiveWriter(path)
	if err := installCJKFTSTriggers(writer, false); err != nil {
		writer.Close()
		return nil, fmt.Errorf("configuring prepared test CJK FTS: %w", err)
	}

	db := &DB{
		path: path, usageCache: newUsageCacheManager(path),
		usageKept:          newDailyUsageMemo(),
		activityKept:       newActivityKeptMemo(),
		sessionStatsFacts:  newSessionStatsFactsMemo(),
		searchRepairQueued: make(chan struct{}, 1),
	}
	db.analyticsKept.Hold = db.holdFill
	reader := db.openReader(path)
	// Start the pool cleaner before a test makes its first read inside synctest.
	if err := reader.PingContext(context.Background()); err != nil {
		writer.Close()
		reader.Close()
		return nil, fmt.Errorf("opening prepared test reader: %w", err)
	}
	db.usageCache.attachArchive(db)
	db.writer.Store(writer)
	db.reader.Store(reader)

	db.cursorSecret = make([]byte, 32)
	if _, err := rand.Read(db.cursorSecret); err != nil {
		writer.Close()
		reader.Close()
		return nil, fmt.Errorf(
			"generating prepared test cursor secret: %w", err,
		)
	}

	db.startWALCheckpointLoop()
	return db, nil
}
