package remotesync

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
)

// SQLiteRsyncSource is a Source that can name a remote SQLite file as a
// sqlite3_rsync origin ("host:/path"). The SSH source implements it.
type SQLiteRsyncSource interface {
	SQLiteRsyncOrigin(remotePath string) string
	// SQLiteRsyncSSH returns the ssh executable and options sqlite3_rsync
	// must use, so its connection has the same no-prompt, connect-timeout,
	// and keepalive safeguards as every other remote sync call.
	SQLiteRsyncSSH() []string
}

// rsyncUnavailableTTL is how long a host that lacks sqlite3_rsync is left
// alone, so every sync does not pay a round trip to learn it again.
const rsyncUnavailableTTL = time.Hour

// rsyncUnavailable maps an origin host to when it was found to lack
// sqlite3_rsync.
var rsyncUnavailable sync.Map

var errRsyncUnavailable = errors.New("sqlite3_rsync is not installed on the remote host")

// totalSizeRE matches the "total size N" line that sqlite3_rsync -v prints
// once it has finished.
var totalSizeRE = regexp.MustCompile(`(?m)^total size ([0-9,]+)`)

// sqlite3RsyncPath finds sqlite3_rsync unless AGENTSVIEW_NO_SQLITE3_RSYNC
// is set. It is a var so tests can point it at a fake.
var sqlite3RsyncPath = func() (string, error) {
	if os.Getenv("AGENTSVIEW_NO_SQLITE3_RSYNC") != "" {
		return "", exec.ErrNotFound
	}
	return exec.LookPath("sqlite3_rsync")
}

// rsyncSQLiteSnapshots refreshes changed SQLite snapshot targets (Hermes
// state.db and friends) in the mirror with sqlite3_rsync, which sends only
// changed pages, instead of re-shipping the whole database in the archive.
// It returns the fetch paths still to download; any path it could not
// rsync stays in that list, so a failure falls back to the archive.
func (hs RemoteSync) rsyncSQLiteSnapshots(
	ctx context.Context, targets TargetSet, fetch []string,
	manifest Manifest, mirrorRoot string,
) []string {
	src, ok := hs.Source.(SQLiteRsyncSource)
	// The ssh wrapper below is a shell script.
	if !ok || len(fetch) == 0 || runtime.GOOS == "windows" {
		return fetch
	}
	bin, err := sqlite3RsyncPath()
	if err != nil {
		return fetch
	}
	var sshWrapper string
	snapshots := sqliteSnapshotTargets(targets)
	entries := make(map[string]ManifestEntry, len(manifest.Files))
	for _, entry := range manifest.Files {
		entries[filepath.Clean(entry.Path)] = entry
	}
	kept := make([]string, 0, len(fetch))
	for _, remote := range fetch {
		clean := filepath.Clean(remote)
		_, snapshot := snapshots[clean]
		entry, listed := entries[clean]
		if !snapshot || !listed {
			kept = append(kept, remote)
			continue
		}
		origin := src.SQLiteRsyncOrigin(clean)
		hostKey := strings.TrimSuffix(origin, ":"+clean)
		if at, ok := rsyncUnavailable.Load(hostKey); ok && time.Since(at.(time.Time)) < rsyncUnavailableTTL {
			kept = append(kept, remote)
			continue
		}
		local, err := safeRemappedRemotePath(mirrorRoot, remote)
		if err == nil && sshWrapper == "" {
			var cleanup func()
			sshWrapper, cleanup, err = writeSSHWrapper(src.SQLiteRsyncSSH())
			if err == nil {
				defer cleanup()
			}
		}
		if err == nil {
			err = rsyncSQLiteFile(ctx, bin, sshWrapper, origin, local, entry)
		}
		if errors.Is(err, errRsyncUnavailable) {
			rsyncUnavailable.Store(hostKey, time.Now())
		}
		if err != nil {
			log.Printf("remote sync %s: sqlite3_rsync %s failed, using archive: %v", hs.Host, remote, err)
			kept = append(kept, remote)
			continue
		}
		log.Printf("remote sync %s: sqlite3_rsync refreshed %s (changed pages only)", hs.Host, remote)
	}
	return kept
}

