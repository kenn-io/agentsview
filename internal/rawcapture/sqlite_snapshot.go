package rawcapture

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
)

const (
	sqliteBackupTimeout    = 5 * time.Minute
	sqliteBackupRetryDelay = 25 * time.Millisecond
)

func (c *Capturer) snapshotSQLitePlan(
	ctx context.Context,
	plan parser.RawCapturePlan,
	source *sql.Conn,
	maxBytes int64,
) (parser.RawCapturePlan, func() error, error) {
	snapshotPath := plan.SnapshotPath
	if snapshotPath == "" && len(plan.Entries) == 1 {
		snapshotPath = plan.Entries[0].Path
	}
	if snapshotPath == "" {
		return parser.RawCapturePlan{}, nil, ErrUnsupportedSnapshot
	}
	temporary, err := os.MkdirTemp(c.store.CaptureTempDir(), "sqlite-")
	if err != nil {
		return parser.RawCapturePlan{}, nil, fmt.Errorf("rawcapture: create SQLite snapshot directory: %w", err)
	}
	cleanup := func() error {
		if err := c.files.removeAll(temporary); err != nil {
			return fmt.Errorf("rawcapture: remove SQLite snapshot: %w", err)
		}
		return nil
	}
	destination := filepath.Join(temporary, "snapshot.db")
	backupCtx, cancel := context.WithTimeout(ctx, sqliteBackupTimeout)
	defer cancel()
	if err := c.sqliteBackup(
		backupCtx, source, destination, maxBytes,
	); err != nil {
		return parser.RawCapturePlan{}, nil, errors.Join(err, cleanup())
	}
	if plan.SnapshotPath != "" {
		if err := standaloneSQLiteSnapshot(ctx, destination); err != nil {
			return parser.RawCapturePlan{}, nil, errors.Join(err, cleanup())
		}
	}
	plan.Entries = append([]parser.RawCaptureEntry(nil), plan.Entries...)
	plan.SidecarRoots = append(append([]string(nil), plan.SidecarRoots...), temporary)
	for i := range plan.Entries {
		if plan.Entries[i].Path == snapshotPath {
			plan.Entries[i].LocalPath = destination
		}
	}
	return plan, cleanup, nil
}

type sqliteSnapshotSource struct {
	database         *sql.DB
	connection       *sql.Conn
	transaction      *sql.Tx
	pathPin          *os.File
	path             string
	expectedInfo     os.FileInfo
	expectedIdentity string
}

func openSQLiteSnapshotSource(
	ctx context.Context,
	sourcePath string,
	expected os.FileInfo,
) (*sqliteSnapshotSource, error) {
	pathPin, err := pinSQLiteSnapshotPath(sourcePath, expected)
	if err != nil {
		if errors.Is(err, ErrSourceChanged) || errors.Is(err, os.ErrNotExist) {
			return nil, ErrSourceChanged
		}
		return nil, fmt.Errorf("rawcapture: pin SQLite source: %w", err)
	}
	pinInfo, err := pathPin.Stat()
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("rawcapture: inspect pinned SQLite source: %w", err),
			pathPin.Close(),
		)
	}
	expectedIdentity := stableFileIdentity(pathPin, pinInfo)
	if expectedIdentity == "" {
		return nil, errors.Join(ErrSourceChanged, pathPin.Close())
	}
	pathInfo, err := os.Stat(sourcePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(ErrSourceChanged, pathPin.Close())
		}
		return nil, errors.Join(
			fmt.Errorf("rawcapture: inspect SQLite source: %w", err),
			pathPin.Close(),
		)
	}
	if expected == nil || !pathInfo.Mode().IsRegular() ||
		!os.SameFile(expected, pathInfo) {
		return nil, errors.Join(ErrSourceChanged, pathPin.Close())
	}
	database, err := sql.Open(
		sqliteSnapshotDriverName, sqliteSnapshotDSN(sourcePath, true),
	)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("rawcapture: open SQLite source: %w", err), pathPin.Close(),
		)
	}
	connection, err := database.Conn(ctx)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("rawcapture: connect SQLite source: %w", sqliteSchemaError(pathPin, err)),
			database.Close(), pathPin.Close(),
		)
	}
	source := &sqliteSnapshotSource{
		database: database, connection: connection, pathPin: pathPin,
		path: sourcePath, expectedInfo: expected, expectedIdentity: expectedIdentity,
	}
	actualPath, err := sqliteSnapshotMainPath(ctx, connection)
	if err != nil {
		return nil, errors.Join(err, source.Close())
	}
	if !sameSQLiteSnapshotPath(actualPath, sourcePath) {
		return nil, errors.Join(ErrSourceChanged, source.Close())
	}
	if err := source.verifyCurrent(); err != nil {
		return nil, errors.Join(err, source.Close())
	}
	// Keep one read view across backup steps. Otherwise a busy WAL writer can
	// restart the backup after every commit until its deadline expires.
	source.transaction, err = connection.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, errors.Join(err, source.Close())
	}
	var tables int
	if err := source.transaction.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&tables); err != nil {
		return nil, errors.Join(sqliteSchemaError(pathPin, err), source.Close())
	}
	return source, nil
}

