package chromehost

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissingProgram(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "bin's agentsview")
	path := LauncherPath(dir)
	socket, err := SocketPath(dir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	write := func(body string) { t.Helper(); require.NoError(t, os.WriteFile(path, []byte(body), 0o600)) }
	write(BuildLauncher(program, socket, runtime.GOOS))
	got, err := MissingProgram(dir)
	require.NoError(t, err)
	assert.Equal(t, program, got)
	require.NoError(t, os.WriteFile(program, nil, 0o600))
	got, err = MissingProgram(dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	write(BuildLauncher(program, socket, runtime.GOOS) + "# custom\n")
	got, err = MissingProgram(dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	require.NoError(t, os.Remove(path))
	got, err = MissingProgram(dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	if runtime.GOOS != "windows" {
		write(BuildLauncher(filepath.Join(program, "child"), socket, runtime.GOOS))
		got, err = MissingProgram(dir)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(program, "child"), got)
	}
}

func TestMissingProgramWithoutUsableSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses a different temporary directory environment")
	}
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 100))
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("TMPDIR", dir)
	_, err := SocketPath(dir)
	require.Error(t, err)
	path := LauncherPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	program := filepath.Join(dir, "missing")
	require.NoError(t, os.WriteFile(path, []byte(BuildLauncher(program, "old socket", runtime.GOOS)), 0o600))
	got, err := MissingProgram(dir)
	require.NoError(t, err)
	assert.Equal(t, program, got)
}

func TestMissingLauncherProgram(t *testing.T) {
	dir := t.TempDir()
	socket, err := SocketPath(dir)
	require.NoError(t, err)
	present := filepath.Join(dir, "present")
	require.NoError(t, os.WriteFile(present, nil, 0o600))
	unreadable := filepath.Join(dir, "unreadable")
	require.NoError(t, os.Mkdir(unreadable, 0o700))
	require.NoError(t, os.Chmod(unreadable, 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(unreadable, 0o700)) })
	for _, platform := range []string{"linux", "windows"} {
		for _, tt := range []struct {
			name, program, launcherSocket, suffix string
			missing, unixOnly, permission         bool
		}{
			{name: "present", program: present, launcherSocket: socket},
			{name: "missing quoted", program: filepath.Join(dir, "bin's 100%"), launcherSocket: socket, missing: true},
			{name: "non UTF-8", program: filepath.Join(dir, "bin\xff"), launcherSocket: socket, missing: true, unixOnly: true},
			{name: "parent is file", program: filepath.Join(present, "child"), launcherSocket: socket, missing: true},
			{name: "unreadable parent", program: filepath.Join(unreadable, "child"), launcherSocket: socket, permission: true},
			{name: "different socket", program: filepath.Join(dir, "missing"), launcherSocket: socket + "-other", missing: true},
			{name: "marker in paths", program: filepath.Join(dir, "a' chrome-host --socket 'b"), launcherSocket: "a' chrome-host --socket 'b", missing: true, unixOnly: true},
			{name: "edited", program: filepath.Join(dir, "missing"), launcherSocket: socket, suffix: "custom"},
		} {
			t.Run(platform+"/"+tt.name, func(t *testing.T) {
				if tt.unixOnly && runtime.GOOS == "windows" {
					t.Skip("Windows paths are Unicode")
				}
				if tt.permission {
					_, err := os.Stat(tt.program)
					if !os.IsPermission(err) {
						t.Skip("filesystem does not enforce directory permissions")
					}
				}
				launcher := BuildLauncher(tt.program, tt.launcherSocket, platform) + tt.suffix
				want := ""
				if tt.missing {
					want = tt.program
				}
				assert.Equal(t, want, missingLauncherProgram(launcher, platform))
			})
		}
	}
}

func TestLauncher(t *testing.T) {
	for _, tt := range []struct{ platform, executable, socket, body string }{
		{"windows", `C:\bin 100%\agentsview.exe`, `C:\data 100%\host.sock`, "@echo off\r\n\"C:\\bin 100%%\\agentsview.exe\" chrome-host --socket \"C:\\data 100%%\\host.sock\"\r\n"},
		{"linux", "/bin's/agentsview", "/data's/host.sock", "#!/bin/sh\nexec '/bin'\"'\"'s/agentsview' chrome-host --socket '/data'\"'\"'s/host.sock'\n"},
	} {
		t.Run(tt.platform, func(t *testing.T) {
			assert.Equal(t, tt.body, BuildLauncher(tt.executable, tt.socket, tt.platform))
		})
	}
}

func TestLauncherTargets(t *testing.T) {
	unix := "#!/bin/sh\nexec '/bin/agentsview' chrome-host --socket '/home/u/av-chrome-0123456789abcdef/host.sock'\n"
	windows := "@echo off\r\n\"C:\\bin\\agentsview.exe\" chrome-host --socket \"C:\\data 100%%\\host.sock\"\r\n"
	for _, tt := range []struct {
		name, launcher, socket, platform string
		want                             bool
	}{
		{"same socket", unix, "/home/u/av-chrome-0123456789abcdef/host.sock", "linux", true},
		{"moved socket", unix, "/var/folders/T/av-chrome-0123456789abcdef/host.sock", "darwin", false},
		{"socket prefix", unix, "/home/u/av-chrome-0123456789abcdef/host", "linux", false},
		{"windows escaping", windows, `C:\data 100%\host.sock`, "windows", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, LauncherTargets(tt.launcher, tt.socket, tt.platform))
		})
	}
}

func TestChromeConfigRoot(t *testing.T) {
	for _, tt := range []struct{ name, chrome, xdg, want string }{
		{"Chrome overrides XDG", "chrome-config", "xdg-config", "chrome-config/google-chrome"},
		{"XDG overrides home", "", "xdg-config", "xdg-config/google-chrome"},
		{"home fallback", "", "", "home/.config/google-chrome"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CHROME_CONFIG_HOME", tt.chrome)
			t.Setenv("XDG_CONFIG_HOME", tt.xdg)
			assert.Equal(t, filepath.FromSlash(tt.want), ConfigRoot("home"))
		})
	}
}
