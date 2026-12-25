package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/pathenv"
)

// Opener represents an application that can open a project directory.
type Opener struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // "editor", "terminal", "files", "action"
	Bin  string `json:"bin"`
}

// openerCandidate is a binary we check for on PATH, or a macOS
// app bundle we check for on disk.
type openerCandidate struct {
	id      string
	name    string
	kind    string
	bins    []string // alternatives to try via LookPath
	appPath string   // macOS .app bundle path (checked via os.Stat)
}

// Linux + cross-platform candidates.
var openerCandidates = []openerCandidate{
	// File managers
	{"nautilus", "Files", "files", []string{"nautilus"}, ""},
	{"dolphin", "Dolphin", "files", []string{"dolphin"}, ""},
	{"thunar", "Thunar", "files", []string{"thunar"}, ""},
	{"nemo", "Nemo", "files", []string{"nemo"}, ""},
	{"pcmanfm", "PCManFM", "files", []string{"pcmanfm"}, ""},

	// Editors / IDEs (GUI only — CLI editors like vim need a TTY)
	{"cursor", "Cursor", "editor", []string{"cursor"}, ""},
	{"vscode", "VS Code", "editor", []string{"code"}, ""},
	{"zed", "Zed", "editor", []string{"zed"}, ""},
	{"sublime", "Sublime Text", "editor", []string{"subl"}, ""},
	{"emacs", "Emacs", "editor", []string{"emacs"}, ""},
	{"intellij", "IntelliJ IDEA", "editor", []string{"idea"}, ""},
	{"goland", "GoLand", "editor", []string{"goland"}, ""},
	{"webstorm", "WebStorm", "editor", []string{"webstorm"}, ""},

	// Terminals
	{"ghostty", "Ghostty", "terminal", []string{"ghostty"}, ""},
	{"kitty", "kitty", "terminal", []string{"kitty"}, ""},
	{"alacritty", "Alacritty", "terminal", []string{"alacritty"}, ""},
	{"wezterm", "WezTerm", "terminal", []string{"wezterm"}, ""},
	{"gnome-terminal", "GNOME Terminal", "terminal", []string{"gnome-terminal"}, ""},
	{"konsole", "Konsole", "terminal", []string{"konsole"}, ""},
	{"xfce4-terminal", "Xfce Terminal", "terminal", []string{"xfce4-terminal"}, ""},
	{"tilix", "Tilix", "terminal", []string{"tilix"}, ""},
	{"xterm", "xterm", "terminal", []string{"xterm"}, ""},
}

// macOS-specific candidates.
var darwinOpenerCandidates = []openerCandidate{
	// File manager is always Finder on macOS — use "open" command
	{"finder", "Finder", "files", []string{"open"}, ""},

	// Editors (GUI only — CLI editors like vim need a TTY)
	// Without the editor's PATH command, fall back to its .app bundle.
	{"cursor", "Cursor", "editor", []string{
		"cursor",
		"/Applications/Cursor.app",
		"/Applications/Grok Build.app",
	}, ""},
	{"vscode", "VS Code", "editor", []string{
		"code",
		"/Applications/Visual Studio Code.app",
	}, ""},
	{"zed", "Zed", "editor", []string{"zed", "/Applications/Zed.app"}, ""},
	{"xcode", "Xcode", "editor", nil, ""},
	{"sublime", "Sublime Text", "editor", []string{
		"subl",
		"/Applications/Sublime Text.app",
	}, ""},

	// Claude Desktop — detected via app bundle. Uses claude:// URL
	// scheme for session handoff rather than terminal launch.
	{"claude-desktop", "Claude Desktop", "action", nil, "/Applications/Claude.app"},

	// Terminals — Ghostty, iTerm2, kitty, and Terminal.app are macOS
	// GUI apps; detect via app bundle first, fall back to PATH binary
	// for non-default installs (e.g. Homebrew formula).
	{"ghostty", "Ghostty", "terminal", []string{
		"ghostty",
		"/Applications/Ghostty.app/Contents/MacOS/ghostty",
	}, ""},
	{"iterm2", "iTerm2", "terminal", nil, "/Applications/iTerm.app"},
	{"kitty", "kitty", "terminal", []string{"kitty"}, "/Applications/kitty.app"},
	{"alacritty", "Alacritty", "terminal", []string{"alacritty"}, ""},
	{"wezterm", "WezTerm", "terminal", []string{"wezterm"}, ""},
	// Rex is driven through its CLI. Rex adds the CLI to PATH only in
	// terminals it opens, so also look inside the app.
	{rexOpenerID, "Rex", "terminal", []string{
		"rex",
		"/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex",
	}, ""},
	{"terminal", "Terminal", "terminal", nil, "/System/Applications/Utilities/Terminal.app"},
}

