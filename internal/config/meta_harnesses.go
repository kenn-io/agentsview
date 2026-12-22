package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// metaHarnessRoot describes a default container directory where a meta-harness
// (such as T3 Code) stores isolated per-instance data directories for an
// underlying coding agent provider.
//
// Adding default discovery for another meta-harness requires only adding an
// entry here (and ensuring the target provider expands container roots).
type metaHarnessRoot struct {
	Agent parser.AgentType
	// EnvVar, when set to an absolute path, replaces DefaultBase as the
	// meta-harness base directory (for example, T3CODE_HOME replaces ~/.t3).
	EnvVar      string
	DefaultBase func(home string) string
	Subpaths    []string
}

var t3CodeRoot = metaHarnessRoot{
	// T3 Code launches Antigravity ACP (`agy acp`) with an isolated
	// `--gemini-dir <stateDir>/providers/antigravity/<sha256(instanceId)>`
	// and `--app-data-dir antigravity-acp`, where `<stateDir>` defaults to
	// `$T3CODE_HOME/userdata` (or `~/.t3/userdata`). Keeping the stable
	// providers container as a default root lets `antigravity-cli` discover
	// and watch instances created after startup without restarting.
	Agent:       parser.AgentAntigravityCLI,
	EnvVar:      "T3CODE_HOME",
	DefaultBase: func(home string) string { return filepath.Join(home, ".t3") },
	Subpaths:    []string{"userdata/providers/antigravity"},
}

// Orca keeps new chats in per-session homes and older chats in a shared
// ACP home. Its desktop app and headless server use separate data directories.
var orcaAntigravityHomes = []string{"agy-sessions", "antigravity-chat/antigravity-acp"}

var defaultMetaHarnessRoots = []metaHarnessRoot{
	t3CodeRoot,
	{
		Agent:  parser.AgentAntigravity,
		EnvVar: "ORCA_USER_DATA_PATH",
		DefaultBase: func(_ string) string {
			dir, err := os.UserConfigDir()
			if err != nil || !filepath.IsAbs(dir) {
				return ""
			}
			return filepath.Join(dir, "orca")
		},
		Subpaths: orcaAntigravityHomes,
	},
	{
		Agent:  parser.AgentAntigravity,
		EnvVar: "ORCA_USER_DATA",
		DefaultBase: func(home string) string {
			if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
				return filepath.Join(dir, "Orca")
			}
			return filepath.Join(home, ".orca")
		},
		Subpaths: orcaAntigravityHomes,
	},
}

func (r metaHarnessRoot) base(home string) string {
	if r.EnvVar != "" {
		if envVal := os.Getenv(r.EnvVar); envVal != "" && filepath.IsAbs(envVal) {
			return envVal
		}
	}
	return r.DefaultBase(home)
}

// T3StateDBPath returns T3 Code's state database, or "" when no home
// directory resolves.
func T3StateDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return T3CodeStateDB(home)
}

// T3CodeStateDB returns the path of T3 Code's state database, which holds the
// thread-to-session mapping. T3CODE_HOME, when absolute, replaces ~/.t3.
func T3CodeStateDB(home string) string {
	return filepath.Join(t3CodeRoot.base(home), "userdata", "statev2.sqlite")
}

func resolveMetaHarnessDefaultDirs(agent parser.AgentType, home string) []string {
	var dirs []string
	for _, entry := range defaultMetaHarnessRoots {
		if entry.Agent != agent {
			continue
		}
		base := entry.base(home)
		if base == "" {
			continue
		}
		for _, subpath := range entry.Subpaths {
			dir := filepath.Join(base, filepath.FromSlash(subpath))
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
		// agy requires a path relative to the Gemini home. Across Windows
		// volumes Orca places the chat under that home instead.
		if agent == parser.AgentAntigravity && runtime.GOOS == "windows" &&
			!strings.EqualFold(filepath.VolumeName(base), filepath.VolumeName(home)) {
			fallback := filepath.Join(home, ".gemini", "sessions")
			if !slices.Contains(dirs, fallback) {
				dirs = append(dirs, fallback)
			}
		}
	}
	return dirs
}

// MetaHarnessEnvVars returns the deduplicated environment variable names that
// redirect default meta-harness container roots. Service installers use this
// list to warn when shell overrides will not be visible to background services,
// and tests use it to isolate HOME-based discovery from the host environment.
func MetaHarnessEnvVars() []string {
	var vars []string
	for _, entry := range defaultMetaHarnessRoots {
		if entry.EnvVar != "" && !slices.Contains(vars, entry.EnvVar) {
			vars = append(vars, entry.EnvVar)
		}
	}
	return vars
}
