package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type readinessConnector struct {
	dsn   string
	reads atomic.Int64
}

func (c *readinessConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (c *readinessConnector) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &readinessConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), connector: c}, nil
}

type readinessConn struct {
	*sqlite3.SQLiteConn
	connector *readinessConnector
}

func (c *readinessConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) == 1 && args[0].Value == conversationVisibleBackfillPendingKey {
		c.connector.reads.Add(1)
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

func TestVisibleExportChecksPendingBackfillOnce(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO archive_metadata(key, value) VALUES (?, '1')`, conversationVisibleBackfillPendingKey)
	require.NoError(t, err)

	recorder := &readinessConnector{dsn: makeDSN(d.Path(), true)}
	reader := sql.OpenDB(recorder)
	original := d.reader.Swap(reader)
	t.Cleanup(func() {
		d.reader.Store(original)
		assert.NoError(t, reader.Close())
	})
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, recorder.reads.Load())
}
