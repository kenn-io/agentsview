//go:build !windows

// These tests run a shell script in place of sqlite3_rsync, and the real
// tool's ssh wrapper is a shell script too, so they are Unix-only. On
// Windows rsyncSQLiteSnapshots leaves every path to the archive.

package remotesync

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

type rsyncFakeSource struct {
	Source
	host string
}

func (s rsyncFakeSource) SQLiteRsyncOrigin(remotePath string) string {
	return s.host + ":" + remotePath
}

func (rsyncFakeSource) SQLiteRsyncSSH() []string {
	return []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}
}

// sqliteBytes returns a file that looks like a SQLite database of the given
// pages to checkSQLitePageCount: a header declaring that many 4096-byte pages.
func sqliteBytes(pages int, declared int) []byte {
	b := make([]byte, pages*4096)
	copy(b, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(b[16:18], 4096)
	binary.BigEndian.PutUint32(b[28:32], uint32(declared))
	return b
}

// fakeRsync installs a sqlite3_rsync stand-in and a recording ssh. The
// stand-in's argv is --ssh WRAPPER -v ORIGIN REPLICA. It records its argv,
// runs the WRAPPER it was given the way the real tool does (as the ssh
// program), then runs body, which sees the replica as $REPLICA. The recording
// ssh, which the wrapper resolves through PATH, writes one received argument
// per line to ssh-argv in the returned directory.
func fakeRsync(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	sshBin := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(sshBin, 0o755))
	sshScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + dir + "/ssh-argv\n"
	require.NoError(t, os.WriteFile(filepath.Join(sshBin, "ssh"), []byte(sshScript), 0o755))
	t.Setenv("PATH", sshBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	bin := filepath.Join(dir, "sqlite3_rsync")
	script := "#!/bin/sh\nREPLICA=\"$5\"\necho \"$@\" >> " + dir + "/argv\n\"$2\" fake-origin-host sqlite3_rsync --origin\n" + body + "\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	old := sqlite3RsyncPath
	sqlite3RsyncPath = func() (string, error) { return bin, nil }
	t.Cleanup(func() { sqlite3RsyncPath = old })
	return dir
}

const hermesStateDB = "/srv/agent/.hermes/state.db"

func hermesTargets() TargetSet {
	return TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentHermes: {hermesStateDB}}}
}

func TestRsyncSQLiteSnapshotsReplacesArchiveFetchForStateDB(t *testing.T) {
	data := sqliteBytes(2, 2)
	origin := filepath.Join(t.TempDir(), "origin.db")
	require.NoError(t, os.WriteFile(origin, data, 0o600))
	t.Setenv("FAKE_ORIGIN", origin)
	argvDir := fakeRsync(t, fmt.Sprintf(`cp "$FAKE_ORIGIN" "$REPLICA"; echo "total size %d"`, len(data)))

	mirror := t.TempDir()
	const other = "/srv/agent/.hermes/sessions/a.json"
	mtime := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	manifest := Manifest{Files: []ManifestEntry{
		{Path: hermesStateDB, Size: int64(len(data)), MtimeNS: mtime.UnixNano()},
		{Path: other, Size: 3, MtimeNS: mtime.UnixNano()},
	}}
	hs := RemoteSync{Host: "devbox", Source: rsyncFakeSource{host: "ok-host-1"}}
	local, err := safeRemappedRemotePath(mirror, hermesStateDB)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(local), 0o700))
	for _, suffix := range []string{"-wal", "-shm"} {
		require.NoError(t, os.WriteFile(local+suffix, []byte("stale"), 0o600))
	}

	left := hs.rsyncSQLiteSnapshots(t.Context(), hermesTargets(), []string{hermesStateDB, other}, manifest, mirror)

	assert.Equal(t, []string{other}, left, "state.db must not be re-shipped in the archive")
	got, err := os.ReadFile(local)
	require.NoError(t, err)
	assert.Equal(t, data, got)
	assert.NoFileExists(t, local+"-wal", "a stale WAL must not outlive the refresh or look like a mirror change")
	assert.NoFileExists(t, local+"-shm")
	info, err := os.Stat(local)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(mtime), "replica carries the manifest mtime so the mirror diff sees it as current")
	argv, err := os.ReadFile(filepath.Join(argvDir, "argv"))
	require.NoError(t, err)
	fields := strings.Fields(string(argv))
	require.Len(t, fields, 5)
	assert.Equal(t, []string{"--ssh", "-v", "ok-host-1:" + hermesStateDB, local}, []string{fields[0], fields[2], fields[3], fields[4]})
	sshArgs, err := os.ReadFile(filepath.Join(argvDir, "ssh-argv"))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4",
		"fake-origin-host", "sqlite3_rsync", "--origin",
	}, strings.Split(strings.TrimSpace(string(sshArgs)), "\n"),
		"sqlite3_rsync must connect with the same ssh safeguards as the rest of remote sync, and the wrapper must pass its own arguments on")
	assert.NoFileExists(t, fields[1], "the ssh wrapper is removed afterwards")
	delta, err := diffManifest(mirror, Manifest{Files: manifest.Files[:1]})
	require.NoError(t, err)
	assert.Empty(t, delta.Fetch)
}

