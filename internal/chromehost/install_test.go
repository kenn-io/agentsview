package chromehost

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissingProgram(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "bin's agentsview")
	path := LauncherPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	write := func(body string) { t.Helper(); require.NoError(t, os.WriteFile(path, []byte(body), 0o600)) }
	write(BuildLauncher(program, "socket", runtime.GOOS))
	got, err := MissingProgram(dir)
	require.NoError(t, err)
	assert.Equal(t, program, got)
	require.NoError(t, os.WriteFile(program, nil, 0o600))
	got, err = MissingProgram(dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	write(BuildLauncher(program, "socket", runtime.GOOS) + "# custom\n")
	got, err = MissingProgram(dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	require.NoError(t, os.Remove(path))
	got, err = MissingProgram(dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	if runtime.GOOS != "windows" {
		write(BuildLauncher(filepath.Join(program, "child"), "socket", runtime.GOOS))
		got, err = MissingProgram(dir)
		require.NoError(t, err)
		assert.Empty(t, got) // ENOTDIR is not proof that the program is absent.
	}
}

func TestLauncherProgramWindows(t *testing.T) {
	program := `C:\bin 100%\agentsview.exe`
	assert.Equal(t, program, launcherProgram(BuildLauncher(program, `C:\data 100%\host.sock`, "windows"), "windows"))
	assert.Empty(t, launcherProgram(BuildLauncher(program, "socket", "windows")+"custom", "windows"))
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
