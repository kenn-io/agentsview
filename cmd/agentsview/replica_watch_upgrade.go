package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/consolewindow"
)

const installedBinaryProbeTimeout = 5 * time.Second

// isBinaryTooOldForPushError reports whether a watch push failed because the
// running binary is older than the local daemon or the target database.
func isBinaryTooOldForPushError(err error) bool {
	if err == nil {
		return false
	}
	if db.IsDataVersionTooNew(err) {
		return true
	}
	if compat, ok := errors.AsType[*runtimestate.DaemonCompatibilityError](err); ok && compat.DaemonIsNewer() {
		return true
	}
	if ll, ok := errors.AsType[*daemonctl.LongLivedCompatibilityError](err); ok && ll.DaemonAhead {
		return true
	}
	return false
}

// replicaWatchUpgradeExitError returns a fatal error to stop the watch loop
// (so launchd or systemd restarts it with the upgraded binary) when pushErr
// shows this binary is too old AND the installed binary on disk is now a
// different version. When the binary on disk is still the same version (or
// cannot be probed), it returns nil so the loop keeps retrying instead of
// entering a restart loop.
func replicaWatchUpgradeExitError(
	ctx context.Context,
	label string,
	pushErr error,
	hooks *archivePushWatchHooks,
) error {
	if !isBinaryTooOldForPushError(pushErr) {
		return nil
	}
	probe := probeInstalledAgentsviewVersion
	if hooks != nil && hooks.probeInstalledBinary != nil {
		probe = hooks.probeInstalledBinary
	}
	installedVersion, installedCommit, ok := probe(ctx)
	if !ok {
		return nil
	}
	if !binaryVersionChanged(buildinfo.Version, buildinfo.Commit, installedVersion, installedCommit) {
		return nil
	}
	return fmt.Errorf(
		"%s: installed binary (%s) differs from running binary (%s) after version-mismatch failure; exiting so service manager restarts",
		label, installedVersion, buildinfo.Version,
	)
}

func binaryVersionChanged(runningVer, runningCommit, installedVer, installedCommit string) bool {
	if installedVer == "" {
		return false
	}
	if installedVer != runningVer {
		return true
	}
	if installedVer == "dev" &&
		installedCommit != "" && runningCommit != "" &&
		installedCommit != "unknown" && runningCommit != "unknown" &&
		installedCommit != runningCommit {
		return true
	}
	return false
}

func probeInstalledAgentsviewVersion(ctx context.Context) (version, commit string, ok bool) {
	argv0 := ""
	if len(os.Args) > 0 {
		argv0 = os.Args[0]
	}
	binPath := resolveInstalledBinaryPath(argv0, os.Executable)
	if binPath == "" {
		return "", "", false
	}
	return probeBinaryVersionAtPath(ctx, binPath)
}

// resolveInstalledBinaryPath finds the binary path that a service manager
// restart will launch. It prefers an absolute argv[0] (such as launchd's
// ProgramArguments[0] or systemd's ExecStart, which points at the stable
// Homebrew symlink), then maps a Homebrew Cellar path to its stable symlink
// even after brew upgrade has retargeted that symlink to a newer version.
func resolveInstalledBinaryPath(argv0 string, executable func() (string, error)) string {
	if argv0 != "" && filepath.IsAbs(argv0) {
		if _, err := os.Stat(argv0); err == nil {
			return argv0
		}
	}
	if executable != nil {
		if exe, err := executable(); err == nil && exe != "" {
			if stable, ok := homebrewStableBinPathCandidate(exe); ok {
				return stable
			}
			if _, statErr := os.Stat(exe); statErr == nil {
				return exe
			}
		}
	}
	if argv0 != "" {
		if lp, err := exec.LookPath(argv0); err == nil && lp != "" {
			return lp
		}
	}
	return ""
}

// homebrewStableBinPathCandidate maps a Homebrew Cellar path
// (<prefix>/Cellar/<formula>/<version>/bin/<binary>) to the stable
// <prefix>/bin/<binary> or <prefix>/opt/<formula>/bin/<binary> symlink
// whenever that symlink exists on disk, without requiring it to still point
// at the old Cellar version.
func homebrewStableBinPathCandidate(exe string) (string, bool) {
	cleaned := filepath.Clean(exe)
	if !filepath.IsAbs(cleaned) {
		return "", false
	}
	binName := filepath.Base(cleaned)
	binDir := filepath.Dir(cleaned)
	if filepath.Base(binDir) != "bin" {
		return "", false
	}
	versionDir := filepath.Dir(binDir)
	formulaDir := filepath.Dir(versionDir)
	cellarDir := filepath.Dir(formulaDir)
	if filepath.Base(cellarDir) != "Cellar" {
		return "", false
	}
	prefix := filepath.Dir(cellarDir)
	formula := filepath.Base(formulaDir)
	version := filepath.Base(versionDir)
	if prefix == filepath.Dir(prefix) ||
		!isSinglePathName(formula) ||
		!isSinglePathName(version) ||
		!isSinglePathName(binName) {
		return "", false
	}
	for _, candidate := range []string{
		filepath.Join(prefix, "bin", binName),
		filepath.Join(prefix, "opt", formula, "bin", binName),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, true
		}
	}
	return "", false
}

func probeBinaryVersionAtPath(ctx context.Context, binPath string) (version, commit string, ok bool) {
	probeCtx, cancel := context.WithTimeout(ctx, installedBinaryProbeTimeout)
	defer cancel()
	out, err := consolewindow.CommandContext(probeCtx, binPath, "version", "--format", "json").Output()
	if err == nil {
		if v, c := parseVersionOutput(out); v != "" {
			return v, c, true
		}
	}
	fallbackCtx, fallbackCancel := context.WithTimeout(ctx, installedBinaryProbeTimeout)
	defer fallbackCancel()
	out, err = consolewindow.CommandContext(fallbackCtx, binPath, "version").Output()
	if err != nil {
		return "", "", false
	}
	v, c := parseVersionOutput(out)
	return v, c, v != ""
}

func parseVersionOutput(raw []byte) (version, commit string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", ""
	}
	var doc versionJSON
	if err := json.Unmarshal([]byte(trimmed), &doc); err == nil && doc.Version != "" {
		return strings.TrimSpace(doc.Version), strings.TrimSpace(doc.Commit)
	}
	// Plain text format: "agentsview <version> (commit <commit>, built <date>)"
	fields := strings.Fields(trimmed)
	if len(fields) >= 2 && fields[0] == "agentsview" {
		version = fields[1]
		for i := 2; i+1 < len(fields); i++ {
			if strings.TrimPrefix(fields[i], "(") == "commit" {
				commit = strings.TrimRight(fields[i+1], ",)")
				break
			}
		}
	}
	return version, commit
}
