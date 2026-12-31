package remotesync

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/windsurf"
)

func WriteArchive(ctx context.Context, w io.Writer, targets TargetSet) error {
	tw := tar.NewWriter(ctxio.Writer{Context: ctx, Writer: w})
	forbidden := newForbiddenRootMatcher(targets.ForbiddenRoots)
	writtenSnapshots := make(map[string]struct{})
	writeFile := func(path string, info os.FileInfo) error {
		if isSessionDatabase(path) {
			if _, written := writtenSnapshots[path]; written {
				return nil
			}
			writtenSnapshots[path] = struct{}{}
			return writeSQLiteStateDBSnapshot(ctx, tw, path)
		}
		return writeArchiveFile(tw, path, info)
	}
	writePath := func(agent parser.AgentType, path string, optional bool) error {
		if forbidden.within(path) {
			return nil
		}
		if optional {
			if isSessionDatabase(path) {
				return writeFile(path, nil)
			}
			return writeOptionalArchiveFile(tw, path)
		}
		return writeArchivePath(tw, agent, path, forbidden, writeFile)
	}
	for agent, dirs := range targets.Dirs {
		if parser.RemoteSyncExcludedAgent(agent) {
			continue
		}
		if targets.isFileScoped(agent) {
			continue
		}
		for _, root := range dirs {
			if err := writePath(agent, root, false); err != nil {
				return err
			}
		}
	}
	for agent, files := range targets.Files {
		if parser.RemoteSyncExcludedAgent(agent) {
			continue
		}
		if agent == parser.AgentWindsurf {
			if err := writeWindsurfArchiveFiles(ctx, tw, files, forbidden); err != nil {
				return err
			}
			continue
		}
		for _, path := range files {
			// Curated verbatim files (RooCode) are tolerated when
			// missing: the archive races live agents deleting tasks,
			// and validation deliberately authorizes session-shaped
			// files that vanished after target resolution.
			if err := writePath("", path, true); err != nil {
				return err
			}
		}
	}
	for _, path := range targets.exportExtraFiles() {
		if err := writePath("", path, true); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}
	return nil
}

// sqliteSnapshotRoots orders the user cache and platform temp directory.
// An empty root selects os.TempDir.
func sqliteSnapshotRoots() []string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return []string{""}
	}
	cache = filepath.Join(cache, "agentsview", "tmp")
	if (runtime.GOOS == "windows" && (os.Getenv("TMP") != "" || os.Getenv("TEMP") != "" || os.Getenv("SystemTemp") != "")) ||
		(runtime.GOOS != "windows" && os.Getenv("TMPDIR") != "") {
		return []string{"", cache}
	}
	return []string{cache, ""}
}

