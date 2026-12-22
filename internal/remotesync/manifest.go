package remotesync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"go.kenn.io/agentsview/internal/parser"
)

// ManifestEntry describes one regular file available for remote sync.
// MtimeNS is Unix nanoseconds from the server's stat; combined with
// PAX tar headers it gives the client's mirror diff the same
// (size, mtime) change signal local sync uses.
type ManifestEntry struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	MtimeNS int64  `json:"mtime_ns"`
}

// Manifest lists every syncable regular file under a TargetSet, sorted by
// the path each file takes in the collector's mirror.
type Manifest struct {
	Files []ManifestEntry `json:"files"`
}

// BuildManifest walks the target dirs and extra files and returns a
// manifest of regular files, sorted by path. Symlinks, special files,
// and unreadable child entries are excluded, matching WriteArchive and
// WriteArchiveFiles. Missing roots and extra files are tolerated: sync
// races against live agents deleting files.
//
// Sanitized file-scoped agents (Windsurf) are rejected: their raw
// directory tree differs from the sanitized subset WriteArchive
// streams, so a manifest of the raw walk would advertise files the
// full archive never exports. Callers must route such targets through
// the full-archive flow. Verbatim file-scoped agents (RooCode) are
// listed by their curated files instead of a raw walk — the manifest
// never advertises settings or caches under their directory roots.
func BuildManifest(ctx context.Context, targets TargetSet) (Manifest, error) {
	if targets.HasSanitizedFileScopedAgents() {
		return Manifest{}, errors.New("manifest not supported for sanitized file-scoped agents")
	}
	m := Manifest{Files: []ManifestEntry{}}
	forbidden := newForbiddenRootMatcher(targets.ForbiddenRoots)
	snapshotTargets := sqliteSnapshotTargets(targets)
	snapshotPaths := make(map[string]struct{}, len(snapshotTargets)*4)
	for stateDB := range snapshotTargets {
		for _, path := range sqliteSnapshotPaths(stateDB) {
			snapshotPaths[path] = struct{}{}
		}
	}
	add := func(path string, info os.FileInfo) {
		if _, snapshot := snapshotPaths[filepath.Clean(path)]; snapshot {
			return
		}
		m.Files = append(m.Files, ManifestEntry{
			Path:    path,
			Size:    info.Size(),
			MtimeNS: info.ModTime().UnixNano(),
		})
	}
	addLstat := func(path string) error {
		if forbidden.within(path) {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			if isSkippableArchiveError(err) {
				return nil
			}
			return fmt.Errorf("stat manifest file %q: %w", path, err)
		}
		if info.Mode().IsRegular() {
			readable, readErr := archiveFileReadable(path)
			if readErr != nil {
				return fmt.Errorf("check manifest file %q: %w", path, readErr)
			}
			if readable {
				add(path, info)
			}
		}
		return nil
	}
	for agent, dirs := range targets.Dirs {
		if parser.RemoteSyncExcludedAgent(agent) {
			continue
		}
		if targets.isFileScoped(agent) {
			continue
		}
		for _, root := range dirs {
			if _, ok := snapshotPaths[filepath.Clean(root)]; ok {
				continue
			}
			if err := manifestWalk(agent, root, forbidden, add); err != nil {
				return Manifest{}, err
			}
		}
	}
	for agent, files := range targets.Files {
		if parser.RemoteSyncExcludedAgent(agent) {
			continue
		}
		for _, path := range files {
			if _, ok := snapshotPaths[filepath.Clean(path)]; ok {
				continue
			}
			if err := addLstat(path); err != nil {
				return Manifest{}, err
			}
		}
	}
	for _, path := range targets.AllExtraFiles() {
		if _, ok := snapshotPaths[filepath.Clean(path)]; ok {
			continue
		}
		if err := addLstat(path); err != nil {
			return Manifest{}, err
		}
	}
	for stateDB := range snapshotTargets {
		if forbidden.within(stateDB) {
			continue
		}
		size, modTime, exists := sqliteSnapshotIdentity(ctx, stateDB)
		if exists {
			m.Files = append(m.Files, ManifestEntry{
				Path: stateDB, Size: size, MtimeNS: modTime.UnixNano(),
			})
		}
	}
	sortManifestByMirrorPath(m.Files)
	return m, nil
}

// sortManifestByMirrorPath orders entries by the path each one takes in the
// collector's mirror, the order the collector's diff walks the mirror in.
// Raw path order differs from it for Windows paths, whose separator is a
// backslash. A path with no mirror form sorts by its raw text; the
// collector rejects it.
func sortManifestByMirrorPath(entries []ManifestEntry) {
	keys := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, err := safeRemotePathArchiveName(entry.Path)
		if err != nil {
			key = entry.Path
		}
		keys[entry.Path] = key
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return keys[entries[i].Path] < keys[entries[j].Path]
	})
}

func manifestWalk(
	agent parser.AgentType, root string, forbidden forbiddenRootMatcher, add func(string, os.FileInfo),
) error {
	if forbidden.within(root) {
		return nil
	}
	info, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat manifest root %q: %w", root, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			readable, readErr := archiveFileReadable(root)
			if readErr != nil {
				return fmt.Errorf("check manifest file %q: %w", root, readErr)
			}
			if readable {
				add(root, info)
			}
		}
		return nil
	}
	cleanRoot := filepath.Clean(root)
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) || (filepath.Clean(path) != cleanRoot && isSkippableArchiveError(err)) {
				return nil
			}
			return err
		}
		if forbidden.within(path) || !sessionEntry(agent, root, path, entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			// Lstat on a direct child fails with EACCES only when root itself
			// lacks search (+x) permission (e.g. mode 0400), so fail the root
			// rather than emitting an empty manifest.
			if os.IsNotExist(err) || (filepath.Clean(filepath.Dir(path)) != cleanRoot && isSkippableArchiveError(err)) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil
		}
		readable, readErr := archiveFileReadable(path)
		if readErr != nil {
			return fmt.Errorf("check manifest file %q: %w", path, readErr)
		}
		if !readable {
			return nil
		}
		add(path, info)
		return nil
	})
}

func probeOpenReadable(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if isSkippableArchiveError(err) {
			return false, nil
		}
		return false, err
	}
	_ = f.Close()
	return true, nil
}
