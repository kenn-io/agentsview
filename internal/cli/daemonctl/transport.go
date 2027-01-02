// ABOUTME: detectTransport picks between the HTTP and direct-DB
// ABOUTME: SessionService backends based on whether a running
// ABOUTME: agentsview daemon is discoverable via its kit runtime record.
package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/update"
)

type transportMode int

const (
	TransportDirect transportMode = iota
	TransportHTTP
)

type TransportIntent int

const (
	IntentRead TransportIntent = iota
	IntentArchiveWrite
	// Long-lived clients reconnect but never replace an existing daemon.
	IntentLongLived
)

var (
	StartBackgroundServeForTransport = autoStartBackgroundServe
	waitForDaemonStartupForTransport = runtimestate.WaitForDaemonStartupContext
)

// autoStartBackgroundServe guards transport auto-start against test
// binaries: os.Executable inside `go test` is the test executable, so a
// CLI test reaching this path would detach a real `agentsview.test serve`
// daemon that outlives the test run and can squat on the real daemon's
// port. Tests must stub StartBackgroundServeForTransport or set
// AGENTSVIEW_NO_DAEMON=1; tests of the auto-start machinery itself call
// EnsureBackgroundServe directly.
func autoStartBackgroundServe(
	ctx context.Context, cfg *config.Config, waitTimeout time.Duration,
	allowReplacement bool,
) (*runtimestate.DaemonRuntime, error) {
	if testing.Testing() {
		return nil, errors.New(
			"refusing to auto-start a background daemon from a test binary; " +
				"stub startBackgroundServeForTransport or set AGENTSVIEW_NO_DAEMON=1",
		)
	}
	return EnsureBackgroundServe(ctx, cfg, waitTimeout, allowReplacement)
}

// transport captures how to reach the session-data layer from a
// CLI subcommand. Either the HTTP daemon (URL set) or the local DB.
type Transport struct {
	Mode               transportMode
	URL                string
	BrowserURL         string
	ReadOnly           bool // daemon runtime ReadOnly flag (true for pg serve)
	DirectReadOnly     bool // writable daemon owns DB but is not reachable
	DirectIncompatible bool // live daemon owns DB but cannot serve this client
	DirectDaemonAhead  bool // that daemon runs a newer API or data version than this client
	DirectReason       string
	DirectError        error
	Runtime            *runtimestate.DaemonRuntime
}

// DetectClientTransport probes an existing daemon using deployment
// credentials, without applying unrelated deployment settings or auto-starting.
// Keep the resolved token in cfg for the API client selected by this probe.
func DetectClientTransport(
	ctx context.Context, cfg *config.Config, waitTimeout time.Duration,
) (Transport, error) {
	if err := ctx.Err(); err != nil {
		return Transport{}, err
	}
	if err := cfg.ApplyDeploymentAuth(); err != nil {
		return Transport{}, fmt.Errorf("loading daemon auth: %w", err)
	}
	return detectTransportContext(ctx, cfg.DataDir, cfg.AuthToken, waitTimeout)
}

// LoadDaemonClientConfig is the scoped minimal loader for clients which probe
// daemon ownership directly rather than using transport discovery.
func LoadDaemonClientConfig(scope config.ValidationScope) (config.Config, error) {
	cfg, err := config.LoadMinimalFor(scope)
	if err == nil {
		err = cfg.ApplyDeploymentAuth()
	}
	return cfg, err
}

