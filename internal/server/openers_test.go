package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaunchOpenerSurvivesRequestCancellation(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

			assert.Equal(t, append(ids(openerCandidates, notFiles), "windows-terminal"), ids(got, notFiles))
		})
	}

	t.Run("darwin", func(t *testing.T) {
		assert.Equal(t, darwinOpenerCandidates, openerCandidatesFor("darwin"))
	})
}

func TestWindowsTerminalOpener(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	bin := filepath.Join(binDir, "wt.exe")
	openers := findOpeners(openerCandidatesFor("windows"))
	for _, o := range openers {
		assert.NotEqual(t, "windows-terminal", o.ID)
	}
	require.NoError(t, os.WriteFile(bin, []byte("fixture"), 0o755))
	openers = findOpeners(openerCandidatesFor("windows"))
	var terminal *Opener
	for _, o := range openers {
		if o.ID == "windows-terminal" {
			terminal = &o
		}
	}
	require.NotNil(t, terminal)
	assert.Equal(t, "Windows Terminal", terminal.Name)
	assert.Equal(t, "editor", terminal.Kind)
}

func TestLaunchWindowsTerminalFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "wt.exe")
	out := filepath.Join(root, "args")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OUTPUT\"\n"), 0o755))
	t.Setenv("OUTPUT", out)
	for _, tc := range []struct{ dir, want string }{
		{`C:\work`, `C:\work`},
		{`C:\my project\folder`, `C:\my project\folder`},
		{`C:\work\one;two`, `C:\work\one\;two`},
		{`C:\work\;folder`, `C:\work\\;folder`},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			_ = os.Remove(out)
			require.NoError(t, launchOpener(t.Context(), Opener{ID: "windows-terminal", Kind: "editor", Bin: bin}, tc.dir))
			require.Eventually(t, func() bool {
				data, err := os.ReadFile(out)
				return err == nil && string(data) == "-d\n"+tc.want+"\n"
			}, 5*time.Second, 5*time.Millisecond)
		})
	}
}

func TestDetectOpenersFindsExplorerWithoutPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Explorer exists only on Windows")
	}
	t.Setenv("PATH", t.TempDir())

	resetOpenerCache(t)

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

func TestDetectOpenersRefreshesPathOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PATH is only refreshed on Windows")
	}
	t.Setenv("PATH", t.TempDir())
	resetOpenerCache(t)

	detectOpeners()

	system32 := filepath.Join(os.Getenv("SystemRoot"), "System32")
	assert.True(t, slices.ContainsFunc(
		filepath.SplitList(os.Getenv("PATH")),
		func(entry string) bool {
			return strings.EqualFold(filepath.Clean(entry), system32)
		},
	), "PATH should include System32 again")
}

func resetOpenerCache(t *testing.T) {
	t.Helper()
	openerCacheMu.Lock()
	previous, previousTime := openerCache, openerCacheAt
	openerCache, openerCacheAt = nil, time.Time{}
	openerCacheMu.Unlock()
	t.Cleanup(func() {
		openerCacheMu.Lock()
		openerCache, openerCacheAt = previous, previousTime
		openerCacheMu.Unlock()
	})
}

func TestFindOpenersMacEditorBundles(t *testing.T) {
	// Expected bundles are listed here, apart from the candidate
	// table, so dropping one from the table fails this test.
	want := []struct{ id, bundle string }{
		{"cursor", "Cursor.app"},
		{"cursor", "Grok Build.app"},
		{"vscode", "Visual Studio Code.app"},
		{"zed", "Zed.app"},
		{"sublime", "Sublime Text.app"},
	}
	// shipped returns the table's entry for id, looking for apps
	// under root instead of /Applications.
	shipped := func(t *testing.T, id, root string) openerCandidate {
		t.Helper()
		var cand openerCandidate
		for _, c := range darwinOpenerCandidates {
			if c.id == id {
				cand = c
			}
		}
		require.NotEmpty(t, cand.id)
		bins := make([]string, len(cand.bins))
		for i, b := range cand.bins {
			bins[i] = strings.Replace(b, "/Applications", root, 1)
		}
		cand.bins = bins
		return cand
	}
	for _, w := range want {
		t.Run(w.id+"/"+w.bundle, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", t.TempDir())
			bundle := filepath.Join(root, w.bundle)
			require.NoError(t, os.MkdirAll(bundle, 0o755))
			got := findOpeners([]openerCandidate{shipped(t, w.id, root)})
			require.Len(t, got, 1)
			assert.Equal(t, root+"/"+w.bundle, got[0].Bin)
		})
	}
	t.Run("PATH command wins over bundle", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test fixture uses a POSIX executable script")
		}
		root := t.TempDir()
		bindir := t.TempDir()
		t.Setenv("PATH", bindir)
		subl := filepath.Join(bindir, "subl")
		require.NoError(t, os.WriteFile(subl, []byte("#!/bin/sh\n"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "Sublime Text.app"), 0o755))
		got := findOpeners([]openerCandidate{shipped(t, "sublime", root)})
		require.Len(t, got, 1)
		assert.Equal(t, subl, got[0].Bin)
	})
}

