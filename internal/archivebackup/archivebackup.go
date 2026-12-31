// Package archivebackup backs up the SQLite archive of a running AgentsView to
// an incremental snapshot repository, and restores it.
package archivebackup

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	"go.kenn.io/kit/backup"

	"go.kenn.io/agentsview/internal/artifact"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/db"
)

// Stats counts what a snapshot holds. Restore proves the restored database
// against the counts recorded at backup time.
type Stats struct {
	Sessions int64 `json:"sessions"`
	Messages int64 `json:"messages"`
}

// ParseStats reads the counts of a listed snapshot.
func ParseStats(m *backup.Manifest) (Stats, error) {
	var stats Stats
	err := json.Unmarshal(m.Stats, &stats)
	return stats, err
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readStats(ctx context.Context, q rowQuerier) ([]byte, error) {
	var stats Stats
	err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sessions),
		(SELECT value FROM stats WHERE key = 'message_count')`).Scan(&stats.Sessions, &stats.Messages)
	if err != nil {
		return nil, fmt.Errorf("counting archived sessions: %w", err)
	}
	return json.Marshal(stats)
}

type app struct{}

func (app) FrozenView(s *backup.FrozenSession) backup.FrozenView { return frozenView{s} }
func (app) DBFileName() string                                   { return "sessions.db" }

// ContentDirName is unused: image files are few, so they travel as extras.
func (app) ContentDirName() string    { return "content" }
func (app) PackFileExtension() string { return ".avpack" }
func (app) RestoredContentPaths(context.Context, *sql.DB) (map[string][]string, error) {
	return nil, nil
}

func (app) RestoredStats(ctx context.Context, conn *sql.DB) (jsontext.Value, error) {
	return readStats(ctx, conn)
}
func (app) CheckManifest(*backup.Manifest) []string { return nil }
func (app) ExcludedPaths() []string {
	return []string{"config.toml", "vectors.db", "artifacts", "remote-mirrors"}
}
func (app) Version() string { return buildinfo.Version }

type frozenView struct{ session *backup.FrozenSession }

func (v frozenView) ContentInfo(context.Context) (*backup.ContentInfo, error) {
	return &backup.ContentInfo{}, nil
}

func (v frozenView) Stats(ctx context.Context) (jsontext.Value, error) {
	return readStats(ctx, v.session.Tx())
}

// openSQLite uses the archive's driver, because the schema names functions and
// tokenizers that only it registers.
func openSQLite(path string, opts backup.SQLiteOpenOptions) (*sql.DB, error) {
	params := url.Values{}
	switch opts.Access {
	case backup.SQLiteReadWriteExisting:
		params.Set("mode", "rw")
	case backup.SQLiteReadOnlyImmutable:
		params.Set("mode", "ro")
		params.Set("immutable", "1")
	default:
		return nil, fmt.Errorf("unsupported SQLite access mode %d", opts.Access)
	}
	if opts.BusyTimeout > 0 {
		params.Set("_busy_timeout", strconv.FormatInt(opts.BusyTimeout.Milliseconds(), 10))
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + params.Encode()
	return sql.Open(db.SQLiteArchiveDriverName, dsn)
}

// CreateOptions selects the archive to back up.
type CreateOptions struct {
	DataDir string
	DBPath  string
	// Freeze holds back writes until release runs.
	Freeze   func(context.Context) (release func(), err error)
	Progress func(backup.ProgressEvent)
}

// Create adds a snapshot to the repository, creating the repository on first
// use. Call it only from a process that has not opened the archive: it closes a
// plain file handle on the database, which drops the POSIX locks SQLite holds
// for that file in the same process.
func Create(ctx context.Context, path string, opts CreateOptions) (*backup.Manifest, error) {
	overlap, err := artifact.PathsOverlap(opts.DataDir, path)
	if err != nil {
		return nil, err
	}
	if overlap {
		return nil, errors.New("the backup repository must be outside the AgentsView data directory")
	}
	repo, err := openOrInit(path)
	if err != nil {
		return nil, err
	}
	extras := backup.ExtrasSpec{Dirs: []backup.ExtrasDirSpec{{Name: "assets"}}}
	for _, name := range []string{"telemetry-install-id", "telemetry-install-created", "telemetry-setup-finished"} {
		extras.Globs = append(extras.Globs, backup.ExtrasGlobSpec{Pattern: name})
	}
	return backup.Create(ctx, repo, app{}, backup.CreateOptions{
		DBPath:       opts.DBPath,
		SQLiteOpener: backup.SQLiteOpenFunc(openSQLite),
		DataDir:      opts.DataDir,
		Extras:       extras,
		CacheDir:     filepath.Join(opts.DataDir, "backup-cache"),
		Freezer:      &freezer{freeze: opts.Freeze, wal: opts.DBPath + "-wal"},
		Progress:     opts.Progress,
	})
}

func openOrInit(path string) (*backup.Repo, error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(entries) == 0 {
		return backup.Init(path)
	}
	if err != nil {
		return nil, err
	}
	return backup.Open(path)
}

type freezer struct {
	freeze  func(context.Context) (func(), error)
	wal     string
	release func()
}

func (f *freezer) Begin(ctx context.Context) error {
	release, err := f.freeze(ctx)
	f.release = release
	return err
}

// End refuses the snapshot if anything reached the WAL during the freeze. The
// backup reads the database file alone, so such a write would be missing from
// it. This also catches a freeze that ended early.
func (f *freezer) End(context.Context) error {
	defer f.release()
	info, err := os.Stat(f.wal)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Size() > 0 {
		return errors.New("the archive changed while the backup was starting; run the backup again")
	}
	return nil
}

// List returns the snapshots from oldest to newest.
func List(path string) ([]*backup.Manifest, error) {
	repo, err := backup.Open(path)
	if err != nil {
		return nil, err
	}
	return repo.ListSnapshots()
}

// Verify reads back every stored block of one snapshot, or of the latest when
// snapshot is empty.
func Verify(ctx context.Context, path, snapshot string, progress func(backup.ProgressEvent)) (*backup.VerifyResult, error) {
	repo, err := backup.Open(path)
	if err != nil {
		return nil, err
	}
	return backup.Verify(ctx, repo, app{}, backup.VerifyOptions{SnapshotID: snapshot, Progress: progress})
}

// Restore writes one snapshot, or the latest when snapshot is empty, into a new
// or empty directory. It always checks every page and the session counts against
// the snapshot. SQLite's own integrity check is optional, because it can take
// an hour or more on a large archive.
func Restore(ctx context.Context, path, snapshot, target string, integrityCheck bool, progress func(backup.ProgressEvent)) (*backup.RestoreResult, error) {
	repo, err := backup.Open(path)
	if err != nil {
		return nil, err
	}
	return backup.Restore(ctx, repo, app{}, backup.RestoreOptions{
		SnapshotID: snapshot, TargetDir: target, SkipIntegrityCheck: !integrityCheck,
		SQLiteOpener: backup.SQLiteOpenFunc(openSQLite), Progress: progress,
	})
}

// Forget removes the named snapshots and the storage only they used.
func Forget(ctx context.Context, path string, snapshots []string, progress func(backup.ProgressEvent)) (*backup.PruneResult, error) {
	repo, err := backup.Open(path)
	if err != nil {
		return nil, err
	}
	if _, err := backup.Forget(ctx, repo, backup.ForgetOptions{SnapshotIDs: snapshots}); err != nil {
		return nil, err
	}
	return backup.Prune(ctx, repo, app{}, backup.PruneOptions{Progress: progress})
}
