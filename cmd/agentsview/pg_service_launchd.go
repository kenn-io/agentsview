package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Compile-time check that launchdManager implements serviceManager.
var _ serviceManager = (*launchdManager)(nil)

// launchdManager manages a per-user launchd LaunchAgent.
type launchdManager struct {
	kind serviceKind
	uid  int
	home string
	run  cmdRunner
}

func (m *launchdManager) unitPath() string {
	return filepath.Join(
		m.home, "Library", "LaunchAgents", m.kind.Label+".plist",
	)
}

func (m *launchdManager) domain() string {
	return fmt.Sprintf("gui/%d", m.uid)
}

func (m *launchdManager) target() string {
	return fmt.Sprintf("gui/%d/%s", m.uid, m.kind.Label)
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// KeepAlive restarts the daemon if it exits. install validates
// the DSN up front and the daemon does not fatal on a transiently
// unreachable database, so the narrow remaining fatal paths
// (config removed, lock contention) will be retried ~every 10s by
// launchd rather than staying down.
func (m *launchdManager) render(spec serviceSpec) string {
	kind := spec.Kind
	if kind.Label == "" {
		kind = m.kind
	}
	var args strings.Builder
	for _, a := range kind.Args {
		fmt.Fprintf(&args, "\t\t<string>%s</string>\n", xmlEscape(a))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
%s	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>AGENTSVIEW_DATA_DIR</key>
		<string>%s</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`,
		xmlEscape(kind.Label),
		xmlEscape(spec.BinPath),
		args.String(),
		xmlEscape(spec.DataDir),
		xmlEscape(spec.LogPath),
		xmlEscape(spec.LogPath),
	)
}

func (m *launchdManager) install(
	ctx context.Context, spec serviceSpec,
) error {
	if err := os.MkdirAll(filepath.Dir(m.unitPath()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(
		m.unitPath(), []byte(m.render(spec)), 0o644,
	); err != nil {
		return err
	}
	// Best-effort unload of any prior instance so bootstrap succeeds.
	_, _ = m.run(ctx, "launchctl", "bootout", m.target())
	if out, err := m.run(
		ctx, "launchctl", "bootstrap", m.domain(), m.unitPath(),
	); err != nil {
		return fmt.Errorf("launchctl bootstrap: %w: %s", err, out)
	}
	return nil
}

func (m *launchdManager) uninstall(ctx context.Context) error {
	// A job that still runs keeps its plist, so it can still be controlled.
	if err := m.stop(ctx); err != nil {
		return err
	}
	if err := os.Remove(m.unitPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (m *launchdManager) start(ctx context.Context) error {
	// bootout any prior instance so bootstrap reloads cleanly;
	// bootstrap fails if the job is already loaded.
	_, _ = m.run(ctx, "launchctl", "bootout", m.target())
	if out, err := m.run(
		ctx, "launchctl", "bootstrap", m.domain(), m.unitPath(),
	); err != nil {
		return fmt.Errorf("launchctl bootstrap: %w: %s", err, out)
	}
	return nil
}

func (m *launchdManager) stop(ctx context.Context) error {
	// bootout unloads the job so KeepAlive cannot restart it. It also fails
	// when the job is not loaded, which is success here.
	out, err := m.run(ctx, "launchctl", "bootout", m.target())
	if err == nil {
		return nil
	}
	if exit, ok := errors.AsType[launchctlExit](err); ok && exit.ExitCode() == launchctlInProgress {
		m.waitUnloaded(ctx)
	}
	if m.mayBeLoaded(ctx) {
		return fmt.Errorf("launchctl bootout: %w: %s", err, out)
	}
	return nil
}

// launchctlExit is the exit status of a launchctl that ran.
type launchctlExit interface {
	error
	ExitCode() int
}

// launchctlInProgress is EINPROGRESS on macOS. bootout exits with it while the
// job is still shutting down.
const launchctlInProgress = 36

// launchdStopLimit leaves room for the push that a watcher finishes on exit.
const launchdStopLimit = defaultFlushTimeout + 5*time.Second

func (m *launchdManager) waitUnloaded(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, launchdStopLimit)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for m.mayBeLoaded(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// mayBeLoaded reports whether launchd can still know the job. launchctl print
// exits with an error for a job that is not loaded; a launchctl that cannot run
// or was interrupted says nothing about the job.
func (m *launchdManager) mayBeLoaded(ctx context.Context) bool {
	_, err := m.run(ctx, "launchctl", "print", m.target())
	_, exited := errors.AsType[launchctlExit](err)
	return !exited || ctx.Err() != nil
}

func (m *launchdManager) status(ctx context.Context) (string, error) {
	// Errors are intentionally ignored: launchctl print exits
	// non-zero when the job is not loaded, which is normal status
	// output rather than a failure. The combined output is shown
	// to the user verbatim. (The systemd manager swallows status
	// errors for the same reason.)
	out, _ := m.run(ctx, "launchctl", "print", m.target())
	return out, nil
}