func TestFindOpenersXcode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	var candidate openerCandidate
	for _, c := range darwinOpenerCandidates {
		if c.id == "xcode" {
			candidate = c
		}
	}
	require.NotEmpty(t, candidate.id)
	candidate.bins = append(candidate.bins, "xed")
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("APP_PATH", "")
	t.Setenv("FAIL_LOOKUP", "")
	oldScript := macOSScript
	macOSScript = filepath.Join(t.TempDir(), "osascript")
	t.Cleanup(func() { macOSScript = oldScript })
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "xed"), []byte("fixture"), 0o755))
	require.NoError(t, os.WriteFile(macOSScript, []byte("#!/bin/sh\n[ \"$5\" = com.apple.dt.Xcode ] || exit 1\nprintf '%s\\n' \"$APP_PATH\"\n[ \"$FAIL_LOOKUP\" != 1 ] || exit 1\n"), 0o755))
	assert.Empty(t, findOpeners([]openerCandidate{candidate}))
	path := filepath.Join(t.TempDir(), "Xcode-beta.app")
	t.Setenv("APP_PATH", path)
	assert.Empty(t, findOpeners([]openerCandidate{candidate}))
	require.NoError(t, os.Mkdir(path, 0o755))
	got := findOpeners([]openerCandidate{candidate})
	require.Len(t, got, 1)
	assert.Equal(t, path, got[0].Bin)
	t.Setenv("FAIL_LOOKUP", "1")
	assert.Empty(t, findOpeners([]openerCandidate{candidate}))
}

func TestLaunchXcodeWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	out := filepath.Join(root, "args")
	xed := filepath.Join(root, "xed")
	require.NoError(t, os.WriteFile(xed, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OUTPUT\"\n"), 0o755))
	bundle := filepath.Join(root, "Xcode.app")
	require.NoError(t, os.Mkdir(bundle, 0o755))
	script := filepath.Join(root, "osascript")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$APP_PATH\"\n"), 0o755))
	oldScript, oldXed := macOSScript, macOSXed
	macOSScript, macOSXed = script, xed
	t.Cleanup(func() { macOSScript, macOSXed = oldScript, oldXed })
	t.Setenv("APP_PATH", bundle)
	t.Setenv("OUTPUT", out)
	dir := filepath.Join(root, "my project")
	require.NoError(t, os.Mkdir(dir, 0o755))
	openers := findOpeners([]openerCandidate{{id: "xcode", name: "Xcode", kind: "editor"}})
	require.Len(t, openers, 1)
	require.NoError(t, launchOpener(t.Context(), openers[0], dir))
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(out)
		return err == nil && string(data) == dir+"\n"
	}, 5*time.Second, 5*time.Millisecond)
}

