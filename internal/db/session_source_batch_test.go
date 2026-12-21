//go:build fts5

package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sourceQueryConnector struct {
	base    driver.Driver
	dsn     string
	queries int
}

func (c *sourceQueryConnector) Driver() driver.Driver { return c.base }
func (c *sourceQueryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &sourceQueryConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), recorder: c}, nil
}

type sourceQueryConn struct {
	*sqlite3.SQLiteConn
	recorder *sourceQueryConnector
}

func (c *sourceQueryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.recorder.queries++
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

func TestSessionSourceRevisionBatchQueryCost(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	want, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	original := d.reader.Load()
	recorder := &sourceQueryConnector{base: original.Driver(), dsn: makeDSN(d.path, false)}
	reader := sql.OpenDB(recorder)
	reader.SetMaxOpenConns(1)
	d.reader.Store(reader)
	t.Cleanup(func() {
		d.reader.Store(original)
		require.NoError(t, reader.Close())
	})
	for _, count := range []int{3, sessionFingerprintBatchSize + 1} {
		ids := make([]string, count)
		for i := range ids {
			ids[i] = "source"
		}
		recorder.queries = 0
		revisions := map[string]string{}
		// Exercise the current per-session path until the batched API replaces it.
		if bulk, ok := any(d).(interface {
			SessionSourceRevisions(context.Context, []string) (map[string]string, error)
		}); ok {
			revisions, err = bulk.SessionSourceRevisions(ctx, ids)
			require.NoError(t, err)
		} else {
			for _, id := range ids {
				revision, found, err := d.SessionSourceRevision(ctx, id)
				require.NoError(t, err)
				if found {
					revisions[id] = revision
				}
			}
		}
		require.Equal(t, want, revisions["source"])
		chunks := (count + sessionFingerprintBatchSize - 1) / sessionFingerprintBatchSize
		assert.LessOrEqual(t, recorder.queries, chunks+2, "read archive and database identity once, and session revisions once per chunk")
	}
}