// detectTransportContext picks the transport mode:
//  1. If a kit runtime record points to a live daemon, use HTTP.
//  2. If a daemon start lock exists, wait up to waitTimeout for the
//     daemon to become ready, then try again.
//  3. If a writable local daemon owns the SQLite archive but is not
//     reachable by ping, use direct read-only access.
//  4. Otherwise use direct access.
func detectTransportContext(
	ctx context.Context,
	dataDir string,
	authToken string,
	waitTimeout time.Duration,
) (Transport, error) {
	if err := ctx.Err(); err != nil {
		return Transport{}, err
	}
	if runtimestate.IsExternalDaemonStarting(ctx, dataDir) {
		fmt.Fprintln(runtimestate.DaemonProgressWriter(ctx),
			"server is starting up, waiting...")
		if waitTimeout <= 0 {
			waitTimeout = StartupWaitTimeout
		}
		_, _, err := waitForExternalServeStartup(
			ctx, dataDir, authToken, waitTimeout,
		)
		if err != nil && errors.Is(err, errServeStartupInProgress) {
			return Transport{}, err
		}
		if err := ctx.Err(); err != nil {
			return Transport{}, err
		}
	}
	if sf := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); sf != nil {
		return TransportFromRuntime(sf), nil
	}
	if runtimestate.IsDaemonStarting(ctx, dataDir) {
		fmt.Fprintln(runtimestate.DaemonProgressWriter(ctx),
			"server is starting up, waiting...")
		if waitTimeout <= 0 {
			waitTimeout = StartupWaitTimeout
		}
		waitForDaemonStartupForTransport(
			ctx, dataDir, waitTimeout, authToken,
		)
		if err := ctx.Err(); err != nil {
			return Transport{}, err
		}
		if sf := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); sf != nil {
			return TransportFromRuntime(sf), nil
		}
	}
	if runtimestate.IsLocalDaemonActive(ctx, dataDir, authToken) {
		directErr := cli.ErrLocalDaemonUnreachable
		reason := directErr.Error()
		incompatible := false
		ahead := false
		if rt, err := runtimestate.FindIncompatibleDaemonRuntime(ctx, dataDir, authToken); err != nil {
			reason = err.Error()
			directErr = err
			incompatible = true
			ahead = DaemonRuntimeAhead(rt)
		}
		return Transport{
			Mode:               TransportDirect,
			DirectReadOnly:     true,
			DirectIncompatible: incompatible,
			DirectDaemonAhead:  ahead,
			DirectReason:       reason,
			DirectError:        directErr,
		}, nil
	}
	return Transport{Mode: TransportDirect}, nil
}