func TestLaunchXcodeUsesDetectedDeveloperDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	bundle := filepath.Join(root, "Xcode-beta.app")
	require.NoError(t, os.Mkdir(bundle, 0o755))
	script := filepath.Join(root, "osascript")
	xed := filepath.Join(root, "xed")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$APP_PATH\"\n"), 0o755))
	require.NoError(t, os.WriteFile(xed, []byte("#!/bin/sh\n[ \"$DEVELOPER_DIR\" = \"$APP_PATH/Contents/Developer\" ] || exit 1\n[ \"$1\" = \"$PROJECT_DIR\" ] || exit 2\n[ \"$FAIL_XED\" != 1 ] || exit 3\n"), 0o755))
	oldScript, oldXed := macOSScript, macOSXed
	macOSScript, macOSXed = script, xed
	t.Cleanup(func() { macOSScript, macOSXed = oldScript, oldXed })
	t.Setenv("APP_PATH", bundle)
	t.Setenv("DEVELOPER_DIR", "/Library/Developer/CommandLineTools")
	t.Setenv("PROJECT_DIR", filepath.Join(root, "my project"))
	t.Setenv("FAIL_XED", "")
	openers := findOpeners([]openerCandidate{{id: "xcode", name: "Xcode", kind: "editor"}})
	require.Len(t, openers, 1)
	require.NoError(t, launchOpener(t.Context(), openers[0], os.Getenv("PROJECT_DIR")))
	t.Setenv("FAIL_XED", "1")
	assert.Error(t, launchOpener(t.Context(), openers[0], os.Getenv("PROJECT_DIR")))
}

func TestCodexDesktopApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	root := t.TempDir()
	previousPath := plutilPath
	plutilPath = filepath.Join(root, "plutil")
	t.Cleanup(func() { plutilPath = previousPath })
	require.NoError(t, os.WriteFile(plutilPath, []byte("#!/bin/sh\ncat \"$6\"\n"), 0o755))

	for _, tc := range []struct {
		name string
		apps map[string]string
		want string
	}{
		{"ChatGPT app", map[string]string{"first/ChatGPT.app": "com.openai.codex"}, "first/ChatGPT.app"},
		{"Codex app", map[string]string{"first/Codex.app": "com.openai.codex"}, "first/Codex.app"},
		{"chat app", map[string]string{"first/ChatGPT.app": "com.openai.chat"}, ""},
		{"no apps", nil, ""},
		{"second directory", map[string]string{"second/Codex.app": "com.openai.codex"}, "second/Codex.app"},
		{"first directory wins", map[string]string{"first/Codex.app": "com.openai.codex", "second/ChatGPT.app": "com.openai.codex"}, "first/Codex.app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for app, id := range tc.apps {
				plist := filepath.Join(dir, app, "Contents", "Info.plist")
				require.NoError(t, os.MkdirAll(filepath.Dir(plist), 0o755))
				require.NoError(t, os.WriteFile(plist, []byte(id), 0o644))
			}
			want := ""
			if tc.want != "" {
				want = filepath.Join(dir, tc.want)
			}
			assert.Equal(t, want, codexDesktopApp([]string{filepath.Join(dir, "first"), filepath.Join(dir, "second")}))
		})
	}
}

func TestDetectOpenersCodexDesktop(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("non-macOS behavior")
	}
	resetOpenerCache(t)
	assert.Contains(t, detectOpeners(), Opener{ID: "codex-desktop", Name: "Codex Desktop", Kind: "action"})
}

func TestLaunchOpenerEditorBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	fakeOpen := func(t *testing.T, script string) {
		t.Helper()
		bindir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(bindir, "open"), []byte(script), 0o755))
		oldOpen := macOSOpen
		macOSOpen = filepath.Join(bindir, "open")
		t.Cleanup(func() { macOSOpen = oldOpen })
		t.Setenv("PATH", t.TempDir())
	}

	t.Run("uses open -a", func(t *testing.T) {
		root := t.TempDir()
		out := filepath.Join(root, "args")
		fakeOpen(t, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+out+"\"\n")
		dir := filepath.Join(t.TempDir(), "my project")
		require.NoError(t, os.Mkdir(dir, 0o755))
		bundle := "/Applications/Visual Studio Code.app"
		require.NoError(t, launchOpener(t.Context(), Opener{Kind: "editor", Bin: bundle}, dir))
		got, err := os.ReadFile(out)
		require.NoError(t, err)
		assert.Equal(t, "-a\n"+bundle+"\n"+dir+"\n", string(got))
	})

	t.Run("reports open failure", func(t *testing.T) {
		fakeOpen(t, "#!/bin/sh\necho 'Unable to find application' >&2\nexit 1\n")
		err := launchOpener(t.Context(),
			Opener{Kind: "editor", Bin: "/Applications/Gone.app"}, t.TempDir())
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
	})
}
