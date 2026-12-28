package coretest

import (
	"fmt"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// ForceReaderLimit pins the reader pool to a single connection and lowers one
// of its sqlite3_limit categories, so every read through d.Reader() runs
// under that limit.
func ForceReaderLimit(t *testing.T, d *db.DB, category, limit int) {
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

// ForceReaderVarLimit pins the reader pool to a single connection and lowers
// its SQLITE_LIMIT_VARIABLE_NUMBER to mimic older SQLite builds, whose limit is
// the documented 999 rather than the modern default (32766). Every read through
// d.Reader() then reuses this one constrained connection, so a query that
// binds too many variables fails exactly as it would on those builds.
func ForceReaderVarLimit(t *testing.T, d *db.DB, limit int) {
	t.Helper()
	ForceReaderLimit(t, d, sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, limit)
}