func EnsureTransport(
	ctx context.Context,
	cfg *config.Config,
	intent TransportIntent,
	waitTimeout time.Duration,
) (Transport, error) {
	allowReplacement := intent != IntentLongLived
	if intent == IntentLongLived {
		intent = IntentArchiveWrite
	}
	if cfg == nil {
		return Transport{}, errors.New("nil config")
	}
	if err := ctx.Err(); err != nil {
		return Transport{}, err
	}
	if err := cfg.ApplyDeploymentAuth(); err != nil {
		return Transport{}, fmt.Errorf("loading daemon auth: %w", err)
	}
	// cfg.NoDaemonAutostart applies the AGENTSVIEW_NO_DAEMON rule to this
	// invocation only, without touching the process environment.
	autostartDisabled := DaemonAutostartDisabled() || cfg.NoDaemonAutostart || cfg.RequireDaemon
	if (intent == IntentRead || intent == IntentArchiveWrite) &&
		waitTimeout <= 0 {
		waitTimeout = BackgroundAutoStartReadyTimeout
	}
	if intent == IntentArchiveWrite {
		waited, err := WaitForBackgroundLaunchBeforeArchiveWrite(
			ctx, cfg.DataDir, waitTimeout,
		)
		if err != nil {
			return Transport{}, err
		}
		if waited && cfg.AuthToken == "" {
			AdoptBackgroundLaunchConfig(cfg)
		}
	}
	tr, err := detectTransportContext(
		ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
	)
	if err != nil {
		return Transport{}, err
	}
	if intent == IntentRead && cfg.AuthToken == "" &&
		tr.Mode == TransportDirect && tr.DirectReadOnly {
		AdoptBackgroundLaunchConfig(cfg)
		if cfg.AuthToken != "" {
			tr, err = detectTransportContext(
				ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
			)
			if err != nil {
				return Transport{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return Transport{}, err
	}
	if tr.Mode == TransportHTTP {
		// When a compatible read-only replica server coexists with an
		// incompatible writable daemon, FindDaemonRuntime returns the
		// read-only server. For long-lived archive writers, surface the
		// incompatible writable daemon error so the watcher stays in its
		// compatibility retry loop instead of falling through to a direct
		// write refusal.
		if !allowReplacement && tr.ReadOnly {
			if temp, compatErr := runtimestate.LiveIncompatibleTemporaryDaemon(ctx, cfg.DataDir); temp != nil && compatErr != nil {
				return Transport{}, longLivedDaemonCompatibilityError(compatErr, DaemonRuntimeAhead(temp))
			}
			if incompat, compatErr := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); incompat != nil && compatErr != nil {
				return Transport{}, longLivedDaemonCompatibilityError(compatErr, DaemonRuntimeAhead(incompat))
			}
		}
		if allowReplacement && (intent == IntentRead ||
			intent == IntentArchiveWrite) &&
			((autostartDisabled && shouldReplaceDaemonRuntime(tr.Runtime, buildinfo.Version)) ||
				(!autostartDisabled && ShouldReplaceForLookup(ctx, cfg, tr.Runtime))) {
			if autostartDisabled {
				if intent == IntentRead {
					return Transport{}, errors.New(
						"daemon restart required: running daemon version differs from this client; " +
							"run `agentsview daemon restart` or unset AGENTSVIEW_NO_DAEMON to allow automatic replacement",
					)
				}
				return tr, nil
			}
			if err := GuardDaemonAutoStartConfig(*cfg); err != nil {
				return Transport{}, err
			}
			rt, err := StartBackgroundServeForTransport(
				ctx, cfg, waitTimeout, allowReplacement,
			)
			if err != nil {
				return Transport{}, err
			}
			return TransportFromRuntime(rt), nil
		}
		return tr, nil
	}
	if !allowReplacement && tr.DirectIncompatible {
		cause := tr.DirectError
		if cause == nil {
			cause = errors.New(tr.DirectReason)
		}
		return Transport{}, longLivedDaemonCompatibilityError(cause, tr.DirectDaemonAhead)
	}
	if allowReplacement && (intent == IntentRead || intent == IntentArchiveWrite) &&
		!autostartDisabled {
		if rt, err := runtimestate.FindIncompatibleDaemonRuntime(ctx,
			cfg.DataDir, cfg.AuthToken,
		); err != nil && rt != nil &&
			shouldReplaceIncompatibleDaemonRuntime(rt, buildinfo.Version) {
			if err := GuardDaemonAutoStartConfig(*cfg); err != nil {
				return Transport{}, err
			}
			rt, err := StartBackgroundServeForTransport(
				ctx, cfg, waitTimeout, allowReplacement,
			)
			if err != nil {
				return Transport{}, err
			}
			return TransportFromRuntime(rt), nil
		}
	}
	if intent == IntentRead {
		if autostartDisabled {
			return Transport{}, cli.UnavailableError(errors.New(
				"daemon autostart is disabled; direct SQLite reads are "+
					"not supported for this command. Start a daemon with "+
					"`agentsview daemon start` or unset "+
					"AGENTSVIEW_NO_DAEMON",
			), "run `agentsview daemon start`, then retry; unset AGENTSVIEW_NO_DAEMON only if this command should start a daemon automatically")
		}
		if tr.DirectReadOnly {
			if tr.DirectReason != "" {
				if errors.Is(tr.DirectError, cli.ErrLocalDaemonUnreachable) {
					return Transport{}, cli.ErrLocalDaemonUnreachable
				}
				return Transport{}, appendDaemonCompatibilityHint(
					tr, errors.New(tr.DirectReason),
				)
			}
			return Transport{}, cli.ErrLocalDaemonUnreachable
		}
		if err := GuardDaemonAutoStartConfig(*cfg); err != nil {
			return Transport{}, err
		}
		rt, err := StartBackgroundServeForTransport(ctx, cfg, waitTimeout, allowReplacement)
		if err != nil {
			return Transport{}, err
		}
		return TransportFromRuntime(rt), nil
	}
	if autostartDisabled {
		if tr.DirectIncompatible {
			// AGENTSVIEW_NO_DAEMON never replaces a live daemon, so a
			// client that cannot talk to the one it found has no path
			// forward. Name the real reason instead of letting the
			// write backend report the daemon as "not responding".
			return Transport{}, fmt.Errorf(
				"local daemon owns the SQLite archive but cannot serve "+
					"this client: %s; refusing to write directly",
				tr.DirectReason,
			)
		}
		return tr, nil
	}
	if tr.DirectReadOnly {
		if tr.DirectReason != "" {
			if errors.Is(tr.DirectError, cli.ErrLocalDaemonUnreachable) {
				return Transport{}, cli.ErrLocalDaemonUnreachable
			}
			return Transport{}, appendDaemonCompatibilityHint(
				tr, errors.New(tr.DirectReason),
			)
		}
		return Transport{}, cli.ErrLocalDaemonUnreachable
	}
	if err := GuardDaemonAutoStartConfig(*cfg); err != nil {
		return Transport{}, err
	}
	rt, err := StartBackgroundServeForTransport(ctx, cfg, waitTimeout, allowReplacement)
	if err != nil {
		return Transport{}, err
	}
	return TransportFromRuntime(rt), nil
}

func WaitForBackgroundLaunchBeforeArchiveWrite(
	ctx context.Context,
	dataDir string,
	waitTimeout time.Duration,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("data dir %q is not a directory", dataDir)
	}
	if !isBackgroundLaunchActive(dataDir) {
		return false, nil
	}
	if waitTimeout <= 0 {
		waitTimeout = BackgroundAutoStartReadyTimeout
	}
	started := time.Now()
	deadline := started.Add(waitTimeout)
	progress := runtimestate.DaemonLaunchProgressWriter{W: runtimestate.DaemonProgressWriter(ctx)}
	var lastUpdate time.Time
	for isBackgroundLaunchActive(dataDir) {
		if backgroundServeProbeHook != nil {
			backgroundServeProbeHook()
		}
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if runtimestate.IsDaemonStarting(ctx, dataDir) {
			state := runtimestate.ReadStartupState(dataDir)
			if state != nil && state.UpdatedAt.After(lastUpdate) {
				lastUpdate = state.UpdatedAt
				deadline = time.Now().Add(waitTimeout)
			}
			progress.Progress(state, runtimestate.StartupSnapshotElapsed(state, started, time.Now()))
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true, errServeStartupInProgress
		}
		timer := time.NewTimer(min(remaining, runtimestate.StartProbeTick()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return true, ctx.Err()
		case <-timer.C:
		}
	}
	return true, ctx.Err()
}

func ShouldReplaceForLookup(ctx context.Context, cfg *config.Config, rt *runtimestate.DaemonRuntime) bool {
	if shouldReplaceDaemonRuntime(rt, buildinfo.Version) {
		return true
	}
	if cfg.HostedRawMode() || !cfg.CollectOnNoSync || rt.ReadOnly || !rt.NoSync || !rt.Temporary() || rt.Record.Version != buildinfo.Version {
		return false
	}
	archiveOnly, err := db.ArchiveOnlyAt(ctx, cfg.DBPath)
	return err == nil && !archiveOnly
}

func shouldReplaceDaemonRuntime(rt *runtimestate.DaemonRuntime, currentVersion string) bool {
	if rt == nil || rt.ReadOnly || rt.Record.Version == currentVersion {
		return false
	}
	// Development versions cannot reliably be ordered across branches.
	if update.IsDevBuildVersion(currentVersion) || update.IsDevBuildVersion(rt.Record.Version) {
		return true
	}
	return update.IsNewer(currentVersion, rt.Record.Version)
}

type LongLivedCompatibilityError struct {
	Cause       error
	DaemonAhead bool
}

func (e *LongLivedCompatibilityError) Unwrap() error { return e.Cause }

func (e *LongLivedCompatibilityError) Error() string {
	return fmt.Sprintf("%v\n\nThis long-running client cannot use the running daemon and will not replace it. "+
		"Restart this command with the current agentsview binary (`mcp`, `pg push --watch`, "+
		"`clickhouse push --watch`, or the installed push service). If the daemon still needs "+
		"replacement, run `agentsview daemon restart` from that install", e.Cause)
}

func longLivedDaemonCompatibilityError(err error, daemonAhead bool) error {
	if !daemonAhead {
		if compat, ok := errors.AsType[*runtimestate.DaemonCompatibilityError](err); ok {
			daemonAhead = compat.DaemonIsNewer()
		}
	}
	return &LongLivedCompatibilityError{Cause: err, DaemonAhead: daemonAhead}
}

func shouldReplaceIncompatibleDaemonRuntime(
	rt *runtimestate.DaemonRuntime, currentVersion string,
) bool {
	if rt == nil {
		return false
	}
	if !shouldReplaceDaemonRuntime(rt, currentVersion) {
		return false
	}
	// Restarting replaces the HTTP API, but cannot downgrade the archive.
	if rt.Data > db.CurrentDataVersion() {
		return false
	}
	return true
}

// DaemonRuntimeAhead reports whether the live daemon speaks a newer API or
// data version than this client. In that case the daemon is fine and this
// client is the stale side, so restart guidance must point at the client.
func DaemonRuntimeAhead(rt *runtimestate.DaemonRuntime) bool {
	return rt != nil &&
		(rt.API > runtimestate.DaemonAPIVersion || rt.Data > db.CurrentDataVersion())
}

func GuardDaemonAutoStartConfig(cfg config.Config) error {
	effective, err := config.LoadReadOnlyAt(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("loading daemon configuration: %w", err)
	}
	host := strings.TrimSpace(effective.Host)
	if host == "" || effective.RequireAuth || managedcaddy.IsLoopbackHost(host) {
		return managedcaddy.ValidateServeConfig(effective)
	}
	return fmt.Errorf(
		"refusing to auto-start an unauthenticated daemon on non-loopback "+
			"host %q; enable require_auth, bind serve to 127.0.0.1, "+
			"start 'agentsview serve --background' explicitly, or set "+
			"AGENTSVIEW_NO_DAEMON=1 for direct local writes",
		host,
	)
}

func DaemonAutostartDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("AGENTSVIEW_NO_DAEMON")))
	switch v {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// TransportFromRuntime builds the HTTP transport a CLI client uses to reach a
// resolved daemon runtime.
func TransportFromRuntime(rt *runtimestate.DaemonRuntime) Transport {
	return Transport{
		Mode:       TransportHTTP,
		URL:        URLFromDaemonRuntime(rt),
		BrowserURL: rt.BrowserURL,
		ReadOnly:   rt.ReadOnly,
		Runtime:    rt,
	}
}

// URLFromDaemonRuntime returns the HTTP URL a CLI client should use
// to reach the daemon described by rt, including its base path.
// Bind-all addresses are mapped to loopback. IPv6 hosts are bracketed via
// net.JoinHostPort so the URL is well-formed.
func URLFromDaemonRuntime(rt *runtimestate.DaemonRuntime) string {
	host := rt.Host
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(rt.Port)) + rt.BasePath
}

func DaemonOriginURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	parsed.User = nil
	parsed.Path = ""
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return strings.TrimSuffix(parsed.String(), "/")
}

func DirectIncompatibleDaemonError(tr Transport) error {
	if !tr.DirectIncompatible {
		return nil
	}
	reason := strings.TrimSpace(tr.DirectReason)
	if reason == "" {
		reason = "local daemon is incompatible with this agentsview client"
	}
	return appendDaemonCompatibilityHint(tr, errors.New(reason))
}

// appendDaemonCompatibilityHint picks the guidance that matches which side
// of the daemon/client pair is stale. A daemon that is ahead of this client
// must not be restarted; the client needs the newer binary instead.
func appendDaemonCompatibilityHint(tr Transport, err error) error {
	if tr.DirectDaemonAhead {
		return fmt.Errorf("%w\n\n%s", err, StaleClientUpgradeHint())
	}
	return AppendDaemonRestartUpgradeHint(err)
}

// StartupWaitTimeout is how long CLI subcommands wait for a
// starting server to become ready before falling back to
// on-demand sync or direct DB access.
const StartupWaitTimeout = 30 * time.Second
