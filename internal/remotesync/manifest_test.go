package remotesync

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestBuildManifestListsRegularFilesWithSizeAndMtime(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "proj")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	a := filepath.Join(sub, "a.jsonl")
	require.NoError(t, os.WriteFile(a, []byte("aaaa"), 0o644))
	mtime := time.Date(2026, 7, 8, 9, 0, 0, 987654321, time.UTC)
	require.NoError(t, os.Chtimes(a, mtime, mtime))
	require.NoError(t, os.Symlink(a, filepath.Join(sub, "link.jsonl")))
	extra := filepath.Join(dir, "index.jsonl")
	require.NoError(t, os.WriteFile(extra, []byte("x"), 0o644))

	m, err := BuildManifest(t.Context(), TargetSet{
		Dirs:       map[parser.AgentType][]string{parser.AgentClaude: {sub}},
		ExtraFiles: []string{extra},
	})
	require.NoError(t, err)

	// Sorted by path: <tmp>/index.jsonl precedes <tmp>/proj/a.jsonl.
	require.Len(t, m.Files, 2)
	assert.Equal(t, extra, m.Files[0].Path)
	assert.Equal(t, a, m.Files[1].Path)
	assert.Equal(t, int64(4), m.Files[1].Size)
	info, err := os.Stat(a)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime().UnixNano(), m.Files[1].MtimeNS)
}

func TestBuildManifestToleratesMissingRootsAndExtraFiles(t *testing.T) {
	dir := t.TempDir()
	m, err := BuildManifest(t.Context(), TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude: {filepath.Join(dir, "gone")},
		},
		ExtraFiles: []string{filepath.Join(dir, "gone.jsonl")},
	})
	require.NoError(t, err)
	assert.Empty(t, m.Files)
}

func TestBuildManifestPrunesForbiddenRootNestedInAllowedRoot(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "sessions")
	forbidden := filepath.Join(allowed, ".forbidden-provider")
	keep := filepath.Join(allowed, "session.jsonl")
	secret := filepath.Join(forbidden, "chat.db")
	require.NoError(t, os.MkdirAll(forbidden, 0o755))
	require.NoError(t, os.WriteFile(keep, []byte("session"), 0o644))
	require.NoError(t, os.WriteFile(secret, []byte("authentication state"), 0o600))

	manifest, err := BuildManifest(t.Context(), TargetSet{
		Dirs:           map[parser.AgentType][]string{parser.AgentClaude: {allowed}},
		ForbiddenRoots: []string{forbidden},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Files, 1)
	assert.Equal(t, keep, manifest.Files[0].Path)
	assert.NotEqual(t, secret, manifest.Files[0].Path,
		"the manifest must never advertise a file under a forbidden root")
}

func TestBuildManifestRejectsFileScopedAgents(t *testing.T) {
	_, err := BuildManifest(t.Context(), TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentWindsurf: {"/srv/Windsurf/User"}},
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {"/srv/Windsurf/User/workspaceStorage/a/state.vscdb"},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file-scoped")
}

