package sessionmaterialize

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

func codexPageBytes(id, baseID string, baseLen int) []byte {
	if baseID == "" {
		return []byte(fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"history_mode":"paginated"}}`+"\n", id))
	}
	return []byte(fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"history_mode":"paginated","history_base":{"thread_id":%q,"end_ordinal_exclusive":1,"end_byte_offset":%d}}}`+"\n", id, baseID, baseLen))
}

func assertInstalledBytes(t *testing.T, paths []string, wants [][]byte) {
	t.Helper()
	require.Len(t, paths, len(wants))
	for i, want := range wants {
		got, err := os.ReadFile(paths[i])
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func writeTestFiles(t *testing.T, files map[string][]byte) {
	t.Helper()
	for name, body := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
		require.NoError(t, os.WriteFile(name, body, 0o600))
	}
}

func TestMaterializeCodexConfigured(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const page = "22222222-2222-4222-8222-222222222222"
	home, root, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	location := filepath.Join(root, "archived_sessions", "source", "sessions")
	oldName := "rollout-2026-01-01T01-00-00-" + id + ".jsonl"
	newName := "rollout-2026-01-02T01-00-00-" + id + "_" + page + ".jsonl"
	oldPath := filepath.Join(location, "2026", "01", "01", oldName)
	newPath := filepath.Join(location, "2026", "01", "02", newName)
	old := codexPageBytes(id, "", 0)
	newPage := codexPageBytes(id, id, len(old))
	writeTestFiles(t, map[string][]byte{oldPath: old, newPath: newPage})

	cfg := config.Config{DataDir: root, InstallationID: "local", LocalMachineName: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {location}}}
	session := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: "local", FilePath: &oldPath}

	result, err := Materialize(t.Context(), cfg, nil, session, cwd)
	require.NoError(t, err)
	assert.Equal(t, "installed", result.Status)
	assertInstalledBytes(t, result.Paths, [][]byte{old, newPage})
	installedPaths := result.Paths

	t.Run("resumed append prints resume command", func(t *testing.T) {
		appended := append(append([]byte(nil), newPage...), []byte(`{"type":"event_msg","payload":{"type":"user_message"}}`+"\n")...)
		require.NoError(t, os.WriteFile(installedPaths[1], appended, 0o600))
		_, err := Materialize(t.Context(), cfg, nil, session, cwd)
		require.ErrorIs(t, err, errDestinationDiffers)
		assert.Contains(t, err.Error(), "it holds this session, resume it with: "+result.Command)
		// Original file stays untouched.
		got, readErr := os.ReadFile(installedPaths[1])
		require.NoError(t, readErr)
		assert.Equal(t, appended, got)

		// Divergent (non-prefix) bytes are refused without printing a resume command.
		require.NoError(t, os.WriteFile(installedPaths[1], []byte("divergent\n"), 0o600))
		_, err = Materialize(t.Context(), cfg, nil, session, cwd)
		require.ErrorIs(t, err, errDestinationDiffers)
		assert.NotContains(t, err.Error(), "resume it with:")

		// Restore exact bytes for subsequent subtests.
		require.NoError(t, os.WriteFile(installedPaths[1], newPage, 0o600))
	})

	t.Run("resumed unpack from compressed rollout prints resume command", func(t *testing.T) {
		zstdHome, zstdRoot := t.TempDir(), t.TempDir()
		t.Setenv("CODEX_HOME", zstdHome)
		encoder, err := zstd.NewWriter(nil)
		require.NoError(t, err)
		compressed := encoder.EncodeAll(newPage, nil)
		encoder.Close()
		zstdOld := filepath.Join(zstdRoot, "2026", "01", "01", oldName)
		zstdNew := filepath.Join(zstdRoot, "2026", "01", "02", newName+".zst")
		writeTestFiles(t, map[string][]byte{zstdOld: old, zstdNew: compressed})
		zstdCfg := config.Config{DataDir: zstdRoot, InstallationID: "local", LocalMachineName: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {zstdRoot}}}
		zstdSession := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: "local", FilePath: &zstdOld}
		got, err := Materialize(t.Context(), zstdCfg, nil, zstdSession, cwd)
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{old, compressed})

		// Codex unpacks the compressed rollout to plain JSONL and appends turns.
		unpacked := filepath.Join(filepath.Dir(got.Paths[1]), newName)
		appended := append(append([]byte(nil), newPage...), []byte(`{"type":"event_msg","payload":{"type":"user_message"}}`+"\n")...)
		require.NoError(t, os.Remove(got.Paths[1]))
		require.NoError(t, os.WriteFile(unpacked, appended, 0o600))
		_, err = Materialize(t.Context(), zstdCfg, nil, zstdSession, cwd)
		require.ErrorIs(t, err, errDestinationDiffers)
		assert.Contains(t, err.Error(), "it holds this session, resume it with: "+got.Command)

		// Divergent plain bytes omit the resume hint.
		require.NoError(t, os.WriteFile(unpacked, []byte("divergent\n"), 0o600))
		_, err = Materialize(t.Context(), zstdCfg, nil, zstdSession, cwd)
		require.ErrorIs(t, err, errDestinationDiffers)
		assert.NotContains(t, err.Error(), "resume it with:")
	})

	t.Run("recorded directory alias and outside root", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "source-link")
		if err := os.Symlink(location, alias); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		linked := *session
		linked.FilePath = new(filepath.Join(alias, "2026", "01", "01", oldName))
		got, err := Materialize(t.Context(), cfg, nil, &linked, cwd)
		require.NoError(t, err)
		assert.Equal(t, "unchanged", got.Status)
		assert.Equal(t, installedPaths, got.Paths)

		outside := filepath.Join(t.TempDir(), oldName)
		require.NoError(t, os.WriteFile(outside, old, 0o600))
		linked.FilePath = &outside
		_, err = Materialize(t.Context(), cfg, nil, &linked, cwd)
		require.ErrorContains(t, err, "outside configured roots")
	})

	t.Run("nested machine lineage", func(t *testing.T) {
		t.Setenv("CODEX_HOME", t.TempDir())
		const foreignID = "33333333-3333-4333-8333-333333333333"
		foreignRoot := filepath.Join(location, "2026", "01", "03")
		foreignPage := filepath.Join(foreignRoot, "rollout-2026-01-03T01-00-00-"+id+".jsonl")
		foreignAncestor := filepath.Join(foreignRoot, "rollout-2026-01-03T02-00-00-"+foreignID+".jsonl")
		ancestorBytes := codexPageBytes(foreignID, "", 0)
		writeTestFiles(t, map[string][]byte{
			foreignPage:     []byte(`{"type":"session_meta","payload":{"id":"11111111-1111-4111-8111-111111111111","history_mode":"paginated","label":"machine-b"}}` + "\n"),
			foreignAncestor: ancestorBytes,
		})
		t.Cleanup(func() { assert.NoError(t, os.RemoveAll(foreignRoot)) })

		scoped := cfg
		scoped.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {location, foreignRoot}}
		scoped.SourceMachines = map[parser.AgentType]map[string]string{parser.AgentCodex: {location: "machine-a", foreignRoot: "machine-b"}}
		selected := *session
		selected.Machine = "machine-a"
		got, err := Materialize(t.Context(), scoped, nil, &selected, cwd)
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{old, newPage})

		fromForeign := selected
		fromForeign.FilePath = &foreignPage
		_, err = Materialize(t.Context(), scoped, nil, &fromForeign, cwd)
		require.ErrorContains(t, err, "another machine owns")

		selected.Machine = "machine-c"
		_, err = Materialize(t.Context(), scoped, nil, &selected, cwd)
		require.ErrorContains(t, err, "outside configured roots")

		require.NoError(t, os.WriteFile(newPath, codexPageBytes(id, foreignID, len(ancestorBytes)), 0o600))
		t.Cleanup(func() { assert.NoError(t, os.WriteFile(newPath, newPage, 0o600)) })
		selected.Machine = "machine-a"
		selected.FilePath = &oldPath
		_, err = Materialize(t.Context(), scoped, nil, &selected, cwd)
		require.ErrorContains(t, err, "missing Codex ancestor")
	})

	// A publisher failure unrelated to rollout matching reaches the caller.
	blockedHome := t.TempDir()
	t.Setenv("CODEX_HOME", blockedHome)
	writeTestFiles(t, map[string][]byte{filepath.Join(blockedHome, "sessions", "2026"): []byte("block")})
	_, err = Materialize(t.Context(), cfg, nil, session, cwd)
	require.ErrorContains(t, err, "2026")
}

