package conversationdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

type readinessConnector struct {
	dsn   string
	match func(string, []driver.NamedValue) bool
	reads atomic.Int64
}

func (c *readinessConnector) Driver() driver.Driver { return db.ArchiveSQLiteDriver }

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
	if c.connector.match != nil && c.connector.match(query, args) {
		c.connector.reads.Add(1)
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

func TestVisibleExportChecksPendingBackfillOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)

	recorder := &readinessConnector{
		dsn: db.MakeDSN(d.Path(), true),
		match: func(_ string, args []driver.NamedValue) bool {
			return len(args) == 1 && args[0].Value == db.ConversationVisibleBackfillPendingKey
		},
	}
	reader := sql.OpenDB(recorder)
	original := d.SwapReaderForTest(reader)
	t.Cleanup(func() {
		d.SwapReaderForTest(original)
		assert.NoError(t, reader.Close())
	})
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, recorder.reads.Load())
}