// openerCandidatesFor returns the candidates to detect on goos.
// Windows gets Explorer in place of the Linux file managers. Explorer
// is looked up under SystemRoot because the desktop app can replace
// PATH with one that leaves out the Windows folder.
func openerCandidatesFor(goos string) []openerCandidate {
	switch goos {
	case "darwin":
		return darwinOpenerCandidates
	case "windows":
		systemRoot := os.Getenv("SystemRoot")
		if systemRoot == "" {
			systemRoot = `C:\Windows`
		}
		candidates := []openerCandidate{{
			"explorer", "Explorer", "files",
			[]string{systemRoot + `\explorer.exe`},
			"",
		}}
		for _, c := range openerCandidates {
			if c.kind != "files" {
				candidates = append(candidates, c)
			}
		}
		// Treat this folder opener as an editor so it appears under Open in, not Resume.
		candidates = append(candidates, openerCandidate{"windows-terminal", "Windows Terminal", "editor", []string{"wt.exe"}, ""})
		return candidates
	default:
		return openerCandidates
	}
}

// cachedOpeners stores detected openers with a TTL.
var (
	openerCache    []Opener
	openerCacheMu  sync.Mutex
	openerCacheAt  time.Time
	openerCacheTTL = 60 * time.Second
)

var plutilPath = "/usr/bin/plutil"

func codexDesktopApp(dirs []string) string {
	// This shared lookup is cached and must not depend on one request's lifetime.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, dir := range dirs {
		for _, name := range []string{"ChatGPT.app", "Codex.app"} {
			app := filepath.Join(dir, name)
			plist := filepath.Join(app, "Contents", "Info.plist")
			out, err := consolewindow.CommandContext(ctx, plutilPath, "-extract", "CFBundleIdentifier", "raw", "-o", "-", plist).Output()
			if err == nil && strings.TrimSpace(string(out)) == "com.openai.codex" {
				return app
			}
		}
	}
	return ""
}

func detectOpeners() []Opener {
	// Launched openers inherit this process's PATH, so refresh it even when
	// the list is cached. A failed read leaves PATH as it was.
	_ = pathenv.RefreshPath()

	openerCacheMu.Lock()
	defer openerCacheMu.Unlock()

	if time.Since(openerCacheAt) < openerCacheTTL && openerCache != nil {
		return openerCache
	}

	result := findOpeners(openerCandidatesFor(runtime.GOOS))
	// Like Claude Desktop, the session menu opens Codex through a URL link.
	if runtime.GOOS == "darwin" {
		dirs := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, "Applications"))
		}
		if app := codexDesktopApp(dirs); app != "" {
			result = append(result, Opener{ID: "codex-desktop", Name: "Codex Desktop", Kind: "action", Bin: app})
		}
	} else {
		result = append(result, Opener{ID: "codex-desktop", Name: "Codex Desktop", Kind: "action"})
	}

	openerCache = result
	openerCacheAt = time.Now()
	return result
}

// macOS ships xed even when Xcode is not installed.
var openerAppIDs = map[string]string{"xcode": "com.apple.dt.Xcode"}

var (
	macOSScript = "/usr/bin/osascript"
	macOSOpen   = "/usr/bin/open"
	macOSXed    = "/usr/bin/xed"
)

