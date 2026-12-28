// ABOUTME: detectTransport picks between the HTTP and direct-DB
// ABOUTME: SessionService backends based on whether a running
// ABOUTME: agentsview daemon is discoverable via its kit runtime record.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/update"
)

type transportMode int

const (
	transportDirect transportMode = iota
	transportHTTP
)

type transportIntent int

const (
	transportIntentRead transportIntent = iota
	transportIntentArchiveWrite
	// Long-lived clients reconnect but never replace an existing daemon.
	transportIntentLongLived
)

var (
	startBackgroundServeForTransport = autoStartBackgroundServe
	waitForDaemonStartupForTransport = runtimestate.WaitForDaemonStartupContext
)

// autoStartBackgroundServe guards transport auto-start against test
// binaries: os.Executable inside `go test` is the test executable, so a
// CLI test reaching this path would detach a real `agentsview.test serve`
// daemon that outlives the test run and can squat on the real daemon's
// port. Tests must stub startBackgroundServeForTransport or set
// AGENTSVIEW_NO_DAEMON=1; tests of the auto-start machinery itself call
// ensureBackgroundServe directly.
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
	return ensureBackgroundServe(ctx, cfg, waitTimeout, allowReplacement)
}

// transport captures how to reach the session-data layer from a
// CLI subcommand. Either the HTTP daemon (URL set) or the local DB.
type transport struct {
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

type customPricingStore interface {
	SetCustomPricing(map[string]config.CustomModelRate)
}

var openPGReadStore = func(
	ctx context.Context,
	cfg config.Config,
	pgCfg config.PGConfig,
) (db.Store, func(), error) {
	cli.ApplyClassifierConfig(cfg)
	if err := cfg.ValidatePGRawDerivation(pgCfg); err != nil {
		return nil, nil, err
	}
	if pgCfg.RawTenant != "" {
		store, err := postgres.NewHostedStore(ctx, pgCfg.URL, pgCfg.Schema, pgCfg.RawTenant, pgCfg.AllowInsecure)
		if err != nil {
			return nil, nil, err
		}
		if err = applyRequiredCursorSecret(store, cfg); err != nil {
			store.Close()
			return nil, nil, err
		}
		return store, func() { _ = store.Close() }, nil
	}
	backend := pgReplica{}
	store, err := backend.OpenStore(ctx, postgres.ReplicaTarget(pgCfg))
	if err != nil {
		return nil, nil, err
	}
	if err := applyRequiredCursorSecret(store, cfg); err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, func() { _ = store.Close() }, nil
}

// detectClientTransportContext probes an existing daemon using deployment
// credentials, without applying unrelated deployment settings or auto-starting.
// Keep the resolved token in cfg for the API client selected by this probe.
func detectClientTransportContext(
	ctx context.Context, cfg *config.Config, waitTimeout time.Duration,
) (transport, error) {
	if err := ctx.Err(); err != nil {
		return transport{}, err
	}
	if err := cfg.ApplyDeploymentAuth(); err != nil {
		return transport{}, fmt.Errorf("loading daemon auth: %w", err)
	}
	return detectTransportContext(ctx, cfg.DataDir, cfg.AuthToken, waitTimeout)
}

// loadDaemonClientConfig is the scoped minimal loader for clients which probe
// daemon ownership directly rather than using transport discovery.
func loadDaemonClientConfig(scope config.ValidationScope) (config.Config, error) {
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
) (transport, error) {
	if err := ctx.Err(); err != nil {
		return transport{}, err
	}
	if runtimestate.IsExternalDaemonStarting(ctx, dataDir) {
		fmt.Fprintln(runtimestate.DaemonProgressWriter(ctx),
			"server is starting up, waiting...")
		if waitTimeout <= 0 {
			waitTimeout = startupWaitTimeout
		}
		_, _, err := waitForExternalServeStartup(
			ctx, dataDir, authToken, waitTimeout,
		)
		if err != nil && errors.Is(err, errServeStartupInProgress) {
			return transport{}, err
		}
		if err := ctx.Err(); err != nil {
			return transport{}, err
		}
	}
	if sf := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); sf != nil {
		return transportFromRuntime(sf), nil
	}
	if runtimestate.IsDaemonStarting(ctx, dataDir) {
		fmt.Fprintln(runtimestate.DaemonProgressWriter(ctx),
			"server is starting up, waiting...")
		if waitTimeout <= 0 {
			waitTimeout = startupWaitTimeout
		}
		waitForDaemonStartupForTransport(
			ctx, dataDir, waitTimeout, authToken,
		)
		if err := ctx.Err(); err != nil {
			return transport{}, err
		}
		if sf := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); sf != nil {
			return transportFromRuntime(sf), nil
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
			ahead = daemonRuntimeAhead(rt)
		}
		return transport{
			Mode:               transportDirect,
			DirectReadOnly:     true,
			DirectIncompatible: incompatible,
			DirectDaemonAhead:  ahead,
			DirectReason:       reason,
			DirectError:        directErr,
		}, nil
	}
	return transport{Mode: transportDirect}, nil
}

