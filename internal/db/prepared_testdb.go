package db

import (
	"context"
	"crypto/rand"
	"fmt"
	"testing"
)

// OpenPreparedTestDB opens a private test database file that has already been
// initialized with the current schema and data version. It panics outside a test
// binary so production code cannot bypass the normal open/migration path.
func OpenPreparedTestDB(path string) (*DB, error) {
	if !testing.Testing() {
		panic("db: OpenPreparedTestDB called outside a test")
	}
	writer := openArchiveWriter(path)
	if err := installCJKFTSTriggers(writer, false); err != nil {
		writer.Close()
		return nil, fmt.Errorf("configuring prepared test CJK FTS: %w", err)
	}

	db := newWritableDB(path)
	reader := db.openReader(path)
	// Connect now, as a normal open does. A test that first reads inside a
	// synctest bubble would otherwise tie the pool to that bubble.
	if err := reader.PingContext(context.Background()); err != nil {
		writer.Close()
		reader.Close()
		return nil, fmt.Errorf("connecting prepared test reader: %w", err)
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
