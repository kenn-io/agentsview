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

type SqliteReadOptions struct {
	// Only archive copies that cannot change may skip SQLite locking and WAL reads.
	StableSnapshot bool
	// Prefer reading an existing WAL index without rewriting it.
	ReadOnlySharedMemory bool
	// Zero preserves the driver's busy timeout rather than overriding it.
	BusyTimeoutMS int
}

// LiveStoreBusyTimeoutMS is how long a read of the Copilot or Antigravity store
// waits for a lock the running application holds. It is a variable so tests of
// a locked store do not wait it out.
var LiveStoreBusyTimeoutMS = 3000

// SetLiveStoreBusyTimeoutForTest overrides LiveStoreBusyTimeoutMS and returns a
// function that restores it. Tests that call it must not run in parallel.
func SetLiveStoreBusyTimeoutForTest(ms int) (restore func()) {
	prev := LiveStoreBusyTimeoutMS
	LiveStoreBusyTimeoutMS = ms
	return func() { LiveStoreBusyTimeoutMS = prev }
}

// OpenSQLite shares source-database URI and read policies. Opening is
// lazy, as with sql.Open; callers retain ownership of queries and Close.
func OpenSQLite(path string, options SqliteReadOptions) (*sql.DB, error) {
	dsn := "file:" + SqliteURIPath(path) + "?mode=ro"
	if options.BusyTimeoutMS != 0 {
		dsn += "&_busy_timeout=" + strconv.Itoa(options.BusyTimeoutMS)
	}
	if options.StableSnapshot {
		return sql.Open("sqlite3", dsn+sqliteImmutableParam)
	}
	return sql.OpenDB(sqliteReadConnector{path: path, dsn: dsn, readOnlySharedMemory: options.ReadOnlySharedMemory}), nil
}

const sqliteImmutableParam = "&immutable=1"

// sqliteReadConnector opens a live source database read-only. A WAL database
// whose application has exited has no -wal or -shm file, and SQLite must
// create them to read it. Where the daemon cannot write beside the database,
// such as under a service manager's read-only home, that fails. Without WAL
// frames or a rollback journal the main file holds exactly the committed
// data, so the connector then opens it as immutable, which needs neither file.
type sqliteReadConnector struct {
	path, dsn            string
	readOnlySharedMemory bool
}

func (sqliteReadConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func sqliteOpenNeedsWrite(err error) bool {
	sqliteErr, _ := errors.AsType[sqlite3.Error](err)
	return sqliteErr.Code == sqlite3.ErrCantOpen || sqliteErr.Code == sqlite3.ErrReadonly
}

func (c sqliteReadConnector) Connect(context.Context) (driver.Conn, error) {
	// Even mode=ro can rewrite -shm and trigger file watchers. Fall back
	// to the normal open when SQLite needs to create the file.
	if c.readOnlySharedMemory {
		if conn, err := c.Driver().Open(c.dsn + "&readonly_shm=1"); !sqliteOpenNeedsWrite(err) {
			return conn, err
		}
	}
	// Open reads the schema, so it fails when SQLite cannot open the WAL files.
	conn, err := c.Driver().Open(c.dsn)
	// SQLite keeps these files beside the target of a symlink, except on
	// Windows, where they are beside the link.
	target, linkErr := filepath.EvalSymlinks(c.path)
	if !sqliteOpenNeedsWrite(err) || linkErr != nil {
		return conn, err
	}
	for _, path := range []string{c.path, target} {
		_, statErr := os.Stat(path + "-journal")
		if SqliteWALHasFrames(path+"-wal") || !errors.Is(statErr, os.ErrNotExist) {
			return conn, err
		}
	}
	return c.Driver().Open(c.dsn + sqliteImmutableParam)
}

// OpenSQLiteReadOnly opens another application's live SQLite database
// read-only with the given busy timeout. Callers own Close.
func OpenSQLiteReadOnly(path string, busyTimeoutMS int) (*sql.DB, error) {
	return OpenSQLite(path, SqliteReadOptions{BusyTimeoutMS: busyTimeoutMS})
}

// SqliteURIPath escapes a filesystem path for use in a SQLite file: URI.
// SQLite percent-decodes URI paths and stops parsing them at '?' or '#',
// and go-sqlite3 splits its driver parameters at the first '?', so these
// characters in a real path would open the wrong file or silently drop
// options such as mode=ro.
func SqliteURIPath(path string) string {
	return strings.NewReplacer(
		"%", "%25",
		"?", "%3F",
		"#", "%23",
	).Replace(path)
}