func resolveAppID(id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const script = `ObjC.import('AppKit');
function run(argv) {
  var url = $.NSWorkspace.sharedWorkspace.URLForApplicationWithBundleIdentifier($(argv[0]));
  return url.isNil() ? '' : ObjC.unwrap(url.path);
}`
	out, err := consolewindow.CommandContext(ctx, macOSScript, "-l", "JavaScript", "-e", script, id).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func findOpeners(candidates []openerCandidate) []Opener {
	var result []Opener
	for _, c := range candidates {
		// Try app bundle path first (macOS GUI apps).
		if c.appPath != "" {
			if _, err := os.Stat(c.appPath); err == nil {
				result = append(result, Opener{
					ID:   c.id,
					Name: c.name,
					Kind: c.kind,
					Bin:  c.appPath,
				})
				continue
			}
		}
		if id := openerAppIDs[c.id]; id != "" {
			path := resolveAppID(id)
			if _, err := os.Stat(path); err == nil {
				result = append(result, Opener{ID: c.id, Name: c.name, Kind: c.kind, Bin: path})
			}
			continue
		}
		// Fall back to PATH-based binary detection, or an .app bundle
		// listed among the binaries.
		for _, bin := range c.bins {
			path := bin
			var err error
			if isAppBundle(bin) {
				_, err = os.Stat(bin)
			} else {
				path, err = exec.LookPath(bin)
			}
			if err != nil {
				continue
			}
			result = append(result, Opener{
				ID:   c.id,
				Name: c.name,
				Kind: c.kind,
				Bin:  path,
			})
			break // found one binary for this candidate
		}
	}

	return result
}

type openRequest struct {
	OpenerID string `json:"opener_id"`
}

func launchOpener(ctx context.Context, o Opener, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The opened application belongs to the user after this request returns.
	ctx = context.WithoutCancel(ctx)
	var cmd *exec.Cmd

	switch o.Kind {
	case "files":
		if runtime.GOOS == "darwin" {
			cmd = consolewindow.CommandContext(ctx, "open", dir)
		} else {
			cmd = filesOpenerCommand(ctx, o.Bin, dir)
		}
	case "editor":
		if o.ID == "windows-terminal" {
			// Windows Terminal parses semicolons as command separators even within an argument.
			cmd = consolewindow.CommandContext(ctx, o.Bin, "-d", strings.ReplaceAll(dir, ";", `\;`))
			break
		}
		if isAppBundle(o.Bin) {
			return launchEditorBundle(ctx, o, dir)
		}
		cmd = consolewindow.CommandContext(ctx, o.Bin, dir)
	case "terminal":
		cmd = launchTerminalInDir(ctx, o, dir)
	default:
		return fmt.Errorf("unsupported opener kind: %s", o.Kind)
	}

	if cmd == nil {
		return fmt.Errorf("could not build command for opener %s", o.Name)
	}

	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil

	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func launchEditorBundle(ctx context.Context, o Opener, dir string) error {
	if o.ID == "xcode" {
		cmd := consolewindow.CommandContext(ctx, macOSXed, dir)
		cmd.Env = append(os.Environ(), "DEVELOPER_DIR="+filepath.Join(o.Bin, "Contents", "Developer"))
		return cmd.Run()
	}
	return consolewindow.CommandContext(ctx, macOSOpen, "-a", o.Bin, dir).Run()
}

// isAppBundle returns true if the path looks like a macOS .app bundle.
func isAppBundle(bin string) bool {
	return strings.HasSuffix(bin, ".app")
}

// macExecCommand builds an exec.Cmd for macOS. If bin is an .app
// bundle it wraps with `open -na`; otherwise executes the binary
// directly. This keeps detection and launch consistent regardless
// of whether the opener was found via app bundle or PATH.
func macExecCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	if isAppBundle(bin) {
		openArgs := []string{"-na", bin, "--args"}
		openArgs = append(openArgs, args...)
		return consolewindow.CommandContext(ctx, "open", openArgs...)
	}
	return consolewindow.CommandContext(ctx, bin, args...)
}

func launchTerminalInDir(ctx context.Context, o Opener, dir string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		switch o.ID {
		case "iterm2":
			shellCmd := fmt.Sprintf(
				"cd %s && exec bash", shellQuote(dir),
			)
			script := fmt.Sprintf(
				`tell application "iTerm"
					create window with default profile command "%s"
				end tell`,
				escapeForAppleScript(shellCmd),
			)
			return consolewindow.CommandContext(ctx, "osascript", "-e", script)
		case "terminal":
			shellCmd := "cd " + shellQuote(dir)
			script := fmt.Sprintf(
				`tell application "Terminal"
					activate
					do script "%s"
				end tell`,
				escapeForAppleScript(shellCmd),
			)
			return consolewindow.CommandContext(ctx, "osascript", "-e", script)
		case "ghostty":
			return macExecCommand(ctx, o.Bin,
				"--working-directory="+dir)
		case "kitty":
			return macExecCommand(ctx, o.Bin, "-d", dir)
		case "alacritty":
			return macExecCommand(ctx, o.Bin,
				"--working-directory", dir)
		case "wezterm":
			return macExecCommand(ctx, o.Bin,
				"start", "--cwd", dir)
		}
	}

	// Linux: launch via CLI binary directly.
	switch o.ID {
	case "kitty":
		return consolewindow.CommandContext(ctx, o.Bin, "--directory", dir)
	case "alacritty":
		return consolewindow.CommandContext(ctx, o.Bin, "--working-directory", dir)
	case "wezterm":
		return consolewindow.CommandContext(ctx, o.Bin, "start", "--cwd", dir)
	case "gnome-terminal":
		return consolewindow.CommandContext(ctx, o.Bin, "--working-directory="+dir)
	case "konsole":
		return consolewindow.CommandContext(ctx, o.Bin, "--workdir", dir)
	case "xfce4-terminal":
		return consolewindow.CommandContext(ctx, o.Bin,
			"--default-working-directory="+dir)
	case "tilix":
		return consolewindow.CommandContext(ctx, o.Bin, "--working-directory="+dir)
	case "ghostty":
		return consolewindow.CommandContext(ctx, o.Bin, "--working-directory="+dir)
	default:
		cmd := consolewindow.CommandContext(ctx, o.Bin)
		cmd.Dir = dir
		return cmd
	}
}

// escapeForAppleScript escapes a string for embedding inside an
// AppleScript double-quoted string literal. Does NOT add outer quotes.
func escapeForAppleScript(s string) string {
	return strings.NewReplacer(
		"\n", " ",
		"\r", " ",
		`\`, `\\`,
		`"`, `\"`,
	).Replace(s)
}
