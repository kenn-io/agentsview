// Package archivebackup backs up the SQLite archive of a running AgentsView to
// an incremental snapshot repository, and restores it.
package archivebackup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/pack"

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
		COALESCE((SELECT value FROM stats WHERE key = 'message_count'), 0)`).Scan(&stats.Sessions, &stats.Messages)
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

// OmittedTables leaves out the search indexes, which AgentsView can rebuild.
// They make up most of the changes in an archive.
func (v frozenView) OmittedTables(ctx context.Context) ([]string, error) {
	return db.SearchIndexTables(ctx, v.session.Tx())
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
	// Later backups clean up in the data directory, so a repository that is there
	// under another name would be lost.
	path, err := realPath(path)
	if err != nil {
		return nil, err
	}
	dataDir, err := realPath(opts.DataDir)
	if err != nil {
		return nil, err
	}
	overlap, err := artifact.PathsOverlap(dataDir, path)
	if err != nil {
		return nil, err
	}
	if overlap {
		return nil, errors.New("the backup repository must be outside the AgentsView data directory")
	}
	id, err := os.ReadFile(filepath.Join(opts.DataDir, identityName))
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
	if err := checkStorage(repo); err != nil {
		return nil, err
	}
	if err := checkLatest(ctx, repo); err != nil {
		return nil, err
	}
	cache := filepath.Join(opts.DataDir, "backup-cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	removeOldFileSets(cache)
	files, err := os.MkdirTemp(cache, fileSetPrefix)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(files)
	return backup.Create(ctx, repo, app{}, backup.CreateOptions{
		DBPath:       opts.DBPath,
		SQLiteOpener: backup.SQLiteOpenFunc(openSQLite),
		DataDir:      files,
		// The files beside the database are collected in one directory by collectFiles.
		Extras: backup.ExtrasSpec{
			Dirs:  []backup.ExtrasDirSpec{{Name: "assets"}},
			Files: []backup.ExtrasFileSpec{{Path: filepath.Join(files, identityName), RecordAs: identityName}},
			Globs: []backup.ExtrasGlobSpec{{Pattern: "telemetry-install-created"}, {Pattern: "telemetry-setup-finished"}},
		},
		CacheDir: cache,
		Freezer: &freezer{freeze: opts.Freeze, dbPath: opts.DBPath, collect: func() (func() error, error) {
			return collectFiles(opts.DataDir, files)
		}},
		Progress: opts.Progress,
	})
}

const (
	identityName  = "telemetry-install-id"
	fileSetPrefix = "files-"
)

// collectFiles links the files that belong to the pinned database into one
// directory. AgentsView can remove an image, or be writing one, while the
// backup reads the database for minutes. Some external drives have no hard
// links. Copying takes longer, so later does it once AgentsView runs again.
func collectFiles(dataDir, files string) (later func() error, err error) {
	// The engine pins the database again if its file was replaced meanwhile.
	if err := os.RemoveAll(files); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(files, "assets"), 0o700); err != nil {
		return nil, err
	}
	var unlinked []string
	link := func(name string) error {
		err := os.Link(filepath.Join(dataDir, name), filepath.Join(files, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrExist) {
			unlinked = append(unlinked, name)
			return nil
		}
		return err
	}
	for _, name := range []string{identityName, "telemetry-install-created", "telemetry-setup-finished"} {
		if err := link(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := linkImages(filepath.Join(dataDir, "assets"), link); err != nil {
		return nil, err
	}
	slices.Sort(unlinked)
	return func() error {
		for _, name := range slices.Compact(unlinked) {
			if err := copyNew(filepath.Join(dataDir, name), filepath.Join(files, name)); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// linkImages lists the directory again when an image disappears from under it.
// AgentsView leaves a marker for an image that it removed to save space, and
// the restored archive needs that marker.
func linkImages(dir string, link func(name string) error) error {
	for range 5 {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		disappeared := false
		for _, entry := range entries {
			// An image has a .tmp- name until all of it is written.
			if !entry.Type().IsRegular() || strings.Contains(entry.Name(), ".tmp-") {
				continue
			}
			err := link(filepath.Join("assets", entry.Name()))
			if errors.Is(err, os.ErrNotExist) {
				disappeared = true
			} else if err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		if !disappeared {
			return nil
		}
	}
	return errors.New("AgentsView is removing images; run the backup again")
}

// copyNew never writes to an existing target, which could be a link to the
// live file.
func copyNew(source, target string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("a saved file was removed while the backup was starting; run the backup again: %w", err)
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// removeOldFileSets clears what a killed backup left. Its links would keep the
// space of removed images in use.
func removeOldFileSets(cache string) {
	entries, err := os.ReadDir(cache)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && strings.HasPrefix(entry.Name(), fileSetPrefix) && time.Since(info.ModTime()) > 48*time.Hour {
			_ = os.RemoveAll(filepath.Join(cache, entry.Name()))
		}
	}
}

// The marker tells an AgentsView repository from one that another application
// made with the same engine. Forgetting snapshots there would destroy them.
const (
	markerName    = "agentsview-backup"
	markerContent = "This directory is a repository of agentsview backup.\n"
)

func openOrInit(path string) (*backup.Repo, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	entries = slices.DeleteFunc(entries, isUnfinishedMarker)
	if len(entries) == 0 {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		marker := filepath.Join(path, markerName)
		if err := atomicfile.WriteNew(marker, []byte(markerContent)); err != nil {
			return nil, err
		}
		return backup.Init(path)
	}
	if err := checkMarker(path); err != nil {
		return nil, err
	}
	interrupted, err := holdsOnlyMarker(path)
	if err != nil {
		return nil, err
	}
	if interrupted {
		return backup.Init(path)
	}
	return backup.Open(path)
}

// isUnfinishedMarker recognizes what a stop while writing the marker leaves.
func isUnfinishedMarker(entry fs.DirEntry) bool {
	return entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "."+markerName+".tmp-")
}

// holdsOnlyMarker reports a repository whose creation stopped before the engine
// wrote its configuration. It can hold empty directories.
func holdsOnlyMarker(path string) (bool, error) {
	only := true
	err := filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// The engine clears unfinished files from staging itself.
		if name == filepath.Join(path, "staging") {
			return fs.SkipDir
		}
		if !entry.IsDir() && name != filepath.Join(path, markerName) && !isUnfinishedMarker(entry) {
			only = false
			return fs.SkipAll
		}
		return nil
	})
	return only, err
}

func checkMarker(path string) error {
	marker := filepath.Join(path, markerName)
	info, err := os.Lstat(marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && info.Mode().IsRegular() && info.Size() == int64(len(markerContent)) {
		content, err := os.ReadFile(marker)
		if err != nil {
			return err
		}
		if string(content) == markerContent {
			return nil
		}
	}
	return fmt.Errorf("%s is not a repository that agentsview backup created", path)
}

func open(path string) (*backup.Repo, error) {
	if err := checkMarker(path); err != nil {
		return nil, err
	}
	return backup.Open(path)
}

// checkStorage refuses to build on a repository with missing storage. The new
// snapshot shares what any earlier one stored, so it could not be restored.
func checkStorage(repo *backup.Repo) error {
	blobs, err := repo.LoadBlobIndex()
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, blob := range blobs {
		if seen[blob.PackID] {
			continue
		}
		seen[blob.PackID] = true
		// Opening a pack also checks that its end is there, which an incomplete
		// copy of the repository lacks.
		reader, err := pack.OpenReader(repo.Path("packs", blob.PackID[:2], blob.PackID+app{}.PackFileExtension()), nil)
		if err == nil {
			err = reader.Close()
		}
		if err != nil {
			return fmt.Errorf("the repository is damaged; back up to a new one and keep this one for recovery: %w", err)
		}
	}
	return nil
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
	freeze func(context.Context) (func(), error)
	dbPath string
	// collect runs once the database view is pinned, before AgentsView can
	// remove files that the view names. Later it copies what it could not link.
	collect func() (later func() error, err error)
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
	later, err := f.collect()
	if err == nil {
		err = f.checkUnchanged()
	}
	f.release()
	if err != nil {
		return err
	}
	return later()
}

func (f *freezer) checkUnchanged() error {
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
// snapshot. SQLite's own integrity check is optional, because it can take long on
// a large archive. AgentsView rebuilds the search indexes when it opens the result.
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
	// A later backup clears the repository's working directories.
	target, err = realPath(target)
	if err != nil {
		return nil, err
	}
	root, err := realPath(repo.Root())
	if err != nil {
		return nil, err
	}
	if overlap, err := artifact.PathsOverlap(root, target); err != nil {
		return nil, err
	} else if overlap {
		return nil, errors.New("the restored archive must be outside the backup repository")
	}
	scratch, err := os.MkdirTemp(filepath.Dir(target), ".agentsview-restore-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	staged := filepath.Join(scratch, "archive")
	result, err = backup.Restore(ctx, repo, app{}, backup.RestoreOptions{
		SnapshotID: snapshot, TargetDir: staged, SkipIntegrityCheck: true, AllowOmittedTables: true,
		SQLiteOpener: backup.SQLiteOpenFunc(openSQLite), Progress: progress,
	})
	if err != nil {
		return nil, err
	}
	if err := checkDataVersion(ctx, result.DBPath); err != nil {
		return nil, err
	}
	report := func(stage backup.ProgressStage, final bool) {
		if progress != nil {
			progress(backup.ProgressEvent{Stage: stage, Final: final})
		}
	}
	// A snapshot without omitted tables is already an exact copy.
	if len(result.OmittedTables) > 0 {
		if err := finishDatabase(ctx, result, report); err != nil {
			return nil, err
		}
	}
	if integrityCheck {
		report(backup.ProgressStageIntegrityCheck, false)
		if err := checkIntegrity(ctx, result.DBPath); err != nil {
			return nil, err
		}
		result.DatabaseIntegrityChecked = true
		report(backup.ProgressStageIntegrityCheck, true)
	}
	if err := keepImageText(ctx, staged, result.DBPath); err != nil {
		return nil, err
	}
	if err := atomicfile.RenameNoReplace(staged, target); err != nil {
		return nil, fmt.Errorf("moving the restored archive into place: %w", err)
	}
	if err := atomicfile.SyncDir(filepath.Dir(target)); err != nil {
		return nil, fmt.Errorf("the archive was restored, but the disk did not confirm it: %w", err)
	}
	result.DBPath = filepath.Join(target, app{}.DBFileName())
	return result, nil
}

// finishDatabase replaces the restored database, which has blank pages in place
// of the search indexes, with a copy that has neither.
func finishDatabase(ctx context.Context, restored *backup.RestoreResult, report func(stage backup.ProgressStage, final bool)) error {
	want, err := databaseStats(ctx, restored.DBPath)
	if err != nil {
		return err
	}
	compact := restored.DBPath + ".compact"
	source, err := openSQLite(restored.DBPath, backup.SQLiteOpenOptions{Access: backup.SQLiteReadWriteExisting})
	if err != nil {
		return err
	}
	source.SetMaxOpenConns(1)
	report(StageCompact, false)
	err = db.CopyWithoutSearchIndexes(ctx, source, restored.OmittedTables, compact)
	if err = errors.Join(err, source.Close()); err != nil {
		return err
	}
	report(StageCompact, true)
	got, err := databaseStats(ctx, compact)
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("the restored archive holds %s, but the snapshot holds %s", got, want)
	}
	if err := useWAL(ctx, compact); err != nil {
		return err
	}
	// Opening the old file for writing can leave these beside it.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(restored.DBPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	f, err := os.OpenFile(compact, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Chmod(0o600), f.Sync(), f.Close()); err != nil {
		return err
	}
	info, err := os.Stat(compact)
	if err != nil {
		return err
	}
	restored.DBBytes = info.Size()
	if err := atomicfile.Replace(compact, restored.DBPath); err != nil {
		return err
	}
	return atomicfile.SyncDir(filepath.Dir(restored.DBPath))
}

// useWAL gives a copied database the journal mode of a live archive, which a
// backup needs.
func useWAL(ctx context.Context, path string) error {
	conn, err := openSQLite(path, backup.SQLiteOpenOptions{Access: backup.SQLiteReadWriteExisting})
	if err != nil {
		return err
	}
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(ctx, "PRAGMA journal_mode = WAL")
	return errors.Join(err, conn.Close())
}

// keepImageText saves a paused image-text setting for an archive that holds text
// read from screenshots. A snapshot has no config.toml, and AgentsView deletes
// that text when it starts with the setting off. Removed images cannot be read
// again.
func keepImageText(ctx context.Context, dataDir, dbPath string) error {
	conn, err := openSQLite(dbPath, backup.SQLiteOpenOptions{Access: backup.SQLiteReadOnlyImmutable})
	if err != nil {
		return err
	}
	defer conn.Close()
	var has bool
	err = conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE name = 'image_text_cache')").Scan(&has)
	if err == nil && has { // an older archive has no such table
		err = conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM image_text_cache)").Scan(&has)
	}
	if err != nil || !has {
		return err
	}
	_, err = (&config.Config{DataDir: dataDir}).SaveImageText(true, true)
	return err
}

// StageCompact is the restore stage that removes the space of the search indexes.
const StageCompact backup.ProgressStage = "compact"

func databaseStats(ctx context.Context, path string) ([]byte, error) {
	conn, err := openSQLite(path, backup.SQLiteOpenOptions{Access: backup.SQLiteReadOnlyImmutable})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return readStats(ctx, conn)
}

func checkIntegrity(ctx context.Context, path string) error {
	conn, err := openSQLite(path, backup.SQLiteOpenOptions{Access: backup.SQLiteReadOnlyImmutable})
	if err != nil {
		return err
	}
	defer conn.Close()
	var result string
	if err := conn.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return fmt.Errorf("running SQLite's integrity check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("the restored archive failed SQLite's integrity check: %s", result)
	}
	return nil
}

// realPath returns the absolute location of a path without symlinks. The end of
// the path does not need to exist yet.
func realPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	missing := ""
	for existing := path; ; existing = filepath.Dir(existing) {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			return filepath.Join(resolved, missing), nil
		}
		if !errors.Is(err, os.ErrNotExist) || existing == filepath.Dir(existing) {
			return "", err
		}
		missing = filepath.Join(filepath.Base(existing), missing)
	}
}

func checkDataVersion(ctx context.Context, path string) error {
	conn, err := openSQLite(path, backup.SQLiteOpenOptions{Access: backup.SQLiteReadOnlyImmutable})
	if err != nil {
		return err
	}
	defer conn.Close()
	version, _, err := db.ReadUserVersion(ctx, conn)
	if err != nil {
		return err
	}
	if version > db.CurrentDataVersion() {
		return errors.New("a newer AgentsView made this snapshot; update AgentsView, then restore it")
	}
	return nil
}

// Forget removes the named snapshots and the storage only they used. First it
// reads back the newest snapshot that stays, so that it cannot remove the last
// one that works. Without snapshots it only frees storage, which finishes an
// interrupted call.
func Forget(ctx context.Context, path string, snapshots []string, progress func(backup.ProgressEvent)) (forgotten int, _ *backup.PruneResult, _ error) {
	repo, err := open(path)
	if err != nil {
		return 0, nil, err
	}
	if len(snapshots) > 0 {
		if forgotten, err = forget(ctx, repo, snapshots, progress); err != nil {
			return forgotten, nil, err
		}
	}
	pruned, err := backup.Prune(ctx, repo, app{}, backup.PruneOptions{Progress: progress})
	if err != nil {
		return forgotten, nil, fmt.Errorf("deleted %d snapshot(s), but did not free all their storage; run agentsview backup forget with only the repository to finish: %w", forgotten, err)
	}
	return forgotten, pruned, nil
}

func forget(ctx context.Context, repo *backup.Repo, snapshots []string, progress func(backup.ProgressEvent)) (int, error) {
	kept, err := newestKept(repo, snapshots)
	if err != nil {
		return 0, err
	}
	verified, err := backup.Verify(ctx, repo, app{}, backup.VerifyOptions{SnapshotID: kept, Progress: progress})
	if err != nil {
		return 0, err
	}
	if len(verified.Problems) > 0 {
		return 0, fmt.Errorf("nothing was deleted: snapshot %s, which would stay, is damaged (%s)", kept, verified.Problems[0].Detail)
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
			return 0, fmt.Errorf("deleted only %s: %w", strings.Join(result.Forgotten, ", "), err)
		}
		return 0, err
	}
	return len(result.Forgotten), nil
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