// Drivers may load the schema on connect or on the first schema query.
// SQLite gives unsupported formats the generic SQLITE_ERROR code.
var errUnsupportedSQLiteSchema = errors.New("rawcapture: unsupported SQLite schema format")

func sqliteSchemaError(file *os.File, err error) error {
	var header [48]byte
	if _, readErr := file.ReadAt(header[:], 0); readErr == nil && string(header[:16]) == "SQLite format 3\x00" && binary.BigEndian.Uint32(header[44:]) > 4 {
		return errors.Join(errUnsupportedSQLiteSchema, err)
	}
	return err
}

func (s *sqliteSnapshotSource) verifyCurrent() error {
	pathInfo, err := os.Stat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrSourceChanged
		}
		return fmt.Errorf("rawcapture: inspect SQLite source: %w", err)
	}
	if !pathInfo.Mode().IsRegular() ||
		!os.SameFile(s.expectedInfo, pathInfo) {
		return ErrSourceChanged
	}
	identity, err := sqliteSnapshotConnectionIdentity(s.connection)
	if err != nil {
		return err
	}
	if identity == "" || identity != s.expectedIdentity {
		return ErrSourceChanged
	}
	return nil
}

func (s *sqliteSnapshotSource) Close() error {
	if s == nil {
		return nil
	}
	var rollbackErr error
	if s.transaction != nil {
		rollbackErr = s.transaction.Rollback()
		if errors.Is(rollbackErr, sql.ErrTxDone) {
			rollbackErr = nil
		}
	}
	return errors.Join(rollbackErr, s.connection.Close(), s.database.Close(), s.pathPin.Close())
}

func pinSQLiteSnapshotPath(path string, expected os.FileInfo) (*os.File, error) {
	// Keep an independently opened path handle until the SQLite connection
	// closes. In particular, Windows opens this handle without delete sharing,
	// so the name cannot be replaced in the interval before SQLite opens it.
	pin, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := pin.Stat()
	if err != nil {
		return nil, errors.Join(err, pin.Close())
	}
	if expected == nil || !info.Mode().IsRegular() ||
		!os.SameFile(expected, info) {
		return nil, errors.Join(ErrSourceChanged, pin.Close())
	}
	return pin, nil
}