func ensureTransportContext(
	ctx context.Context,
	cfg *config.Config,
	intent transportIntent,
	waitTimeout time.Duration,
) (transport, error) {
	allowReplacement := intent != transportIntentLongLived
	if intent == transportIntentLongLived {
		intent = transportIntentArchiveWrite
	}
	if cfg == nil {
		return transport{}, errors.New("nil config")
	}
	if err := ctx.Err(); err != nil {
		return transport{}, err
	}
	if err := cfg.ApplyDeploymentAuth(); err != nil {
		return transport{}, fmt.Errorf("loading daemon auth: %w", err)
	}
	// cfg.NoDaemonAutostart applies the AGENTSVIEW_NO_DAEMON rule to this
	// invocation only, without touching the process environment.
	autostartDisabled := daemonAutostartDisabled() || cfg.NoDaemonAutostart || cfg.RequireDaemon
	if (intent == transportIntentRead || intent == transportIntentArchiveWrite) &&
		waitTimeout <= 0 {
		waitTimeout = backgroundAutoStartReadyTimeout
	}
	if intent == transportIntentArchiveWrite {
		waited, err := waitForBackgroundLaunchBeforeArchiveWrite(
			ctx, cfg.DataDir, waitTimeout,
		)
		if err != nil {
			return transport{}, err
		}
		if waited && cfg.AuthToken == "" {
			adoptBackgroundLaunchConfig(cfg)
		}
	}
	tr, err := detectTransportContext(
		ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
	)
	if err != nil {
		return transport{}, err
	}
	if intent == transportIntentRead && cfg.AuthToken == "" &&
		tr.Mode == transportDirect && tr.DirectReadOnly {
		adoptBackgroundLaunchConfig(cfg)
		if cfg.AuthToken != "" {
			tr, err = detectTransportContext(
				ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
			)
			if err != nil {
				return transport{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return transport{}, err
	}
	if tr.Mode == transportHTTP {
		if allowReplacement && (intent == transportIntentRead ||
			intent == transportIntentArchiveWrite) &&
			((autostartDisabled && shouldReplaceDaemonRuntime(tr.Runtime, buildinfo.Version)) ||
				(!autostartDisabled && shouldReplaceForLookup(ctx, cfg, tr.Runtime))) {
			if autostartDisabled {
				if intent == transportIntentRead {
					return transport{}, errors.New(
						"daemon restart required: running daemon version differs from this client; " +
							"run `agentsview daemon restart` or unset AGENTSVIEW_NO_DAEMON to allow automatic replacement",
					)
				}
				return tr, nil
			}
			if err := guardDaemonAutoStartConfig(*cfg); err != nil {
				return transport{}, err
			}
			rt, err := startBackgroundServeForTransport(
				ctx, cfg, waitTimeout, allowReplacement,
			)
			if err != nil {
				return transport{}, err
			}
			return transportFromRuntime(rt), nil
		}
		return tr, nil
	}
	if !allowReplacement && tr.DirectIncompatible {
		return transport{}, longLivedDaemonCompatibilityError(errors.New(tr.DirectReason))
	}
	if allowReplacement && (intent == transportIntentRead || intent == transportIntentArchiveWrite) &&
		!autostartDisabled {
		if rt, err := runtimestate.FindIncompatibleDaemonRuntime(ctx,
			cfg.DataDir, cfg.AuthToken,
		); err != nil && rt != nil &&
			shouldReplaceIncompatibleDaemonRuntime(rt, buildinfo.Version) {
			if err := guardDaemonAutoStartConfig(*cfg); err != nil {
				return transport{}, err
			}
			rt, err := startBackgroundServeForTransport(
				ctx, cfg, waitTimeout, allowReplacement,
			)
			if err != nil {
				return transport{}, err
			}
			return transportFromRuntime(rt), nil
		}
	}
	if intent == transportIntentRead {
		if autostartDisabled {
			return transport{}, cli.UnavailableError(errors.New(
				"daemon autostart is disabled; direct SQLite reads are "+
					"not supported for this command. Start a daemon with "+
					"`agentsview daemon start` or unset "+
					"AGENTSVIEW_NO_DAEMON",
			), "run `agentsview daemon start`, then retry; unset AGENTSVIEW_NO_DAEMON only if this command should start a daemon automatically")
		}
		if tr.DirectReadOnly {
			if tr.DirectReason != "" {
				if errors.Is(tr.DirectError, cli.ErrLocalDaemonUnreachable) {
					return transport{}, cli.ErrLocalDaemonUnreachable
				}
				return transport{}, appendDaemonCompatibilityHint(
					tr, errors.New(tr.DirectReason),
				)
			}
			return transport{}, cli.ErrLocalDaemonUnreachable
		}
		if err := guardDaemonAutoStartConfig(*cfg); err != nil {
			return transport{}, err
		}
		rt, err := startBackgroundServeForTransport(ctx, cfg, waitTimeout, allowReplacement)
		if err != nil {
			return transport{}, err
		}
		return transportFromRuntime(rt), nil
	}
	if autostartDisabled {
		if tr.DirectIncompatible {
			// AGENTSVIEW_NO_DAEMON never replaces a live daemon, so a
			// client that cannot talk to the one it found has no path
			// forward. Name the real reason instead of letting the
			// write backend report the daemon as "not responding".
			return transport{}, fmt.Errorf(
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
				return transport{}, cli.ErrLocalDaemonUnreachable
			}
			return transport{}, appendDaemonCompatibilityHint(
				tr, errors.New(tr.DirectReason),
			)
		}
		return transport{}, cli.ErrLocalDaemonUnreachable
	}
	if err := guardDaemonAutoStartConfig(*cfg); err != nil {
		return transport{}, err
	}
	rt, err := startBackgroundServeForTransport(ctx, cfg, waitTimeout, allowReplacement)
	if err != nil {
		return transport{}, err
	}
	return transportFromRuntime(rt), nil
}

func waitForBackgroundLaunchBeforeArchiveWrite(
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
		waitTimeout = backgroundAutoStartReadyTimeout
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

func shouldReplaceForLookup(ctx context.Context, cfg *config.Config, rt *runtimestate.DaemonRuntime) bool {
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
	if update.IsDevBuildVersion(currentVersion) || update.IsDevBuildVersion(rt.Record.Version) ||
		strings.HasSuffix(currentVersion, "-dirty") || strings.HasSuffix(rt.Record.Version, "-dirty") {
		return true
	}
	return update.IsNewer(currentVersion, rt.Record.Version)
}

type longLivedCompatibilityError struct{ cause error }

func (e *longLivedCompatibilityError) Unwrap() error { return e.cause }

func (e *longLivedCompatibilityError) Error() string {
	return fmt.Sprintf("%v\n\nThis long-running client cannot use the running daemon and will not replace it. "+
		"Restart this command with the current agentsview binary (`mcp`, `pg push --watch`, "+
		"`clickhouse push --watch`, or the installed push service). If the daemon still needs "+
		"replacement, run `agentsview daemon restart` from that install", e.cause)
}

func longLivedDaemonCompatibilityError(err error) error {
	return &longLivedCompatibilityError{cause: err}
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

// daemonRuntimeAhead reports whether the live daemon speaks a newer API or
// data version than this client. In that case the daemon is fine and this
// client is the stale side, so restart guidance must point at the client.
func daemonRuntimeAhead(rt *runtimestate.DaemonRuntime) bool {
	return rt != nil &&
		(rt.API > runtimestate.DaemonAPIVersion || rt.Data > db.CurrentDataVersion())
}

func guardDaemonAutoStartConfig(cfg config.Config) error {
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

func daemonAutostartDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("AGENTSVIEW_NO_DAEMON")))
	switch v {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// transportFromRuntime builds the HTTP transport a CLI client uses to reach a
// resolved daemon runtime.
func transportFromRuntime(rt *runtimestate.DaemonRuntime) transport {
	return transport{
		Mode:       transportHTTP,
		URL:        urlFromDaemonRuntime(rt),
		BrowserURL: rt.BrowserURL,
		ReadOnly:   rt.ReadOnly,
		Runtime:    rt,
	}
}

// urlFromDaemonRuntime returns the HTTP URL a CLI client should use
// to reach the daemon described by rt, including its base path.
// Bind-all addresses are mapped to loopback. IPv6 hosts are bracketed via
// net.JoinHostPort so the URL is well-formed.
func urlFromDaemonRuntime(rt *runtimestate.DaemonRuntime) string {
	host := rt.Host
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(rt.Port)) + rt.BasePath
}

func daemonOriginURL(rawURL string) string {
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

// newService builds the SessionService matching the detected
// transport. The returned cleanup function must be called when
// the caller is done with the service.
func newService(ctx context.Context,
	cfg config.Config, tr transport,
) (service.SessionService, func(), error) {
	switch tr.Mode {
	case transportHTTP:
		return servicehttp.NewHTTPBackend(tr.URL, cfg.AuthToken, tr.ReadOnly, tr.BrowserURL),
			func() {}, nil
	default:
		if err := directIncompatibleDaemonError(tr); err != nil {
			return nil, nil, err
		}
		d, err := openReadOnlyDB(ctx, cfg)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"opening db: %w", err,
			)
		}
		closeVectorSearcher := installDirectVectorSearcher(ctx, cfg, d)
		cleanup := func() {
			if closeVectorSearcher != nil {
				if cerr := closeVectorSearcher(); cerr != nil {
					log.Printf("close vectors.db: %v", cerr)
				}
			}
			d.Close()
		}
		// engine is nil — CLI reads don't need it, and Sync
		// is handled via the HTTP daemon when one is running.
		return service.NewDirectBackend(
			d, nil, service.WithModelGroups(service.NewModelGroups(cfg.ModelAliases)),
			service.WithConfiguredDocbank(cfg), service.WithT3Code(cfg.T3StateDB),
			service.WithLocalMachine(cfg.LocalSessionMachine()),
		), cleanup, nil
	}
}

func directIncompatibleDaemonError(tr transport) error {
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
func appendDaemonCompatibilityHint(tr transport, err error) error {
	if tr.DirectDaemonAhead {
		return fmt.Errorf("%w\n\n%s", err, staleClientUpgradeHint())
	}
	return appendDaemonRestartUpgradeHint(err)
}

// newPGReadService builds a read-only SessionService over the
// configured PostgreSQL sync store. It shares the same store
// construction path as pg serve, but leaves schema repair/migration
// to pg push/serve because CLI read commands never mutate PG. Like
// pg serve, it runs the replica vector gate so `session search --pg
// --semantic|--hybrid` and `mcp --pg` get the same semantic search
// the SQLite direct path wires via installDirectVectorSearcher.
func newPGReadService(
	ctx context.Context, cfg config.Config, pgCfg config.PGConfig, keepWarm bool,
) (service.SessionService, func(), error) {
	store, cleanup, err := openPGReadStore(ctx, cfg, pgCfg)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, nil, fmt.Errorf("opening pg store: %w", err)
	}
	if len(cfg.CustomModelPricing) > 0 {
		if priced, ok := store.(customPricingStore); ok {
			priced.SetCustomPricing(cfg.CustomModelPricing)
		}
	}
	var warmer *queryWarmer
	if keepWarm {
		warmCtx, cancel := context.WithCancel(ctx)
		warmer = newQueryWarmer(warmCtx)
		closeStore := cleanup
		cleanup = func() { cancel(); warmer.wait(); closeStore() }
	}
	wireReplicaReadVectorSearchFn(ctx, cfg, pgReplica{}, store, warmer)
	return service.NewReadOnlyBackend(
		store, service.WithModelGroups(service.NewModelGroups(cfg.ModelAliases)),
		service.WithConfiguredDocbank(cfg),
	), cleanup, nil
}
