package parser

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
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

// sqliteReadDriver reads the schema of each database it opens. That is the
// first point where SQLite opens the WAL files.
var sqliteReadDriver = &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
	_, err := conn.Exec("SELECT 1 FROM sqlite_master", nil)
	return err
}}

// sqliteReadConnector opens a live source database read-only. A WAL database
// whose application has exited has no -wal or -shm file, and SQLite must
// create them to read it. Where the daemon cannot write beside the database,
// such as under a service manager's read-only home, that fails. Without WAL
// frames or a rollback journal the main file holds exactly the committed
// data, so the connector then opens it as immutable, which needs neither file.
type sqliteReadConnector struct{ path, dsn string }

func (sqliteReadConnector) Driver() driver.Driver { return sqliteReadDriver }

func (c sqliteReadConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := sqliteReadDriver.Open(c.dsn)
	sqliteErr, _ := errors.AsType[sqlite3.Error](err)
	needsWrite := sqliteErr.Code == sqlite3.ErrCantOpen || sqliteErr.Code == sqlite3.ErrReadonly
	// SQLite keeps these files beside the target of a symlink.
	path, linkErr := filepath.EvalSymlinks(c.path)
	if !needsWrite || linkErr != nil || sqliteWALHasFrames(path+"-wal") {
		return conn, err
	}
	if _, statErr := os.Stat(path + "-journal"); !errors.Is(statErr, os.ErrNotExist) {
		return conn, err
	}
	return sqliteReadDriver.Open(c.dsn + sqliteImmutableParam)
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