func sqliteSnapshotMainPath(ctx context.Context, connection *sql.Conn) (string, error) {
	rows, err := connection.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return "", fmt.Errorf("rawcapture: inspect SQLite source path: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sequence int
		var name, path string
		if err := rows.Scan(&sequence, &name, &path); err != nil {
			return "", fmt.Errorf("rawcapture: inspect SQLite source path: %w", err)
		}
		if name == "main" && path != "" {
			return path, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("rawcapture: inspect SQLite source path: %w", err)
	}
	return "", ErrSourceChanged
}

func sameSQLiteSnapshotPath(actual, expected string) bool {
	actual, err := filepath.EvalSymlinks(actual)
	if err != nil {
		return false
	}
	expected, err = filepath.EvalSymlinks(expected)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(filepath.Clean(expected), filepath.Clean(actual))
	return err == nil && relative == "."
}

func sqliteOnlineBackupSize(ctx context.Context, source *sql.Conn) (int64, error) {
	var pages, pageBytes int64
	if err := source.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return 0, fmt.Errorf("rawcapture: read SQLite page count: %w", err)
	}
	if err := source.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageBytes); err != nil {
		return 0, fmt.Errorf("rawcapture: read SQLite page size: %w", err)
	}
	if pages < 0 || pageBytes < 0 || (pages != 0 && pageBytes > math.MaxInt64/pages) {
		return math.MaxInt64, nil
	}
	return pages * pageBytes, nil
}

func runSQLiteBackup(
	ctx context.Context,
	pageBytes int64,
	maxBytes int64,
	step func() (bool, error),
	remaining func() int,
	pageCount func() int,
) error {
	previousRemaining := -1
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		done, err := step()
		if err != nil {
			return err
		}
		if err := sqliteBackupSizeError(int64(pageCount()), pageBytes, maxBytes); err != nil {
			return err
		}
		if done {
			return nil
		}
		currentRemaining := remaining()
		if currentRemaining == previousRemaining {
			timer := time.NewTimer(sqliteBackupRetryDelay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return ctx.Err()
			case <-timer.C:
			}
		}
		previousRemaining = currentRemaining
	}
}

func sqliteBackupSizeError(pages, pageBytes, maxBytes int64) error {
	if pages < 0 || pageBytes < 0 || pages != 0 && pageBytes > math.MaxInt64/pages ||
		pages*pageBytes > maxBytes {
		return rawcheckpoint.ErrOutboxFull
	}
	return nil
}

// SnapshotSQLite makes a standalone online backup without the upload spool.
// The caller owns a private destination directory. Existing files are refused.
func SnapshotSQLite(ctx context.Context, sourcePath, destination string, expected os.FileInfo) (retErr error) {
	info, err := os.Lstat(sourcePath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("SQLite source must be a regular file")
	}
	source, err := openSQLiteSnapshotSource(ctx, sourcePath, expected)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, source.Close()) }()
	f, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = os.Remove(destination)
		}
	}()
	if err := sqliteOnlineBackup(ctx, source.connection, destination, math.MaxInt64); err != nil {
		return err
	}
	if err := standaloneSQLiteSnapshot(ctx, destination); err != nil {
		return err
	}
	return source.verifyCurrent()
}

// Reserve the online backup, companion contents, and their capture metadata.
func sqliteArchiveReservationBytes(databaseBytes, companionBytes int64, entries int) int64 {
	metadata := rawcheckpoint.CaptureMetadataCharge(entries, entries)
	if databaseBytes > math.MaxInt64-companionBytes || databaseBytes+companionBytes > math.MaxInt64-metadata {
		return math.MaxInt64
	}
	return databaseBytes + companionBytes + metadata
}

// A WAL-mode header can require creating coordination files even for a
// read-only reader. Backups have no WAL, so finish them before making the
// materialized archive read-only.
func standaloneSQLiteSnapshot(ctx context.Context, destination string) error {
	standalone, err := sql.Open(sqliteSnapshotDriverName, sqliteSnapshotDSN(destination, false))
	if err != nil {
		return err
	}
	_, err = standalone.ExecContext(ctx, "PRAGMA journal_mode=DELETE")
	return errors.Join(err, standalone.Close())
}

// Online backup copies even malformed pages. Walk the parser's query
// in the same read transaction so SQLite decodes each step payload.
func readAntigravitySteps(ctx context.Context, source *sql.Conn) error {
	rows, err := source.QueryContext(ctx, `SELECT idx, step_type, step_payload FROM steps ORDER BY idx`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		// Next reads all three columns; no need to retain them.
	}
	return rows.Err()
}
