package db

import (
	"context"
	"crypto/rand"
	"database/sql"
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
		path: path, UsageCache: newUsageCacheManager(path),
		usageKept:          newDailyUsageMemo(),
		searchRepairQueued: make(chan struct{}, 1),
	}
	db.followArchive()
	reader := db.openReader(path)
	// Start the pool cleaner before a test makes its first read inside synctest.
	if err := reader.PingContext(context.Background()); err != nil {
		writer.Close()
		reader.Close()
		return nil, fmt.Errorf("opening prepared test reader: %w", err)
	}
	db.UsageCache.attachArchive(db)
	db.writer.Store(writer)
	db.reader.Store(reader)

	db.CursorSecret = make([]byte, 32)
	if _, err := rand.Read(db.CursorSecret); err != nil {
		writer.Close()
		reader.Close()
		return nil, fmt.Errorf(
			"generating prepared test cursor secret: %w", err,
		)
	}

	db.StartWALCheckpointLoop()
	return db, nil
}

// SetReadOnlyForTest changes whether queries treat the archive as read-only,
// which also turns off kept results.
func (db *DB) SetReadOnlyForTest(readOnly bool) { db.readOnly = readOnly }

// SwapReaderForTest installs another read pool and returns the previous one.
func (db *DB) SwapReaderForTest(reader *sql.DB) *sql.DB { return db.reader.Swap(reader) }

// OpenReaderForTest reads the archive at path through reader alone, so nothing
// can migrate or change it. Its usage cache belongs to cachePath.
func OpenReaderForTest(path, cachePath string, reader *sql.DB) *DB {
	db := &DB{path: path, UsageCache: newUsageCacheManager(cachePath)}
	db.reader.Store(reader)
	db.UsageCache.attachArchive(db)
	return db
}