func TestMaterializeCodexMirror(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const page = "22222222-2222-4222-8222-222222222222"
	home, root, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	oldName := "rollout-2026-01-01T01-00-00-" + id + ".jsonl"
	newName := "rollout-2026-01-02T01-00-00-" + id + "_" + page + ".jsonl"
	old := codexPageBytes(id, "", 0)
	newPage := codexPageBytes(id, id, len(old))

	mirror := remotesync.MirrorDir(root, "remote")
	location := filepath.Join(mirror, "home", "codex", "sessions")
	oldPath := filepath.Join(location, "2026", "01", "01", oldName)
	newPath := filepath.Join(location, "2026", "01", "02", newName)
	writeTestFiles(t, map[string][]byte{oldPath: old, newPath: newPage})

	cfg := config.Config{DataDir: root, InstallationID: "local", LocalMachineName: "local", RemoteHosts: []config.RemoteHost{{Host: "remote"}}}
	stored := "remote:/home/codex/sessions/2026/01/01/" + oldName
	session := &db.Session{ID: "remote~codex:" + id, Agent: "codex", Machine: "remote", FilePath: &stored}

	result, err := Materialize(t.Context(), cfg, nil, session, cwd)
	require.NoError(t, err)
	assertInstalledBytes(t, result.Paths, [][]byte{old, newPage})

	t.Run("sibling archive and live compressed preference", func(t *testing.T) {
		archive := filepath.Join(filepath.Dir(location), "archived_sessions")
		archivedPath := filepath.Join(archive, oldName)
		for _, tc := range []struct {
			name           string
			compressedLive bool
		}{
			{"archived ancestor", false},
			{"live compressed before archived plain", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("CODEX_HOME", t.TempDir())
				require.NoError(t, os.RemoveAll(oldPath))
				require.NoError(t, os.RemoveAll(oldPath+".zst"))
				writeTestFiles(t, map[string][]byte{archivedPath: old})
				want := old
				if tc.compressedLive {
					encoder, err := zstd.NewWriter(nil)
					require.NoError(t, err)
					want = encoder.EncodeAll(old, nil)
					encoder.Close()
					require.NoError(t, os.WriteFile(oldPath+".zst", want, 0o600))
				}
				got, err := Materialize(t.Context(), cfg, nil, session, cwd)
				require.NoError(t, err)
				assertInstalledBytes(t, got.Paths, [][]byte{want, newPage})
			})
		}
	})

	t.Run("custom root isolates siblings and rejects escaping symlink", func(t *testing.T) {
		data := t.TempDir()
		customMirror := remotesync.MirrorDir(data, "remote")
		writeTestFiles(t, map[string][]byte{
			filepath.Join(customMirror, "x", "custom", "2026", "01", "01", oldName): old,
			filepath.Join(customMirror, "x", "custom", "2026", "01", "02", newName): newPage,
			filepath.Join(customMirror, "x", "other", "2026", "01", "02", newName):  []byte("unrelated conflict"),
		})
		t.Setenv("CODEX_HOME", t.TempDir())
		customStored := "remote:/x/custom/2026/01/01/" + oldName
		customSession := &db.Session{ID: "remote~codex:" + id, Agent: "codex", Machine: "remote", FilePath: &customStored}
		customCfg := config.Config{DataDir: data, RemoteHosts: []config.RemoteHost{{Host: "remote"}}}
		got, err := Materialize(t.Context(), customCfg, nil, customSession, cwd)
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{old, newPage})

		escape := filepath.Join(customMirror, "x", "escape")
		if err := os.Symlink(t.TempDir(), escape); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		escapedStored := "remote:/x/escape/2026/01/01/" + oldName
		customSession.FilePath = &escapedStored
		_, err = Materialize(t.Context(), customCfg, nil, customSession, cwd)
		require.ErrorContains(t, err, "outside mirror")
	})

	t.Run("pruned live sessions folder falls back to archived sibling", func(t *testing.T) {
		data := t.TempDir()
		prunedMirror := remotesync.MirrorDir(data, "remote")
		prunedArchive := filepath.Join(prunedMirror, "home", "codex", "archived_sessions")
		newerPage := append(
			codexPageBytes(id, id, len(old)),
			[]byte(`{"type":"event_msg","payload":{"type":"user_message","message":"archived after prune"}}`+"\n")...,
		)
		writeTestFiles(t, map[string][]byte{
			filepath.Join(prunedArchive, oldName): old,
			filepath.Join(prunedArchive, newName): newerPage,
		})
		t.Setenv("CODEX_HOME", t.TempDir())
		prunedCfg := config.Config{DataDir: data, RemoteHosts: []config.RemoteHost{{Host: "remote"}}}
		prunedStored := "remote:/home/codex/sessions/2026/01/01/" + oldName
		prunedSession := &db.Session{ID: "remote~codex:" + id, Agent: "codex", Machine: "remote", FilePath: &prunedStored}
		got, err := Materialize(t.Context(), prunedCfg, nil, prunedSession, cwd)
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{old, newerPage})

		// An escaping symlink at the missing live folder's parent is still rejected.
		escapedHome := filepath.Join(prunedMirror, "home", "escaped")
		if err := os.Symlink(t.TempDir(), escapedHome); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		escapedStored := "remote:/home/escaped/sessions/2026/01/01/" + oldName
		prunedSession.FilePath = &escapedStored
		_, err = Materialize(t.Context(), prunedCfg, nil, prunedSession, cwd)
		require.ErrorContains(t, err, "outside mirror")
	})
}

