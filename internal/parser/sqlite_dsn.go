package parser

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/mattn/go-sqlite3"
)

// IsPermissionError reports whether err represents an OS permission denial
// (such as EPERM, EACCES, or Windows ERROR_ACCESS_DENIED), including SQLite
// open failures whose underlying SystemErrno is a permission error (such as
// macOS TCC blocking a Group Container).
func IsPermissionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		return isPermissionErrno(sqliteErr.SystemErrno)
	}
	if sqliteErrPtr, ok := errors.AsType[*sqlite3.Error](err); ok && sqliteErrPtr != nil {
		return isPermissionErrno(sqliteErrPtr.SystemErrno)
	}
	return false
}

func isPermissionErrno(errno syscall.Errno) bool {
	if errno == 0 {
		return false
	}
	return errors.Is(errno, os.ErrPermission) ||
		errno == syscall.EPERM ||
		errno == syscall.EACCES
}

type sqliteReadOptions struct {
	// Only archive copies that cannot change may skip SQLite locking and WAL reads.
	stableSnapshot bool
	// Zero preserves the driver's busy timeout rather than overriding it.
	busyTimeoutMS int
}

// openSQLiteReadOnly shares source-database URI and read policies. Opening is
// lazy, as with sql.Open; callers retain ownership of queries and Close.
func openSQLiteReadOnly(path string, options sqliteReadOptions) (*sql.DB, error) {
	dsn := "file:" + sqliteURIPath(path) + "?mode=ro"
	if options.busyTimeoutMS != 0 {
		dsn += "&_busy_timeout=" + strconv.Itoa(options.busyTimeoutMS)
	}
	if options.stableSnapshot {
		return sql.Open("sqlite3", dsn+sqliteImmutableParam)
	}
	return sql.OpenDB(sqliteReadConnector{path: path, dsn: dsn}), nil
}

const sqliteImmutableParam = "&immutable=1"

// sqliteReadConnector opens a live source database read-only. A WAL database
// whose application has exited has no -wal or -shm file, and SQLite must
// create them to read it. Where the daemon cannot write beside the database,
// such as under a service manager's read-only home, that fails. Without WAL
// frames or a rollback journal the main file holds exactly the committed
// data, so the connector then opens it as immutable, which needs neither file.
type sqliteReadConnector struct{ path, dsn string }

func (sqliteReadConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (c sqliteReadConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, openErr := c.Driver().Open(c.dsn)
	err := openErr
	if err == nil {
		err = probeSQLiteConn(ctx, conn)
	}
	if !sqliteNeedsWritableDir(err) ||
		sqliteWALHasFrames(c.path+"-wal") || sqliteJournalExists(c.path) {
		// The caller's first query reports a failed probe.
		return conn, openErr
	}
	if openErr == nil {
		if err := conn.Close(); err != nil {
			return nil, err
		}
	}
	return c.Driver().Open(c.dsn + sqliteImmutableParam)
}

// probeSQLiteConn reads the schema, which is the first point where SQLite
// opens the WAL files.
func probeSQLiteConn(ctx context.Context, conn driver.Conn) error {
	rows, err := conn.(driver.QueryerContext).QueryContext(ctx, "SELECT 1 FROM sqlite_master LIMIT 1", nil)
	if err != nil {
		return err
	}
	err = rows.Next(make([]driver.Value, 1))
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return errors.Join(err, rows.Close())
}

// sqliteNeedsWritableDir reports the errors SQLite returns when it cannot
// create or write a file beside the database.
func sqliteNeedsWritableDir(err error) bool {
	sqliteErr, ok := errors.AsType[sqlite3.Error](err)
	return ok && (sqliteErr.Code == sqlite3.ErrCantOpen || sqliteErr.Code == sqlite3.ErrReadonly)
}

// sqliteJournalExists reports a rollback journal, which means the main file
// may hold an unfinished transaction. Stat errors count as one.
func sqliteJournalExists(path string) bool {
	_, err := os.Stat(path + "-journal")
	return !errors.Is(err, os.ErrNotExist)
}

// OpenSQLiteReadOnly opens another application's live SQLite database
// read-only with the given busy timeout. Callers own Close.
func OpenSQLiteReadOnly(path string, busyTimeoutMS int) (*sql.DB, error) {
	return openSQLiteReadOnly(path, sqliteReadOptions{busyTimeoutMS: busyTimeoutMS})
}

// sqliteURIPath escapes a filesystem path for use in a SQLite file: URI.
// SQLite percent-decodes URI paths and stops parsing them at '?' or '#',
// and go-sqlite3 splits its driver parameters at the first '?', so these
// characters in a real path would open the wrong file or silently drop
// options such as mode=ro.
func sqliteURIPath(path string) string {
	return strings.NewReplacer(
		"%", "%25",
		"?", "%3F",
		"#", "%23",
	).Replace(path)
}
