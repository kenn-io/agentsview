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
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/backup"

	"go.kenn.io/agentsview/internal/artifact"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/config"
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
	identity := filepath.Join(opts.DataDir, "telemetry-install-id")
	id, err := os.ReadFile(identity)
	if err == nil {
		err = config.ValidateInstallationID(strings.TrimSpace(string(id)))
	}
	if err != nil {
		return nil, fmt.Errorf("reading the installation identity, which a restored archive needs: %w", err)
	}
	repo, err := openOrInit(path)
	if err != nil {
		return nil, err
	}
	if err := checkLatest(ctx, repo); err != nil {
		return nil, err
	}
	extras := backup.ExtrasSpec{
		Dirs: []backup.ExtrasDirSpec{{Name: "assets"}},
		// Without its identity, a restored archive treats its own sessions as another computer's.
		Files: []backup.ExtrasFileSpec{{Path: identity, RecordAs: "telemetry-install-id"}},
	}
	for _, name := range []string{"telemetry-install-created", "telemetry-setup-finished"} {
		extras.Globs = append(extras.Globs, backup.ExtrasGlobSpec{Pattern: name})
	}
	return backup.Create(ctx, repo, app{}, backup.CreateOptions{
		DBPath:       opts.DBPath,
		SQLiteOpener: backup.SQLiteOpenFunc(openSQLite),
		DataDir:      opts.DataDir,
		Extras:       extras,
		CacheDir:     filepath.Join(opts.DataDir, "backup-cache"),
		Freezer:      &freezer{freeze: opts.Freeze, dbPath: opts.DBPath},
		Progress:     opts.Progress,
	})
}

// markerName tells an AgentsView repository from one that another application
// made with the same engine. Forgetting snapshots there would destroy them.
const markerName = "agentsview-backup"

func openOrInit(path string) (*backup.Repo, error) {
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// The marker alone is a repository whose creation was interrupted.
	if len(entries) == 0 || len(entries) == 1 && entries[0].Name() == markerName {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(path, markerName), nil, 0o600); err != nil {
			return nil, err
		}
		return backup.Init(path)
	}
	return open(path)
}

func open(path string) (*backup.Repo, error) {
	if _, err := os.Stat(filepath.Join(path, markerName)); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s is not a repository that agentsview backup created", path)
	} else if err != nil {
		return nil, err
	}
	return backup.Open(path)
}

// checkLatest refuses to build on a snapshot whose storage is missing. The new
// snapshot would share that storage and could not be restored either.
func checkLatest(ctx context.Context, repo *backup.Repo) error {
	latest, err := repo.LatestSnapshot()
	if err != nil || latest == nil {
		return err
	}
	result, err := backup.Verify(ctx, repo, app{}, backup.VerifyOptions{SnapshotID: latest.SnapshotID, Quick: true})
	if err != nil {
		return err
	}
	if len(result.Problems) > 0 {
		return fmt.Errorf("the latest snapshot %s is damaged (%s); back up to a new repository and keep this one for recovery",
			latest.SnapshotID, result.Problems[0].Detail)
	}
	return nil
}

type freezer struct {
	freeze  func(context.Context) (func(), error)
	dbPath  string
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
	// SQLite follows a symlink to the database and keeps the WAL beside the target.
	path, err := filepath.EvalSymlinks(f.dbPath)
	if err != nil {
		return err
	}
	info, err := os.Stat(path + "-wal")
	if err != nil {
		return fmt.Errorf("checking for writes during the backup start: %w", err)
	}
	if info.Size() > 0 {
		return errors.New("the archive changed while the backup was starting; run the backup again")
	}
	return nil
}

// List returns the snapshots from oldest to newest.
func List(path string) ([]*backup.Manifest, error) {
	repo, err := open(path)
	if err != nil {
		return nil, err
	}
	return repo.ListSnapshots()
}

// Verify reads back every stored block of one snapshot, or of the latest when
// snapshot is empty.
func Verify(ctx context.Context, path, snapshot string, progress func(backup.ProgressEvent)) (*backup.VerifyResult, error) {
	repo, err := open(path)
	if err != nil {
		return nil, err
	}
	return backup.Verify(ctx, repo, app{}, backup.VerifyOptions{SnapshotID: snapshot, Progress: progress})
}