func TestRsyncSQLiteSnapshotsFallsBackToArchive(t *testing.T) {
	data := sqliteBytes(2, 2)
	tests := []struct {
		name  string
		body  string
		entry ManifestEntry
	}{
		{"nonzero exit after a complete copy", fmt.Sprintf(`cp "$FAKE_ORIGIN" "$REPLICA"; echo "total size %d"; exit 3`, len(data)), ManifestEntry{Size: int64(len(data))}},
		{"exit zero without a synced size", `cp "$FAKE_ORIGIN" "$REPLICA"`, ManifestEntry{Size: int64(len(data))}},
		{"origin grew mid-copy", `cp "$FAKE_ORIGIN" "$REPLICA"; echo "total size 8192"`, ManifestEntry{Size: 4096}},
		{"replica one page short of its header", fmt.Sprintf(`head -c 4096 "$FAKE_ORIGIN" > "$REPLICA"; echo "total size 4096"`), ManifestEntry{Size: 4096}},
		{"remote lacks the tool", `cp "$FAKE_ORIGIN" "$REPLICA"; echo "total size 0"`, ManifestEntry{Size: int64(len(data))}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := filepath.Join(t.TempDir(), "origin.db")
			// Declares two pages, so a one-page file is short.
			require.NoError(t, os.WriteFile(origin, data, 0o600))
			t.Setenv("FAKE_ORIGIN", origin)
			fakeRsync(t, tt.body)
			entry := tt.entry
			entry.Path = hermesStateDB
			entry.MtimeNS = 1
			hs := RemoteSync{Host: "devbox", Source: rsyncFakeSource{host: fmt.Sprintf("fail-host-%d", i)}}
			left := hs.rsyncSQLiteSnapshots(t.Context(), hermesTargets(), []string{hermesStateDB}, Manifest{Files: []ManifestEntry{entry}}, t.TempDir())
			assert.Equal(t, []string{hermesStateDB}, left)
		})
	}
}

func TestRsyncSQLiteSnapshotsSkipsAHostWithoutTheTool(t *testing.T) {
	argvDir := fakeRsync(t, `echo "total size 0"`)
	manifest := Manifest{Files: []ManifestEntry{{Path: hermesStateDB, Size: 4096, MtimeNS: 1}}}
	hs := RemoteSync{Host: "devbox", Source: rsyncFakeSource{host: "no-tool-host"}}
	for range 3 {
		left := hs.rsyncSQLiteSnapshots(t.Context(), hermesTargets(), []string{hermesStateDB}, manifest, t.TempDir())
		assert.Equal(t, []string{hermesStateDB}, left)
	}
	argv, err := os.ReadFile(filepath.Join(argvDir, "argv"))
	require.NoError(t, err)
	assert.Len(t, strings.Split(strings.TrimSpace(string(argv)), "\n"), 1,
		"only the first sync asks the remote; later ones go straight to the archive")
}

func TestRsyncSQLiteSnapshotsNeedsCapableSource(t *testing.T) {
	fakeRsync(t, "exit 0")
	manifest := Manifest{Files: []ManifestEntry{{Path: hermesStateDB, Size: 1, MtimeNS: 1}}}
	hs := RemoteSync{Host: "devbox"} // e.g. the HTTP source: no rsync origin
	left := hs.rsyncSQLiteSnapshots(context.Background(), hermesTargets(), []string{hermesStateDB}, manifest, t.TempDir())
	assert.Equal(t, []string{hermesStateDB}, left)
}

// recordingSource records the paths of delta archive requests and refuses
// them, which ends the sync after the first request.
type recordingSource struct {
	rsyncFakeSource
	requests *[][]string
}

func (s recordingSource) Archive(_ context.Context, request ArchiveRequest) (*ArchiveStream, error) {
	*s.requests = append(*s.requests, request.DeltaFiles)
	return nil, errors.New("stop after recording")
}

// A change too large to hold in memory takes the batched path. The database
// still leaves the archive requests when sqlite3_rsync refreshes it, even when
// every manifest file changed, which would otherwise send the full archive.
func TestApplyLargeMirrorChangeRefreshesSQLiteWithRsync(t *testing.T) {
	data := sqliteBytes(2, 2)
	origin := filepath.Join(t.TempDir(), "origin.db")
	require.NoError(t, os.WriteFile(origin, data, 0o600))
	t.Setenv("FAKE_ORIGIN", origin)
	fakeRsync(t, fmt.Sprintf(`cp "$FAKE_ORIGIN" "$REPLICA"; echo "total size %d"`, len(data)))
	const other = "/srv/agent/.hermes/sessions/a.json"
	mirror := t.TempDir()
	fetch := newMirrorList(mirror, "fetch")
	t.Cleanup(func() { _ = fetch.Close() })
	require.NoError(t, fetch.Append(hermesStateDB))
	require.NoError(t, fetch.Append(other))
	delta := MirrorDelta{
		Fetch: fetch, Deletions: newMirrorList(mirror, "deletions"), Total: 2,
		sqliteEntries: []ManifestEntry{{Path: hermesStateDB, Size: int64(len(data)), MtimeNS: 7}},
	}
	t.Cleanup(func() { _ = delta.Deletions.Close() })
	var requests [][]string
	hs := RemoteSync{Host: "devbox", Source: recordingSource{rsyncFakeSource{host: "large-host"}, &requests}}

	err := hs.applyLargeMirrorChange(t.Context(), hermesTargets(), delta, mirror)

	require.ErrorContains(t, err, "stop after recording")
	assert.Equal(t, [][]string{{other}}, requests, "a delta request for the other file only, not a full archive")
	local, lerr := safeRemappedRemotePath(mirror, hermesStateDB)
	require.NoError(t, lerr)
	got, rerr := os.ReadFile(local)
	require.NoError(t, rerr)
	assert.Equal(t, data, got)
}