// rsyncLargeSQLiteSnapshots is rsyncSQLiteSnapshots for a change too large to
// hold in memory. It returns the fetched paths that sqlite3_rsync refreshed,
// which are a few databases at most. The caller leaves them out of its archive
// requests but keeps them in the journal.
func (hs RemoteSync) rsyncLargeSQLiteSnapshots(
	ctx context.Context, targets TargetSet, delta MirrorDelta, mirrorRoot string,
) (map[string]struct{}, error) {
	if len(delta.sqliteEntries) == 0 {
		return nil, nil
	}
	snapshots := sqliteSnapshotTargets(targets)
	var candidates []string
	for path, err := range delta.Fetch.All() {
		if err != nil {
			return nil, &mirrorListError{op: "read", err: err}
		}
		if _, ok := snapshots[filepath.Clean(path)]; ok {
			candidates = append(candidates, path)
		}
	}
	kept := hs.rsyncSQLiteSnapshots(ctx, targets, candidates, Manifest{Files: delta.sqliteEntries}, mirrorRoot)
	left := make(map[string]struct{}, len(kept))
	for _, path := range kept {
		left[path] = struct{}{}
	}
	refreshed := make(map[string]struct{}, len(candidates))
	for _, path := range candidates {
		if _, ok := left[path]; !ok {
			refreshed[path] = struct{}{}
		}
	}
	return refreshed, nil
}

// writeSSHWrapper writes an executable that runs the given ssh command line.
// sqlite3_rsync takes its ssh program as a single word, so the options have
// to live in a wrapper.
func writeSSHWrapper(sshArgv []string) (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "agentsview-rsync-ssh-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	var script strings.Builder
	script.WriteString("#!/bin/sh\nexec")
	for _, arg := range sshArgv {
		script.WriteString(" '" + strings.ReplaceAll(arg, "'", `'\''`) + "'")
	}
	script.WriteString(` "$@"` + "\n")
	path = filepath.Join(dir, "ssh")
	if err := os.WriteFile(path, []byte(script.String()), 0o700); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// removeSQLiteSidecars deletes the -wal, -shm, and -journal files next to a
// mirror database. The remote manifest never lists them, so leftovers would
// show up as mirror deletions on every later sync, and a stale one must not
// be replayed into the refreshed copy.
func removeSQLiteSidecars(db string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(db + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func rsyncSQLiteFile(ctx context.Context, bin, ssh, origin, local string, entry ManifestEntry) error {
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		return err
	}
	if err := removeSQLiteSidecars(local); err != nil {
		return err
	}
	// -v makes the tool report the size it synced. Without it, a remote that
	// lacks sqlite3_rsync still exits 0 and leaves the replica unchanged.
	cmd := consolewindow.CommandContext(ctx, bin, "--ssh", ssh, "-v", origin, local)
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, tail(out, 512))
	}
	match := totalSizeRE.FindSubmatch(out)
	if match == nil {
		return fmt.Errorf("sqlite3_rsync reported no synced size: %s", tail(out, 512))
	}
	synced, err := strconv.ParseInt(strings.ReplaceAll(string(match[1]), ",", ""), 10, 64)
	if err != nil {
		return err
	}
	if synced == 0 && entry.Size > 0 {
		return fmt.Errorf("%w: %s", errRsyncUnavailable, tail(out, 512))
	}
	info, err := os.Stat(local)
	if err != nil {
		return err
	}
	if synced != info.Size() {
		return fmt.Errorf("replica is %d bytes but sqlite3_rsync synced %d", info.Size(), synced)
	}
	if err := checkSQLitePageCount(local, info.Size()); err != nil {
		return err
	}
	// The origin moved on after the manifest was listed. The replica is a
	// consistent newer copy, but it no longer matches the manifest, so let the
	// archive supply the listed version and keep the journal entry honest.
	if info.Size() != entry.Size {
		return fmt.Errorf("origin changed during copy: replica is %d bytes, manifest listed %d", info.Size(), entry.Size)
	}
	// Stamp the replica with the manifest identity so MirrorDiff sees it as
	// current.
	mtime := time.Unix(0, entry.MtimeNS)
	return os.Chtimes(local, mtime, mtime)
}

// checkSQLitePageCount verifies the file holds as many pages as its header
// declares. sqlite3_rsync 3.50.4 exits 0 after a transfer that grew the
// origin but left the replica one page short, which SQLite then reports as
// malformed.
func checkSQLitePageCount(path string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var header [100]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return fmt.Errorf("read sqlite header: %w", err)
	}
	pageSize := int64(binary.BigEndian.Uint16(header[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	pages := int64(binary.BigEndian.Uint32(header[28:32]))
	if pageSize == 0 || pages == 0 || pages*pageSize != size {
		return fmt.Errorf("replica header declares %d pages of %d bytes but the file is %d bytes", pages, pageSize, size)
	}
	return nil
}

func tail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}