func TestHermesManifestMatchesStandaloneDatabaseSnapshot(t *testing.T) {
	stateDB := filepath.Join(t.TempDir(), "profile", "state.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(stateDB), 0o755))
	sessionsDir := filepath.Join(filepath.Dir(stateDB), "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	writeHermesImportStateDB(t, stateDB)
	writer, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	var journalMode string
	require.NoError(t, writer.QueryRowContext(t.Context(), `PRAGMA journal_mode = WAL`).Scan(&journalMode))
	assert.Equal(t, "wal", journalMode)
	_, err = writer.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint = 0`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `
		UPDATE sessions
		SET title = 'Manifest includes WAL commit'
		WHERE id = 'database-only'
	`)
	require.NoError(t, err)
	wal := stateDB + "-wal"
	require.FileExists(t, wal)
	walTime := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(wal, walTime, walTime))
	targets := TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentHermes: {sessionsDir},
		},
		ExtraFiles: []string{stateDB, wal, stateDB + "-shm", stateDB + "-journal"},
	}
	_, allowed := SelectAllowedFiles(targets, []string{wal})
	assert.False(t, allowed)

	manifest, err := BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	require.Len(t, manifest.Files, 1)
	assert.Equal(t, stateDB, manifest.Files[0].Path)

	var archive bytes.Buffer
	require.NoError(t, WriteArchive(t.Context(), &archive, targets))
	extracted := t.TempDir()
	_, err = ExtractTarStream(t.Context(), &archive, extracted)
	require.NoError(t, err)
	extractedDB, err := safeRemappedRemotePath(extracted, stateDB)
	require.NoError(t, err)
	assert.NoFileExists(t, extractedDB+"-wal")
	assert.NoFileExists(t, extractedDB+"-shm")
	info, err := os.Stat(extractedDB)
	require.NoError(t, err)
	delta, err := diffManifest(extracted, manifest)
	require.NoError(t, err)
	assert.Empty(t, delta.Fetch)
	assert.Equal(t, manifest.Files[0].MtimeNS, info.ModTime().UnixNano())
}

func TestReadOnlyWALSnapshot(t *testing.T) {
	t.Parallel()
	// Copy the checkpoint and, optionally, a later commit that exists only in
	// the WAL. The reader cannot create a shared-memory index in the copy.
	live := filepath.Join(t.TempDir(), "opencode.db")
	writer := writeSessionStore(t, live, openCodeStore)
	_, err := writer.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE);
		UPDATE session SET title = 'Later commit'`)
	require.NoError(t, err)
	for _, tc := range []struct{ name, suffix string }{
		{"checkpointed", ""},
		{"pending WAL", "-wal"},
		{"rollback journal", "-journal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "opencode.db")
			data, err := os.ReadFile(live)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))
			switch tc.suffix {
			case "-wal":
				wal, err := os.ReadFile(live + "-wal")
				require.NoError(t, err)
				require.Greater(t, len(wal), 32)
				require.NoError(t, os.WriteFile(path+"-wal", wal, 0o600))
			case "-journal":
				testkit.WriteSourceFile(t, path+"-journal", "unfinished transaction")
			}
			testkit.BlockSQLiteSharedMemory(t, path)
			targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}}
			m, err := BuildManifest(t.Context(), targets)
			require.NoError(t, err)
			var archive bytes.Buffer
			require.NoError(t, WriteArchive(t.Context(), &archive, targets))
			if tc.suffix != "" {
				assert.Empty(t, m.Files)
				assert.NotContains(t, archiveEntries(t, archive.Bytes()), archiveNameForTest(t, path))
				// A journal can appear after the identity probe. The backup
				// must also refuse to use only the main file in that case.
				err = writeSQLiteSnapshot(t.Context(), filepath.Join(t.TempDir(), "copy.db"), path)
				require.Error(t, err)
				return
			}
			assert.Equal(t, []string{path}, manifestPaths(m))
			body := archiveEntries(t, archive.Bytes())[archiveNameForTest(t, path)]
			assert.True(t, bytes.Contains(body, []byte("Read the project")))
			assert.False(t, bytes.Contains(body, []byte(loginMarker)))
		})
	}
}

func TestInvalidHermesStateDBDoesNotBlockTranscriptArchive(t *testing.T) {
	profile := t.TempDir()
	sessionsDir := filepath.Join(profile, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	transcript := filepath.Join(sessionsDir, "session_example.json")
	require.NoError(t, os.WriteFile(transcript, []byte(`{"id":"session"}`), 0o644))
	stateDB := filepath.Join(profile, "state.db")
	require.NoError(t, os.WriteFile(stateDB, []byte("not sqlite"), 0o644))
	targets := TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentHermes: {sessionsDir},
		},
		ExtraFiles: []string{stateDB},
	}

	manifest, err := BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	require.Len(t, manifest.Files, 1)
	assert.Equal(t, transcript, manifest.Files[0].Path)

	var archive bytes.Buffer
	require.NoError(t, WriteArchive(t.Context(), &archive, targets))
	tr := tar.NewReader(&archive)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	assert.Contains(t, names, archiveNameForTest(t, transcript))
	assert.NotContains(t, names, archiveNameForTest(t, stateDB))
}
