package db

import (
	"fmt"
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func seedMessage(
	t *testing.T, d *DB, sid string, ordinal int, role, ts, model string,
) {
	t.Helper()
	insertMessages(t, d, Message{
		SessionID: sid,
		Ordinal:   ordinal,
		Role:      role,
		Content:   "x",
		Timestamp: ts,
		Model:     model,
	})
}

// forceReaderVarLimit pins the reader pool to a single connection and lowers
// its SQLITE_LIMIT_VARIABLE_NUMBER to mimic older SQLite builds, whose limit is
// the documented 999 rather than the modern default (32766). Every read through
// d.Reader() then reuses this one constrained connection, so a query that
// binds too many variables fails exactly as it would on those builds.
func forceReaderVarLimit(t *testing.T, d *DB, limit int) {
	t.Helper()
	forceReaderLimit(t, d, sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, limit)
}

// forceReaderLimit pins the reader pool to a single connection and lowers one
// of its sqlite3_limit categories, so every read through d.Reader() runs
// under that limit.
func forceReaderLimit(t *testing.T, d *DB, category, limit int) {
	t.Helper()
	reader := d.RawReader()
	reader.SetMaxOpenConns(1)
	reader.SetMaxIdleConns(1)
	conn, err := reader.Conn(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	require.NoError(t, conn.Raw(func(dc any) error {
		sc, ok := dc.(interface{ SetLimit(int, int) int })
		if !ok {
			return fmt.Errorf("reader conn is %T, want SetLimit capability", dc)
		}
		sc.SetLimit(category, limit)
		return nil
	}))
}
