package coretest

import (
	"context"
	"database/sql/driver"
	"sync/atomic"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/db"
)

type ReadinessConn struct {
	*sqlite3.SQLiteConn
	Connector *ReadinessConnector
}

func (c *ReadinessConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.Connector.Match != nil && c.Connector.Match(query, args) {
		c.Connector.Reads.Add(1)
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

type ReadinessConnector struct {
	Dsn   string
	Match func(string, []driver.NamedValue) bool
	Reads atomic.Int64
}

func (c *ReadinessConnector) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.Dsn)
	if err != nil {
		return nil, err
	}
	return &ReadinessConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), Connector: c}, nil
}

func (c *ReadinessConnector) Driver() driver.Driver { return db.ArchiveSQLiteDriver }
