package chromehost

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissingLauncherProgram(t *testing.T) {
	dir := t.TempDir()
	socket, err := SocketPath(dir)
	require.NoError(t, err)
	present := filepath.Join(dir, "present")
	require.NoError(t, os.WriteFile(present, nil, 0o600))
	for _, platform := range []string{"linux", "windows"} {
		for _, tt := range []struct {
			name, program, suffix string
			missing, unixOnly     bool
		}{
			{name: "present", program: present},
			{name: "missing quoted", program: filepath.Join(dir, "bin's 100%"), missing: true},
			{name: "non UTF-8", program: filepath.Join(dir, "bin\xff"), missing: true, unixOnly: true},
			{name: "parent is file", program: filepath.Join(present, "child"), missing: true},
			{name: "separator in path", program: filepath.Join(dir, "agentsview chrome-host --socket old 100%"), missing: true},
			{name: "edited", program: filepath.Join(dir, "missing"), suffix: "custom"},
		} {
			t.Run(platform+"/"+tt.name, func(t *testing.T) {
				if tt.unixOnly && runtime.GOOS == "windows" {
					t.Skip("Windows paths are Unicode")
				}
				launcher := BuildLauncher(tt.program, socket, platform) + tt.suffix
				if tt.name == "separator in path" {
					require.NoError(t, os.WriteFile(tt.program, nil, 0o700))
					assert.Empty(t, missingLauncherProgram(launcher, platform))
					require.NoError(t, os.Rename(tt.program, tt.program+"-moved"))
				}
				want := ""
				if tt.missing {
					want = tt.program
				}
				assert.Equal(t, want, missingLauncherProgram(launcher, platform))
				if tt.name == "separator in path" {
					require.NoError(t, os.Remove(tt.program+"-moved"))
				}
			})
		}
	}
}

func TestCheckProgram(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		err := CheckProgram(filepath.Join(t.TempDir(), "missing"))
		assert.ErrorContains(t, err, "AgentsView is running from a program that no longer exists")
	})
	t.Run("unreadable parent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory permissions require Unix semantics")
		}
		parent := filepath.Join(t.TempDir(), "restricted")
		require.NoError(t, os.Mkdir(parent, 0o700))
		executable := filepath.Join(parent, "agentsview")
		require.NoError(t, os.WriteFile(executable, nil, 0o700))
		require.NoError(t, os.Chmod(parent, 0))
		t.Cleanup(func() { assert.NoError(t, os.Chmod(parent, 0o700)) })
		if _, err := os.Stat(executable); !os.IsPermission(err) {
			t.Skip("filesystem does not enforce directory permissions")
		}
		err := CheckProgram(executable)
		require.ErrorIs(t, err, os.ErrPermission)
		require.ErrorContains(t, err, executable)
		launcher := BuildLauncher(executable, "socket", "linux")
		assert.Empty(t, missingLauncherProgram(launcher, "linux"))
	})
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
