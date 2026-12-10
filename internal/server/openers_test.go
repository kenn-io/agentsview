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

// rootedCandidate returns the shipped macOS candidate with id, with its
// absolute bundle paths moved under root.
func rootedCandidate(t *testing.T, id, root string) openerCandidate {
	t.Helper()
	for _, c := range darwinOpenerCandidates {
		if c.id != id {
			continue
		}
		bins := make([]string, len(c.bins))
		for i, b := range c.bins {
			bins[i] = b
			if filepath.IsAbs(b) {
				bins[i] = filepath.Join(root, b)
			}
		}
		c.bins = bins
		return c
	}
	t.Fatalf("no macOS candidate %q", id)
	return openerCandidate{}
}

func TestDarwinEditorsFoundAndLaunchedFromAppBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	for _, tc := range []struct{ name, id, bundle string }{
		{"vscode", "vscode", "/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code"},
		{"cursor", "cursor", "/Applications/Cursor.app/Contents/Resources/app/bin/cursor"},
		{"cursor-bundled-code", "cursor", "/Applications/Cursor.app/Contents/Resources/app/bin/code"},
		{"cursor-grok-build", "cursor", "/Applications/Grok Build.app/Contents/Resources/app/bin/code"},
		{"zed", "zed", "/Applications/Zed.app/Contents/MacOS/cli"},
		{"sublime", "sublime", "/Applications/Sublime Text.app/Contents/SharedSupport/bin/subl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", filepath.Join(root, "empty"))
			c := rootedCandidate(t, tc.id, root)
			bin := filepath.Join(root, tc.bundle)
			require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
			out := filepath.Join(root, "launched")
			require.NoError(t, os.WriteFile(bin,
				[]byte("#!/bin/sh\nprintf %s \"$1\" > \""+out+"\"\n"), 0o755))

			got := findOpeners([]openerCandidate{c})

			require.Len(t, got, 1)
			assert.Equal(t, tc.id, got[0].ID)
			assert.Equal(t, bin, got[0].Bin)
			if tc.id == "cursor" && runtime.GOOS == "darwin" {
				return // launched through `open -a`; see the Cursor test below
			}
			dir := t.TempDir()
			require.NoError(t, launchOpener(t.Context(), got[0], dir))
			require.Eventually(t, func() bool {
				b, err := os.ReadFile(out)
				return err == nil && string(b) == dir
			}, 5*time.Second, 5*time.Millisecond)
		})
	}
}

func TestDarwinEditorPrefersPathCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	pathDir := filepath.Join(root, "bin")
	t.Setenv("PATH", pathDir)
	onPath := filepath.Join(pathDir, "subl")
	writeFakeEditor(t, onPath)
	writeFakeEditor(t, filepath.Join(root,
		"/Applications/Sublime Text.app/Contents/SharedSupport/bin/subl"))

	got := findOpeners([]openerCandidate{rootedCandidate(t, "sublime", root)})

	require.Len(t, got, 1)
	assert.Equal(t, onPath, got[0].Bin)
}

func TestCursorBundledLauncherKeepsFolderWithSpacesIntact(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "Applications/Cursor.app/Contents/Resources/app/bin/code")
	writeFakeEditor(t, bin)
	link := filepath.Join(root, "bin", "cursor")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(bin, link))
	dir := "/work/my project"
	app := filepath.Join(root, "Applications/Cursor.app")

	for _, b := range []string{bin, link} {
		assert.Equal(t, app, cursorBundleApp(b))
	}
	assert.Equal(t, "", cursorBundleApp("/usr/local/bin/cursor"))

	if runtime.GOOS == "darwin" {
		cmd := editorCommand(t.Context(), Opener{ID: "cursor", Bin: link}, dir)
		assert.Equal(t, []string{"open", "-a", app, dir}, cmd.Args)
	}
	cmd := editorCommand(t.Context(), Opener{ID: "vscode", Bin: bin}, dir)
	assert.Equal(t, []string{bin, dir}, cmd.Args)
}
