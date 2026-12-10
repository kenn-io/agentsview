package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaunchOpenerSurvivesRequestCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	completed := filepath.Join(dir, "completed")
	bin := filepath.Join(dir, "editor")
	require.NoError(t, exec.CommandContext(t.Context(), "mkfifo", release).Run())
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
IFS= read -r _ < "$1/release"
printf completed > "$1/completed"
`), 0o755))
	releaseFile, err := os.OpenFile(release, os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = releaseFile.WriteString("\n")
		_ = releaseFile.Close()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, launchOpener(ctx, Opener{Kind: "editor", Bin: bin}, dir))
	cancel()
	_, err = releaseFile.WriteString("release\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := os.Stat(completed)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
}

func TestLaunchOpenerRejectsCancelledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, launchOpener(ctx, Opener{Kind: "editor", Bin: "unused"}, t.TempDir()), context.Canceled)
}

func TestOpenerCandidatesFor(t *testing.T) {
	ids := func(cs []openerCandidate, keep func(openerCandidate) bool) []string {
		var out []string
		for _, c := range cs {
			if keep(c) {
				out = append(out, c.id)
			}
		}
		return out
	}
	notFiles := func(c openerCandidate) bool { return c.kind != "files" }

	for _, tc := range []struct {
		name       string
		systemRoot string
		wantExe    string
	}{
		{"windows with SystemRoot", `D:\Win`, `D:\Win\explorer.exe`},
		{"windows without SystemRoot", "", `C:\Windows\explorer.exe`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SystemRoot", tc.systemRoot)
			got := openerCandidatesFor("windows")

			var files []openerCandidate
			for _, c := range got {
				if c.kind == "files" {
					files = append(files, c)
				}
			}
			require.Len(t, files, 1)
			assert.Equal(t, "explorer", files[0].id)
			assert.Equal(t, "Explorer", files[0].name)
			assert.Equal(t, tc.wantExe, files[0].bins[0])

			assert.Equal(t, ids(openerCandidates, notFiles), ids(got, notFiles))
		})
	}

	t.Run("darwin", func(t *testing.T) {
		assert.Equal(t, darwinOpenerCandidates, openerCandidatesFor("darwin"))
	})
}

func TestDetectOpenersFindsExplorerWithoutPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Explorer exists only on Windows")
	}
	t.Setenv("PATH", t.TempDir())

	openerCacheMu.Lock()
	previous, previousTime := openerCache, openerCacheAt
	openerCache, openerCacheAt = nil, time.Time{}
	openerCacheMu.Unlock()
	t.Cleanup(func() {
		openerCacheMu.Lock()
		openerCache, openerCacheAt = previous, previousTime
		openerCacheMu.Unlock()
	})

	var explorer *Opener
	for _, o := range detectOpeners() {
		if o.ID == "explorer" {
			explorer = &o
			break
		}
	}
	require.NotNil(t, explorer, "Explorer should be found under SystemRoot")
	assert.Equal(t, "files", explorer.Kind)
}

func writeFakeEditor(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
}

func TestFindOpenersUsesBundleCLIWhenCommandMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	t.Setenv("PATH", filepath.Join(root, "empty"))
	bundle := filepath.Join(root, "Fake.app", "bin", "fake-editor")
	writeFakeEditor(t, bundle)

	got := findOpeners([]openerCandidate{
		{"fake", "Fake", "editor", []string{"fake-editor", bundle}, ""},
	})

	require.Len(t, got, 1)
	assert.Equal(t, "fake", got[0].ID)
	assert.Equal(t, bundle, got[0].Bin)
}

func TestFindOpenersPrefersPathCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	pathDir := filepath.Join(root, "bin")
	t.Setenv("PATH", pathDir)
	onPath := filepath.Join(pathDir, "fake-editor")
	writeFakeEditor(t, onPath)
	bundle := filepath.Join(root, "Fake.app", "bin", "fake-editor")
	writeFakeEditor(t, bundle)

	got := findOpeners([]openerCandidate{
		{"fake", "Fake", "editor", []string{"fake-editor", bundle}, ""},
	})

	require.Len(t, got, 1)
	assert.Equal(t, onPath, got[0].Bin)
}
