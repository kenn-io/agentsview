package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const expectedSQLiteCacheSizeKiB = -8192

func assertSQLiteMemoryPragmas(
	t *testing.T,
	conn *sql.DB,
) {
	t.Helper()

	var got int
	require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA cache_size").Scan(&got))
	assert.Equal(t, expectedSQLiteCacheSizeKiB, got)

	var mmapSize int64
	require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA mmap_size").Scan(&mmapSize))
}

func TestSQLiteConnectionMemoryPragmas(t *testing.T) {
	tests := []struct {
		name string
		open func(*testing.T, string) *sql.DB
	}{
		{
			name: "Open writer",
			open: func(t *testing.T, path string) *sql.DB {
				t.Helper()
				database, err := Open(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() {
					require.NoError(t, database.Close())
				})
				return database.RawWriter()
			},
		},
		{
			name: "Open reader",
			open: func(t *testing.T, path string) *sql.DB {
				t.Helper()
				database, err := Open(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() {
					require.NoError(t, database.Close())
				})
				return database.RawReader()
			},
		},
		{
			name: "OpenReadOnly reader",
			open: func(t *testing.T, path string) *sql.DB {
				t.Helper()

				writable, err := Open(t.Context(), path)
				require.NoError(t, err)
				require.NoError(t, writable.Close())

				readonly, err := OpenReadOnly(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() {
					require.NoError(t, readonly.Close())
				})
				return readonly.RawReader()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			assertSQLiteMemoryPragmas(t, tt.open(t, path))
		})
	}
}

func TestReaderPoolDoesNotRetainReadAheadConnections(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	database, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, database.Close())
	})

	reader := database.RawReader()
	require.Equal(t, readerMaxOpenConns, reader.Stats().MaxOpenConnections)

	connections := make([]*sql.Conn, 0, readerMaxOpenConns)
	for range readerMaxOpenConns {
		conn, connErr := reader.Conn(t.Context())
		require.NoError(t, connErr)
		connections = append(connections, conn)
	}
	assert.Equal(t, readerMaxOpenConns, reader.Stats().InUse)

	for _, conn := range connections {
		require.NoError(t, conn.Close())
	}
	stats := reader.Stats()
	assert.Equal(t, readerMaxOpenConns-ReadAheadSlots, stats.Idle)
	assert.EqualValues(t, ReadAheadSlots, stats.MaxIdleClosed)
}

func TestShortReadPrefersBulkSlot(t *testing.T) {
	t.Parallel()
	database := &DB{}
	release, err := database.AcquireBulkRead(WithShortRead(t.Context()))
	require.NoError(t, err)
	defer release()
	assert.Len(t, database.BulkReads.Slots, 1)
	assert.Empty(t, database.ShortReads.Slots)
	for range BulkReadSlots - 1 {
		release, ok := database.TryAcquireBulkRead()
		require.True(t, ok)
		defer release()
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = database.AcquireBulkRead(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestWaitingShortReadTakesNextBulkSlot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		database := &DB{}
		for range BulkReadSlots - 1 {
			release, ok := database.TryAcquireBulkRead()
			require.True(t, ok)
			defer release()
		}
		last, ok := database.TryAcquireBulkRead()
		require.True(t, ok)
		short, ok := database.ShortReads.TryAcquire(ShortReadSlots)
		require.True(t, ok)
		defer short()

		ctx, cancel := context.WithTimeout(WithShortRead(t.Context()), 2*time.Second)
		defer cancel()
		time.AfterFunc(time.Second, last)
		release, err := database.AcquireBulkRead(ctx)
		require.NoError(t, err)
		assert.Equal(t, time.Second, database.ShortReads.WaitDuration)
		assert.Len(t, database.BulkReads.Slots, BulkReadSlots)
		release()
		assert.Len(t, database.BulkReads.Slots, BulkReadSlots-1)
	})
}

func TestAcquireBulkReadHonorsContext(t *testing.T) {
	t.Parallel()
	database := &DB{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 100 {
		release, err := database.AcquireBulkRead(ctx)
		if release != nil {
			release()
		}
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, release)
	}
	releases := make([]func(), 0, BulkReadSlots)
	for range BulkReadSlots {
		release, err := database.AcquireBulkRead(t.Context())
		require.NoError(t, err)
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	release, err := database.AcquireBulkRead(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, release)
	releases[0]()
	releases = releases[1:]
	release, err = database.AcquireBulkRead(t.Context())
	require.NoError(t, err)
	release()
}