func stageSQLiteSnapshot(ctx context.Context, root, stateDB string) (string, error) {
	if root != "" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return "", err
		}
	}
	dir, err := os.MkdirTemp(root, "agentsview-sqlite-snapshot-*")
	if err != nil {
		return "", err
	}
	backup := filepath.Join(dir, "source.db")
	if err := writeSQLiteSnapshotFile(ctx, backup, stateDB); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := exportSessionTables(ctx, dir, stateDB); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	// Discard the unfiltered backup before any archive bytes are streamed.
	if err := os.Remove(backup); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func writeSQLiteStateDBSnapshot(ctx context.Context, tw *tar.Writer, stateDB string) error {
	_, modTime, exists := sqliteSnapshotIdentity(ctx, stateDB)
	if !exists {
		return nil
	}
	var tmpDir string
	var errs []error
	for _, root := range sqliteSnapshotRoots() {
		dir, err := stageSQLiteSnapshot(ctx, root, stateDB)
		if err == nil {
			tmpDir = dir
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The source can vanish or turn unreadable between the identity
		// probe above and the online backup. Re-probe it: an unusable
		// source is an omitted archive entry, exactly as if the probe
		// had failed first, so the next manifest evicts the mirror's
		// stale copy. A still-usable source means the failure was local.
		if _, _, stillUsable := sqliteSnapshotIdentity(ctx, stateDB); !stillUsable {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		errs = append(errs, err)
	}
	if tmpDir == "" {
		return fmt.Errorf("snapshot sqlite database %q: %w", stateDB, errors.Join(errs...))
	}
	defer os.RemoveAll(tmpDir)
	snapshotPath := filepath.Join(tmpDir, "state.db")
	if err := os.Chtimes(snapshotPath, modTime, modTime); err != nil {
		return fmt.Errorf("stamp sqlite database snapshot: %w", err)
	}
	info, err := os.Stat(snapshotPath)
	if err != nil {
		return fmt.Errorf("stat sqlite database snapshot: %w", err)
	}
	return writeArchiveFileAs(tw, stateDB, snapshotPath, info)
}

var writeSQLiteSnapshotFile = writeSQLiteSnapshot

func writeWindsurfArchiveFiles(ctx context.Context,
	tw *tar.Writer, files []string, forbidden forbiddenRootMatcher,
) error {
	seen := make(map[string]struct{}, len(files))
	for _, path := range files {
		if forbidden.within(path) {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		switch filepath.Base(path) {
		case windsurf.WindsurfStateDBName:
			if err := writeSanitizedWindsurfStateDB(ctx, tw, path); err != nil {
				return err
			}
		case windsurf.WindsurfStateDBName + "-wal",
			windsurf.WindsurfStateDBName + "-shm":
			continue
		case "workspace.json":
			if err := writeOptionalArchiveFile(tw, path); err != nil {
				return err
			}
		default:
			continue
		}
	}
	return nil
}

func writeSanitizedWindsurfStateDB(ctx context.Context, tw *tar.Writer, dbPath string) error {
	info, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat windsurf state db %q: %w", dbPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	tmpDir, err := os.MkdirTemp("", "agentsview-windsurf-export-*")
	if err != nil {
		return fmt.Errorf("create windsurf export temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	tmpPath := filepath.Join(tmpDir, windsurf.WindsurfStateDBName)
	if err := windsurf.WriteSanitizedWindsurfStateDB(ctx, tmpPath, dbPath); err != nil {
		return fmt.Errorf("sanitize windsurf state db %q: %w", dbPath, err)
	}
	mtime := windsurfArchiveModTime(info, dbPath)
	if err := os.Chtimes(tmpPath, mtime, mtime); err != nil {
		return fmt.Errorf("stamp sanitized windsurf state db: %w", err)
	}
	tmpInfo, err := os.Stat(tmpPath)
	if err != nil {
		return fmt.Errorf("stat sanitized windsurf state db: %w", err)
	}
	return writeArchiveFileAs(tw, dbPath, tmpPath, tmpInfo)
}

func windsurfArchiveModTime(info os.FileInfo, dbPath string) time.Time {
	mtime := info.ModTime()
	for _, companion := range []string{
		dbPath + "-wal",
		filepath.Join(filepath.Dir(dbPath), "workspace.json"),
	} {
		companionInfo, err := os.Stat(companion)
		if err != nil {
			continue
		}
		if companionInfo.ModTime().After(mtime) {
			mtime = companionInfo.ModTime()
		}
	}
	return mtime
}

// isSkippableArchiveError reports filesystem errors on a source entry that
// indicate it vanished or cannot be read by the daemon user. Skipping
// permission errors alongside ENOENT prevents one unreadable file from
// failing every delta or full archive transfer for the host.
func isSkippableArchiveError(err error) bool {
	return os.IsNotExist(err) || os.IsPermission(err) ||
		errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)
}

func writeOptionalArchiveFile(tw *tar.Writer, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if isSkippableArchiveError(err) {
			return nil
		}
		return fmt.Errorf("stat archive path %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	return writeArchiveFile(tw, path, info)
}

func writeArchivePath(
	tw *tar.Writer, agent parser.AgentType, root string, forbidden forbiddenRootMatcher, writeFile func(string, os.FileInfo) error,
) error {
	if forbidden.within(root) {
		return nil
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("stat archive path %q: %w", root, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !info.IsDir() {
		if !sessionEntry(agent, root, "", false) {
			return nil
		}
		return writeFile(root, info)
	}
	cleanRoot := filepath.Clean(root)
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) || (filepath.Clean(path) != cleanRoot && isSkippableArchiveError(err)) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if forbidden.within(path) || !sessionEntry(agent, root, filepath.ToSlash(rel), entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			// Lstat on a direct child fails with EACCES only when root itself
			// lacks search (+x) permission (e.g. mode 0400), so fail the root
			// rather than returning an empty archive.
			if os.IsNotExist(err) || (filepath.Clean(filepath.Dir(path)) != cleanRoot && isSkippableArchiveError(err)) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			// Extraction creates parent directories for selected files. Only
			// preserve the root itself if no sessions remain.
			if rel == "." {
				return writeArchiveHeader(tw, path, info, nil)
			}
			return nil
		}
		return writeFile(path, info)
	})
}

func writeArchiveFile(tw *tar.Writer, path string, info os.FileInfo) error {
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		if isSkippableArchiveError(err) {
			return nil
		}
		return err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		if isSkippableArchiveError(err) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	body := io.LimitReader(file, info.Size())
	if err := writeArchiveHeader(tw, path, info, body); err != nil {
		return err
	}
	return nil
}

func writeArchiveFileAs(
	tw *tar.Writer,
	archivePath string,
	bodyPath string,
	info os.FileInfo,
) error {
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(bodyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	body := io.LimitReader(file, info.Size())
	if err := writeArchiveHeader(tw, archivePath, info, body); err != nil {
		return err
	}
	return nil
}

func writeArchiveHeader(
	tw *tar.Writer,
	path string,
	info os.FileInfo,
	body io.Reader,
) error {
	name, err := safeRemotePathArchiveName(path)
	if err != nil {
		return err
	}
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = name
	// PAX carries sub-second mtimes; the default (unknown) format
	// makes tar.Writer round ModTime to whole seconds, which would
	// desync the manifest's mtime_ns diff from extracted files.
	hdr.Format = tar.FormatPAX
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if body != nil {
		copied, err := io.Copy(tw, body)
		if err != nil {
			return err
		}
		if copied != info.Size() {
			return fmt.Errorf(
				"copy archive file %q: expected %d bytes, copied %d",
				path, info.Size(), copied,
			)
		}
	}
	return nil
}

// WriteArchiveFiles streams a tar containing exactly the given files,
// each confined to one of allowedRoots. Entries that vanished since
// the client's manifest diff, unreadable entries (os.ErrPermission),
// symlinks, and non-regular files are skipped silently: deletions race
// live agents and are reconciled by the next manifest, and a single
// unreadable file must not block every transfer for the host.
// writeArchivePath is unsuitable here because it fails on a missing root.
//
// The allowed-target re-resolution is defense in depth: callers validate
// the file list before reaching here, but the path handed to the
// filesystem is rebuilt from the trusted root plus a filepath.IsLocal
// validated relative component, so a client-supplied string can never
// escape the resolved targets, even if a future caller forgets to
// validate.
func WriteArchiveFiles(ctx context.Context, w io.Writer, allowed TargetSet, files []string) error {
	// Direct callers can also pass stale or out-of-scope names. Apply the
	// same provider rules as PlanArchive before opening any requested file.
	selected, _ := selectAllowedFiles(allowed, files)
	return writeArchiveFiles(ctx, w, allowed, selected, nil)
}

// writeArchiveFiles is WriteArchiveFiles with append bases. A file with an
// entry in appends whose copy here extends the client's mirror copy is sent
// as an appended entry holding only its new bytes.
func writeArchiveFiles(
	ctx context.Context, w io.Writer, allowed TargetSet, files []string,
	appends map[string]DeltaAppend,
) error {
	tw := tar.NewWriter(ctxio.Writer{Context: ctx, Writer: w})
	forbidden := newForbiddenRootMatcher(allowed.ForbiddenRoots)
	allowedRoots := allowed.DeltaAllowedRoots()
	writtenSnapshots := make(map[string]struct{})
	for _, path := range files {
		local, ok := resolveDeltaFilePath(allowedRoots, forbidden, path)
		if !ok {
			continue
		}
		if isSessionDatabase(local) {
			if _, written := writtenSnapshots[local]; !written {
				writtenSnapshots[local] = struct{}{}
				if err := writeSQLiteStateDBSnapshot(ctx, tw, local); err != nil {
					return err
				}
			}
			continue
		}
		info, err := os.Lstat(local)
		if err != nil {
			if isSkippableArchiveError(err) {
				continue
			}
			return fmt.Errorf("stat archive file %q: %w", local, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if base, ok := appends[filepath.Clean(path)]; ok {
			appended, err := writeArchiveAppend(tw, local, base)
			if err != nil {
				return err
			}
			if appended {
				continue
			}
		}
		if err := writeArchiveFile(tw, local, info); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}
	return nil
}

// resolveDeltaFilePath maps a requested delta file onto the trusted
// allowedRoots. An exact root match (extra files, Aider file roots)
// returns the trusted root string itself; a file under a directory
// root returns filepath.Join(root, rel) where rel passed
// filepath.IsLocal, so the path used for filesystem access is always
// derived from a trusted base rather than the request string.
func resolveDeltaFilePath(
	allowedRoots []string, forbidden forbiddenRootMatcher, path string,
) (string, bool) {
	clean := filepath.Clean(path)
	for _, root := range allowedRoots {
		root = filepath.Clean(root)
		if clean == root {
			return root, !forbidden.within(root)
		}
		rel, err := filepath.Rel(root, clean)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		local := filepath.Join(root, rel)
		return local, !forbidden.within(local)
	}
	return "", false
}
