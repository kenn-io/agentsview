package parser

import (
	"database/sql"
	"errors"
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
	if options.stableSnapshot {
		dsn += "&immutable=1"
	}
	if options.busyTimeoutMS != 0 {
		dsn += "&_busy_timeout=" + strconv.Itoa(options.busyTimeoutMS)
	}
	return sql.Open("sqlite3", dsn)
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