// Restore writes one snapshot, or the latest when snapshot is empty, into a new
// directory. It always checks every page and the session counts against the
// snapshot. SQLite's own integrity check is optional, because it can take an
// hour or more on a large archive.
//
// It builds the directory under another name and renames it at the end, so an
// AgentsView that starts on the destination meanwhile cannot lose its writes.
func Restore(ctx context.Context, path, snapshot, target string, integrityCheck bool, progress func(backup.ProgressEvent)) (result *backup.RestoreResult, err error) {
	repo, err := open(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(target); err == nil {
		return nil, fmt.Errorf("%s already exists; restore needs a new directory", target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	scratch, err := os.MkdirTemp(filepath.Dir(target), ".agentsview-restore-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	staged := filepath.Join(scratch, "archive")
	result, err = backup.Restore(ctx, repo, app{}, backup.RestoreOptions{
		SnapshotID: snapshot, TargetDir: staged, SkipIntegrityCheck: !integrityCheck,
		SQLiteOpener: backup.SQLiteOpenFunc(openSQLite), Progress: progress,
	})
	if err != nil {
		return nil, err
	}
	if err := checkDataVersion(ctx, result.DBPath); err != nil {
		return nil, err
	}
	if err := atomicfile.RenameNoReplace(staged, target); err != nil {
		return nil, fmt.Errorf("moving the restored archive into place: %w", err)
	}
	result.DBPath = filepath.Join(target, app{}.DBFileName())
	return result, nil
}

func checkDataVersion(ctx context.Context, path string) error {
	conn, err := openSQLite(path, backup.SQLiteOpenOptions{Access: backup.SQLiteReadOnlyImmutable})
	if err != nil {
		return err
	}
	defer conn.Close()
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > db.CurrentDataVersion() {
		return errors.New("a newer AgentsView made this snapshot; update AgentsView, then restore it")
	}
	return nil
}

// Forget removes the named snapshots and the storage only they used. First it
// reads back the newest snapshot that stays, so that it cannot remove the last
// one that works.
func Forget(ctx context.Context, path string, snapshots []string, progress func(backup.ProgressEvent)) (*backup.PruneResult, error) {
	repo, err := open(path)
	if err != nil {
		return nil, err
	}
	kept, err := newestKept(repo, snapshots)
	if err != nil {
		return nil, err
	}
	verified, err := backup.Verify(ctx, repo, app{}, backup.VerifyOptions{SnapshotID: kept, Progress: progress})
	if err != nil {
		return nil, err
	}
	if len(verified.Problems) > 0 {
		return nil, fmt.Errorf("nothing was deleted: snapshot %s, which would stay, is damaged (%s)", kept, verified.Problems[0].Detail)
	}
	result, err := backup.Forget(ctx, repo, backup.ForgetOptions{
		SnapshotIDs: snapshots,
		// Verify could not hold this lock, so another command may have run since.
		Precondition: func() error {
			_, err := repo.LoadManifest(kept)
			return err
		},
	})
	if err != nil {
		if result != nil && len(result.Forgotten) > 0 {
			return nil, fmt.Errorf("deleted only %s: %w", strings.Join(result.Forgotten, ", "), err)
		}
		return nil, err
	}
	pruned, err := backup.Prune(ctx, repo, app{}, backup.PruneOptions{Progress: progress})
	if err != nil {
		return nil, fmt.Errorf("deleted %d snapshot(s), but could not free all their storage: %w", len(result.Forgotten), err)
	}
	return pruned, nil
}

func newestKept(repo *backup.Repo, forget []string) (string, error) {
	manifests, err := repo.ListSnapshots()
	if err != nil {
		return "", err
	}
	for _, m := range slices.Backward(manifests) {
		if !slices.Contains(forget, m.SnapshotID) {
			return m.SnapshotID, nil
		}
	}
	return "", backup.ErrLastSnapshot
}