func TestMaterializeCodexS3(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const parent = "22222222-2222-4222-8222-222222222222"
	const root = "s3://test/host/raw/codex/sessions"
	const archivedRoot = "s3://test/host/raw/codex/archived_sessions"
	const key = "host/raw/codex/sessions/2026/01/01/rollout-2026-01-01T01-00-00-" + id + ".jsonl"
	const parentKey = "host/raw/codex/archived_sessions/rollout-2024-01-15T00-00-00-" + parent + ".jsonl"
	parentContent := codexPageBytes(parent, "", 0)
	content := codexPageBytes(id, parent, len(parentContent))

	var corrupt, unsafeSelected, unsafeFetched, foreignListed atomic.Bool
	unsafeKey := "host/raw/codex/sessions/2026/01/01/rollout-x\\..\\..\\..\\..\\escape-" + id + ".jsonl"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			w.Header().Set("Content-Type", "application/xml")
			switch r.URL.Query().Get("prefix") {
			case "host/raw/codex/archived_sessions/":
				_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key><Size>%d</Size></Contents></ListBucketResult>`, parentKey, len(parentContent))
			case "other/raw/codex/archived_sessions/":
				foreignListed.Store(true)
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			case "host/raw/codex/sessions/":
				listed := key
				if unsafeSelected.Load() {
					listed += ".zst"
				}
				_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key><Size>%d</Size></Contents>`, listed, len(content))
				if unsafeSelected.Load() {
					_, _ = fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>10</Size></Contents>`, unsafeKey)
				}
				_, _ = io.WriteString(w, `</ListBucketResult>`)
			default:
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			}
			return
		}
		switch r.URL.Path {
		case "/test/" + key:
			if corrupt.Load() {
				_, _ = io.WriteString(w, "corrupt")
				return
			}
			_, _ = w.Write(content)
		case "/test/" + parentKey:
			_, _ = w.Write(parentContent)
		default:
			unsafeFetched.Store(true)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("AWS_S3_ENDPOINT", server.URL)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
	t.Setenv("AWS_SESSION_TOKEN", "fixture")
	t.Setenv("CODEX_HOME", t.TempDir())

	uri := "s3://test/" + key
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root + "/", archivedRoot + "/"}}}
	session := &db.Session{ID: "host~codex:" + id, Agent: "codex", Machine: "host", FilePath: &uri}

	bad := *session
	bad.Machine, bad.ID = "other", "other~codex:"+id
	_, err := Materialize(t.Context(), cfg, nil, &bad, t.TempDir())
	require.ErrorContains(t, err, "source identity differs")

	bad = *session
	bad.ID = "remote~codex:" + id
	_, err = Materialize(t.Context(), cfg, nil, &bad, t.TempDir())
	require.ErrorContains(t, err, "source host differs")

	result, err := Materialize(t.Context(), cfg, nil, session, t.TempDir())
	require.NoError(t, err)
	assertInstalledBytes(t, result.Paths, [][]byte{parentContent, content})

	t.Run("foreign ancestor refused", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("CODEX_HOME", home)
		scoped := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root, "s3://test/other/raw/codex/archived_sessions/"}}}
		_, err := Materialize(t.Context(), scoped, nil, session, t.TempDir())
		require.ErrorContains(t, err, "missing Codex ancestor")
		assert.False(t, foreignListed.Load())
		entries, err := os.ReadDir(home)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	unsafeSelected.Store(true)
	t.Setenv("CODEX_HOME", t.TempDir())
	_, err = Materialize(t.Context(), cfg, nil, session, t.TempDir())
	require.ErrorContains(t, err, "invalid selected Codex S3 path")
	assert.False(t, unsafeFetched.Load())
	unsafeSelected.Store(false)

	t.Setenv("CODEX_HOME", t.TempDir())
	corrupt.Store(true)
	_, err = Materialize(t.Context(), cfg, nil, session, t.TempDir())
	require.ErrorContains(t, err, "metadata")
}

func TestMaterializeCodexCrossRootAndInstallSafety(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const parent = "22222222-2222-4222-8222-222222222222"
	root := t.TempDir()
	missing := filepath.Join(root, "2026", "01", "01", "rollout-2026-01-01T01-00-00-"+id+".jsonl")
	cfg := config.Config{InstallationID: "local", LocalMachineName: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	session := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: "local", FilePath: &missing}
	_, err := Materialize(t.Context(), cfg, nil, session, t.TempDir())
	require.ErrorContains(t, err, "unavailable")

	// Sibling archive pairing (including across symlinked parent) + conflict check.
	base, home := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	live, archived := filepath.Join(base, "sessions"), filepath.Join(base, "archived_sessions")
	page := filepath.Join(live, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
	ancestor := filepath.Join(archived, "rollout-2024-01-15T00-00-00-"+parent+".jsonl")
	ancestorBytes := codexPageBytes(parent, "", 0)
	pageBytes := codexPageBytes(id, parent, len(ancestorBytes))
	writeTestFiles(t, map[string][]byte{
		page:     pageBytes,
		ancestor: ancestorBytes,
		filepath.Join(home, "archived_sessions", "other-date", filepath.Base(ancestor)): ancestorBytes,
	})
	cfg.AgentDirs[parser.AgentCodex] = []string{live, archived}
	session.FilePath = &page
	res, err := Materialize(t.Context(), cfg, nil, session, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, codexResumeCommand(id, res.Cwd, home, runtime.GOOS == "windows"), res.Command)

	// Different ancestor bytes in archived_sessions fail before creating sessions/.
	home = t.TempDir()
	t.Setenv("CODEX_HOME", home)
	conflict := filepath.Join(home, "archived_sessions", "other-date", filepath.Base(ancestor)+".zst")
	writeTestFiles(t, map[string][]byte{conflict: []byte("different")})
	_, err = Materialize(t.Context(), cfg, nil, session, t.TempDir())
	require.ErrorIs(t, err, errDestinationDiffers)
	_, err = os.Stat(filepath.Join(home, "sessions"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// Linked date directories are rejected; linked sessions root is allowed.
	t.Run("linked date dirs vs linked root", func(t *testing.T) {
		destHome, outside := t.TempDir(), t.TempDir()
		t.Setenv("CODEX_HOME", destHome)
		link := filepath.Join(destHome, "sessions", "2026")
		require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, err := Materialize(t.Context(), cfg, nil, session, t.TempDir())
		require.ErrorContains(t, err, "invalid native Codex destination")
		entries, err := os.ReadDir(outside)
		require.NoError(t, err)
		assert.Empty(t, entries)

		destHome, target := t.TempDir(), t.TempDir()
		t.Setenv("CODEX_HOME", destHome)
		require.NoError(t, os.Symlink(target, filepath.Join(destHome, "sessions")))
		got, err := Materialize(t.Context(), cfg, nil, session, t.TempDir())
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{ancestorBytes, pageBytes})
	})

	// Resume command quoting (POSIX and PowerShell, with and without CODEX_HOME).
	assert.Equal(t, "codex resume thread -C '/work dir'", codexResumeCommand("thread", "/work dir", "", false))
	assert.Equal(t, "CODEX_HOME='/codex home' codex resume thread -C '/work dir'", codexResumeCommand("thread", "/work dir", "/codex home", false))
	assert.Equal(t, "& { $oldHome = $env:CODEX_HOME; try { $env:CODEX_HOME = 'C:\\codex home'; codex resume 'thread' -C 'C:\\work dir' } finally { $env:CODEX_HOME = $oldHome } }", codexResumeCommand("thread", `C:\work dir`, `C:\codex home`, true))

	// Linked live storage pairs with its configured home's local archive via
	// preserved ProviderMetadata while respecting machine ownership.
	t.Run("linked live storage pairs with home-local archive", func(t *testing.T) {
		const newerArchivedRollout = "44444444-4444-4444-8444-444444444444"
		configuredHome := t.TempDir()
		externalLive := filepath.Join(t.TempDir(), "shared-live")
		homeArchive := filepath.Join(configuredHome, "archived_sessions")
		require.NoError(t, os.MkdirAll(externalLive, 0o700))
		if err := os.Symlink(externalLive, filepath.Join(configuredHome, "sessions")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		liveFile := filepath.Join(externalLive, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
		archFile := filepath.Join(homeArchive, "rollout-2024-01-15T00-00-00-"+parent+".jsonl")
		newerArchFile := filepath.Join(homeArchive, "rollout-2026-01-02T00-00-00-"+id+"_"+newerArchivedRollout+".jsonl")
		newerArchBytes := append(
			codexPageBytes(id, id, len(pageBytes)),
			[]byte(`{"type":"event_msg","payload":{"type":"user_message","message":"paired archive"}}`+"\n")...,
		)
		writeTestFiles(t, map[string][]byte{
			liveFile:      pageBytes,
			archFile:      ancestorBytes,
			newerArchFile: newerArchBytes,
		})

		linkedCfg := config.Config{
			InstallationID:   "local",
			LocalMachineName: "local",
			AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {externalLive, homeArchive}},
			ProviderMetadata: map[parser.AgentType]map[string][]string{
				parser.AgentCodex: {
					externalLive: {configuredHome},
					homeArchive:  {configuredHome},
				},
			},
		}
		linkedSession := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: "local", FilePath: &liveFile}
		t.Setenv("CODEX_HOME", t.TempDir())
		got, err := Materialize(t.Context(), linkedCfg, nil, linkedSession, t.TempDir())
		require.NoError(t, err)
		// Newest-page selection only checks paired home roots (never cross-home
		// fallback), so installing newerArchFile proves ProviderMetadata pairing.
		assertInstalledBytes(t, got.Paths, [][]byte{ancestorBytes, pageBytes, newerArchBytes})
		assert.Equal(t, filepath.Base(newerArchFile), filepath.Base(got.Paths[len(got.Paths)-1]))

		// If the home-local archive belongs to another machine, ownership blocks it.
		linkedCfg.SourceMachines = map[parser.AgentType]map[string]string{
			parser.AgentCodex: {
				externalLive: "local",
				homeArchive:  "other-machine",
			},
		}
		t.Setenv("CODEX_HOME", t.TempDir())
		_, err = Materialize(t.Context(), linkedCfg, nil, linkedSession, t.TempDir())
		require.ErrorContains(t, err, "missing Codex ancestor")
	})

	// Earlier history in another configured home on the same machine resolves
	// missing ancestors while keeping newest-page selection in the original home
	// and rejecting ambiguous or foreign-machine matches.
	t.Run("cross-home ancestor fallback on same machine", func(t *testing.T) {
		const newerRollout = "33333333-3333-4333-8333-333333333333"
		homeA, homeB, homeC := t.TempDir(), t.TempDir(), t.TempDir()
		liveA := filepath.Join(homeA, "sessions")
		liveB, archB := filepath.Join(homeB, "sessions"), filepath.Join(homeB, "archived_sessions")
		liveC := filepath.Join(homeC, "sessions")
		childFile := filepath.Join(liveA, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
		parentB := filepath.Join(liveB, "2024", "01", "15", "rollout-2024-01-15T00-00-00-"+parent+".jsonl")
		parentArchB := filepath.Join(archB, "rollout-2024-01-15T00-00-00-"+parent+".jsonl")
		newerInB := filepath.Join(liveB, "2026", "02", "01", "rollout-2026-02-01T00-00-00-"+id+"_"+newerRollout+".jsonl")
		parentC := filepath.Join(liveC, "2024", "01", "15", "rollout-2024-01-15T00-00-00-"+parent+".jsonl")
		newerInBBytes := append(
			codexPageBytes(id, parent, len(ancestorBytes)),
			[]byte(`{"type":"event_msg","payload":{"type":"user_message","message":"homeB"}}`+"\n")...,
		)
		writeTestFiles(t, map[string][]byte{
			childFile:   pageBytes,
			parentB:     ancestorBytes,
			parentArchB: []byte("archived copy"),
			newerInB:    newerInBBytes,
		})
		crossCfg := config.Config{
			InstallationID:   "local",
			LocalMachineName: "local",
			AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {liveA, liveB, archB}},
		}
		crossSession := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: "local", FilePath: &childFile}
		t.Setenv("CODEX_HOME", t.TempDir())
		got, err := Materialize(t.Context(), crossCfg, nil, crossSession, t.TempDir())
		require.NoError(t, err)
		// Resolves live parent from homeB (over homeB's archive) and ignores the
		// newer page of thread id in homeB because newest stays in homeA.
		assertInstalledBytes(t, got.Paths, [][]byte{ancestorBytes, pageBytes})
		assert.Equal(t, filepath.Base(childFile), filepath.Base(got.Paths[len(got.Paths)-1]))

		// Equal-ranked ancestor in a third home on the same machine is ambiguous.
		writeTestFiles(t, map[string][]byte{parentC: ancestorBytes})
		crossCfg.AgentDirs[parser.AgentCodex] = []string{liveA, liveB, archB, liveC}
		t.Setenv("CODEX_HOME", t.TempDir())
		_, err = Materialize(t.Context(), crossCfg, nil, crossSession, t.TempDir())
		require.ErrorContains(t, err, "ambiguous Codex rollout")

		// Another machine's home is excluded from ancestor lookup.
		crossCfg.AgentDirs[parser.AgentCodex] = []string{liveA, liveB}
		crossCfg.SourceMachines = map[parser.AgentType]map[string]string{
			parser.AgentCodex: {liveA: "local", liveB: "other-machine"},
		}
		t.Setenv("CODEX_HOME", t.TempDir())
		_, err = Materialize(t.Context(), crossCfg, nil, crossSession, t.TempDir())
		require.ErrorContains(t, err, "missing Codex ancestor")
	})

	// Sibling custom Codex directories sharing a parent stay isolated when
	// loaded through config.LoadReadOnlyFor (which populates ProviderMetadata
	// with each root's parent directory).
	t.Run("sibling custom dirs stay isolated under loaded config", func(t *testing.T) {
		const newerRollout = "55555555-5555-4555-8555-555555555555"
		dataDir := t.TempDir()
		sharedParent := t.TempDir()
		customA := filepath.Join(sharedParent, "profile-a")
		customB := filepath.Join(sharedParent, "profile-b")
		fileA := filepath.Join(customA, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
		dupInB := filepath.Join(customB, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
		newerInB := filepath.Join(customB, "2026", "02", "01", "rollout-2026-02-01T00-00-00-"+id+"_"+newerRollout+".jsonl")
		onlyA := codexPageBytes(id, "", 0)
		otherB := append(codexPageBytes(id, "", 0), []byte(`{"type":"event_msg","payload":{"type":"user_message","message":"profile-b"}}`+"\n")...)
		writeTestFiles(t, map[string][]byte{
			fileA:    onlyA,
			dupInB:   otherB,
			newerInB: codexPageBytes(id, id, len(otherB)),
		})
		const installID = "0123456789abcdef0123456789abcdef"
		writeTestFiles(t, map[string][]byte{
			filepath.Join(dataDir, "telemetry-install-id"): []byte(installID),
			filepath.Join(dataDir, "config.toml"):          []byte(fmt.Sprintf("[agents.codex]\ndirs = [%q, %q]\n", customA, customB)),
		})
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		t.Setenv("CODEX_HOME", t.TempDir())
		t.Setenv("CODEX_SESSIONS_DIR", "")
		loadedCfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		require.NoError(t, err)
		require.NotEmpty(t, loadedCfg.ProviderMetadata[parser.AgentCodex])
		customSession := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: installID, FilePath: &fileA}
		got, err := Materialize(t.Context(), loadedCfg, nil, customSession, t.TempDir())
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{onlyA})
		assert.Equal(t, filepath.Base(fileA), filepath.Base(got.Paths[0]))
	})

	// When archived_sessions symlinks to a directory with another basename,
	// ProviderMetadata still classifies it as archived so live copies win.
	t.Run("symlinked archived_sessions retains archived rank", func(t *testing.T) {
		configuredHome := t.TempDir()
		liveDir := filepath.Join(configuredHome, "sessions")
		coldArchive := filepath.Join(t.TempDir(), "cold-storage")
		require.NoError(t, os.MkdirAll(liveDir, 0o700))
		require.NoError(t, os.MkdirAll(coldArchive, 0o700))
		if err := os.Symlink(coldArchive, filepath.Join(configuredHome, "archived_sessions")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		liveBytes := append(codexPageBytes(id, "", 0), []byte(`{"type":"event_msg","payload":{"type":"user_message","message":"live"}}`+"\n")...)
		archBytes := append(codexPageBytes(id, "", 0), []byte(`{"type":"event_msg","payload":{"type":"user_message","message":"archived"}}`+"\n")...)
		liveFile := filepath.Join(liveDir, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
		archFile := filepath.Join(coldArchive, "rollout-2026-01-01T00-00-00-"+id+".jsonl")
		writeTestFiles(t, map[string][]byte{liveFile: liveBytes, archFile: archBytes})

		linkedArchCfg := config.Config{
			InstallationID:   "local",
			LocalMachineName: "local",
			AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {liveDir, coldArchive}},
			ProviderMetadata: map[parser.AgentType]map[string][]string{
				parser.AgentCodex: {
					liveDir:     {configuredHome},
					coldArchive: {configuredHome},
				},
			},
		}
		s := &db.Session{ID: "codex:" + id, Agent: "codex", Machine: "local", FilePath: &liveFile}
		t.Setenv("CODEX_HOME", t.TempDir())
		got, err := Materialize(t.Context(), linkedArchCfg, nil, s, t.TempDir())
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{liveBytes})

		// A live compressed copy also beats a plain copy in the symlinked archive.
		liveZst := liveFile + ".zst"
		encoder, err := zstd.NewWriter(nil)
		require.NoError(t, err)
		liveZstBytes := encoder.EncodeAll(liveBytes, nil)
		require.NoError(t, encoder.Close())
		require.NoError(t, os.Remove(liveFile))
		writeTestFiles(t, map[string][]byte{liveZst: liveZstBytes})
		s.FilePath = &liveZst
		t.Setenv("CODEX_HOME", t.TempDir())
		got, err = Materialize(t.Context(), linkedArchCfg, nil, s, t.TempDir())
		require.NoError(t, err)
		assertInstalledBytes(t, got.Paths, [][]byte{liveZstBytes})
		assert.Equal(t, filepath.Base(liveZst), filepath.Base(got.Paths[0]))
	})
}
