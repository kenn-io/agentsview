package chromehost

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"go.kenn.io/kit/safefileio"
)

const NativeHost = "io.kenn.agentsview"

func ConfigRoot(home string) string {
	if root := os.Getenv("CHROME_CONFIG_HOME"); root != "" {
		return filepath.Join(root, "google-chrome")
	}
	if root := os.Getenv("XDG_CONFIG_HOME"); root != "" {
		return filepath.Join(root, "google-chrome")
	}
	return filepath.Join(home, ".config", "google-chrome")
}

// MissingProgram reports a missing executable in an unmodified generated launcher.
// It checks this archive's launcher. With several archives per OS user, that
// may differ from the launcher Chrome registered; Set up Chrome fixes either.
func MissingProgram(dataDir string) string {
	launcher, err := os.ReadFile(LauncherPath(dataDir))
	if err != nil {
		return ""
	}
	return MissingLauncherProgram(string(launcher))
}

// MissingLauncherProgram reports a missing program in a generated launcher.
func MissingLauncherProgram(launcher string) string {
	return missingLauncherProgram(launcher, runtime.GOOS)
}

func missingLauncherProgram(launcher, platform string) string {
	program := launcherProgram(launcher, platform)
	if program != "" && programMissing(statErr(program)) {
		return program
	}
	return ""
}

func statErr(path string) error {
	_, err := os.Stat(path)
	return err
}

func programMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// CheckProgram returns an error when the program is gone, or the stat error
// when it can't be read for another reason, such as a permission failure.
func CheckProgram(program string) error {
	if err := statErr(program); err != nil {
		if programMissing(err) {
			return errors.New("AgentsView is running from a program that no longer exists. Quit it, stop the background server (`agentsview serve stop`, or restart your computer), and open it from where it is now.")
		}
		return err
	}
	return nil
}

func launcherProgram(launcher, platform string) string {
	prefix, suffix := "#!/bin/sh\nexec ", "\n"
	if platform == "windows" {
		prefix, suffix = "@echo off\r\n", "\r\n"
	}
	middle := strings.TrimSuffix(strings.TrimPrefix(launcher, prefix), suffix)
	for i := range middle {
		if !strings.HasPrefix(middle[i:], launcherSocketFlag) {
			continue
		}
		programArg, socketArg := middle[:i], middle[i+len(launcherSocketFlag):]
		if program := launcherSplit(launcher, programArg, socketArg, platform); program != "" {
			return program
		}
	}
	return ""
}

const launcherSocketFlag = " chrome-host --socket "

// launcherSplit returns the program when launcher is exactly what BuildLauncher
// writes for the two quoted arguments. A path may itself contain the flag, so
// the caller tries every split.
func launcherSplit(launcher, programArg, socketArg, platform string) string {
	if len(programArg) < 2 || len(socketArg) < 2 {
		return ""
	}
	program, socket := unquoteLauncherArg(programArg, platform), unquoteLauncherArg(socketArg, platform)
	if program == "" || BuildLauncher(program, socket, platform) != launcher {
		return ""
	}
	return program
}

func unquoteLauncherArg(arg, platform string) string {
	escaped, unescaped := "'\"'\"'", "'"
	if platform == "windows" {
		escaped, unescaped = "%%", "%"
	}
	return strings.ReplaceAll(arg[1:len(arg)-1], escaped, unescaped)
}

func ManifestPath(dataDir, home string) string {
	dir := filepath.Join(dataDir, "chrome")
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "NativeMessagingHosts")
	}
	if runtime.GOOS == "linux" {
		dir = filepath.Join(ConfigRoot(home), "NativeMessagingHosts")
	}
	return filepath.Join(dir, NativeHost+".json")
}

func LauncherPath(dataDir string) string {
	path := filepath.Join(dataDir, "chrome", "host")
	if runtime.GOOS == "windows" {
		path += ".cmd"
	}
	return path
}

func BuildLauncher(executable, socket, platform string) string {
	if platform == "windows" {
		return "@echo off\r\n" + launcherArg(executable, platform) + launcherSocketArg(socket, platform) + "\r\n"
	}
	return "#!/bin/sh\nexec " + launcherArg(executable, platform) + launcherSocketArg(socket, platform) + "\n"
}

// LauncherTargets reports whether a launcher written by BuildLauncher relays
// to socket. Setup embeds the socket path, so a launcher from an older setup
// can point at a path the server no longer uses.
func LauncherTargets(launcher, socket, platform string) bool {
	return strings.Contains(launcher, launcherSocketArg(socket, platform))
}

func launcherSocketArg(socket, platform string) string {
	return " chrome-host --socket " + launcherArg(socket, platform)
}

func launcherArg(s, platform string) string {
	if platform == "windows" {
		return "\"" + strings.ReplaceAll(s, "%", "%%") + "\""
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// maxSocketPath is macOS's sockaddr_un path limit, the smallest supported,
// at 104 bytes including NUL.
const maxSocketPath = 104

// SocketPath returns <dataDir>/chrome/host.sock. When that path is too long
// for a Unix socket, it returns av-chrome-<hash>/host.sock under the first
// usable fallback root: $XDG_RUNTIME_DIR, then the temp directory. On Unix the
// root must be private to the current user, so a shared /tmp never qualifies.
// Windows skips that check: a per-user %TEMP% inherits its access list and
// never passes it, and ServeChromeHost still locks down av-chrome-<hash>.
func SocketPath(dataDir string) (string, error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	socket := filepath.Join(dir, "chrome", "host.sock")
	if len(socket) < maxSocketPath {
		return socket, nil
	}
	digest := sha256.Sum256([]byte(dir))
	name := fmt.Sprintf("av-chrome-%x", digest[:8])
	var rejected []string
	for _, root := range []string{os.Getenv("XDG_RUNTIME_DIR"), os.TempDir()} {
		if root == "" {
			continue
		}
		root = filepath.Clean(root)
		fallback := filepath.Join(root, name, "host.sock")
		if len(fallback) >= maxSocketPath {
			rejected = append(rejected, root+" is too long for a socket path")
			continue
		}
		if runtime.GOOS != "windows" {
			if err := safefileio.ValidatePrivateDir(root); err != nil {
				rejected = append(rejected, err.Error())
				continue
			}
		}
		return fallback, nil
	}
	advice := "Use a shorter data directory"
	if runtime.GOOS != "windows" {
		advice += ", or set XDG_RUNTIME_DIR to a directory you own with mode 0700"
	}
	return "", fmt.Errorf(
		"the data directory path is too long for the Chrome socket %s. %s. "+
			"Fallback directories that did not qualify: %s",
		socket, advice, strings.Join(rejected, "; "),
	)
}
