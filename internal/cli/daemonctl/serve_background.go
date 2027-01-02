package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/daemon"
)

const (
	backgroundServeReadyTimeout     = 5 * time.Second
	BackgroundAutoStartReadyTimeout = 90 * time.Second
)

var errServeStartupInProgress = errors.New(
	"agentsview serve startup is already in progress",
)

var (
	waitForDaemonStartupForEnsure        = runtimestate.WaitForDaemonStartupContext
	StartServeBackgroundProcessForEnsure = StartServeBackgroundProcess
	startServeBackgroundForRun           = StartServeBackground
	StartServeBackgroundProcessForRun    = StartServeBackgroundProcess
	backgroundServeProbeHook             func()
)

type BackgroundLaunchPolicy struct {
	// ConfigOnly starts exclusively from persistent configuration. In
	// particular, NoSync is a CLI/runtime option rather than a config key.
	ConfigOnly bool
	Persistent bool
	Operation  string
	Attached   bool
	OnLaunch   func(pid int, logPath string)
	OnProgress func(*runtimestate.StartupState, time.Duration)
}

type backgroundServeReadyWaitPolicy struct {
	Attached bool
	Observe  func(*runtimestate.StartupState, time.Duration)
}

type BackgroundLaunchResult struct {
	Runtime              *runtimestate.DaemonRuntime
	Started              bool
	LogPath              string
	ChildPID             int
	errorIncludesLogPath bool
}

func (p BackgroundLaunchPolicy) operation() string {
	if p.Operation != "" {
		return p.Operation
	}
	return "serve background"
}

// BackgroundChildEnvVar marks the re-exec'd serve process as the child of a
// background launch. The child reads it to keep the auth token out of
// serve.log; the parent prints the token to the invoking terminal instead.
const (
	PersistentDaemonEnvVar        = "AGENTSVIEW_PERSISTENT_DAEMON"
	updateRestartPersistentEnvVar = "AGENTSVIEW_UPDATE_RESTART_PERSISTENT"
)

func ServeHandoffPortArgs(port int, explicitPort *int) []string {
	if explicitPort != nil {
		return []string{"--port", strconv.Itoa(*explicitPort)}
	}
	if port > 0 {
		return []string{"--restart-port", strconv.Itoa(port)}
	}
	return nil
}

// backgroundLaunchLockPath is the advisory lock that serializes concurrent
// `serve --background` launches for a data dir.
func backgroundLaunchLockPath(dataDir string) string {
	return filepath.Join(dataDir, "serve.background.lock")
}

// AcquireBackgroundLaunchLock takes the background launch lock without
// blocking. ok is false when another launch already holds it.
func AcquireBackgroundLaunchLock(dataDir string) (*flock.Flock, bool) {
	lock, acquired, _ := acquireBackgroundLaunchLockWithError(dataDir)
	return lock, acquired
}

// acquireBackgroundLaunchLockWithError distinguishes a lock held by another
// lifecycle operation from an I/O failure opening or acquiring the lock.
func acquireBackgroundLaunchLockWithError(
	dataDir string,
) (*flock.Flock, bool, error) {
	lock := flock.New(backgroundLaunchLockPath(dataDir))
	locked, err := lock.TryLock()
	locked, err = classifyBackgroundLaunchLockResult(locked, err)
	if err != nil {
		return nil, false, err
	}
	if !locked {
		return nil, false, nil
	}
	return lock, true, nil
}

func isBackgroundLaunchActive(dataDir string) bool {
	lock, ok := AcquireBackgroundLaunchLock(dataDir)
	if ok {
		_ = lock.Unlock()
		return false
	}
	return true
}

// reportBackgroundLaunchInProgress waits for an in-flight startup to publish
// its runtime record and reports the running server, or notes that a launch
// is still in progress when no record appears in time. authToken may be empty
// for a contender that has not loaded config; a require_auth daemon then
// reports as in-progress rather than by URL.
func reportBackgroundLaunchInProgress(ctx context.Context, dataDir, authToken string) {
	waitForBackgroundLaunchOwner(
		ctx, dataDir, authToken, backgroundServeReadyTimeout,
	)
	if rt := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); rt != nil &&
		!rt.ReadOnly && !shouldReplaceDaemonRuntime(rt, buildinfo.Version) {
		fmt.Printf(
			"agentsview already running at %s (pid %d)\n",
			URLFromDaemonRuntime(rt),
			rt.Record.PID,
		)
		return
	}
	fmt.Println("agentsview serve --background is already in progress.")
}

// RunServeBackgroundCommand serializes the launch before loading config.
// Config loading writes config.toml (the cursor secret, and the auth token via
// EnsureAuthToken), so two concurrent launches that loaded config outside the
// lock could clobber each other's writes -- leaving the spawned server using a
// token the parent never printed. Holding the launch lock across both config
// load and token generation makes those writes single-writer.
func RunServeBackgroundCommand(
	cmd *cobra.Command, opts ServeReplacementOptions,
) {
	dataDir, err := config.ResolveDataDir()
	if err != nil {
		cli.Fatal("serve background: resolving data dir: %v", err)
	}
	// The launch lock lives under the data dir, which may not exist on first
	// run.
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		cli.Fatal("serve background: creating data dir: %v", err)
	}

	launchLock, ok := AcquireBackgroundLaunchLock(dataDir)
	if !ok {
		// Another launch holds the lock and owns the config writes. Report
		// without loading config so this process never touches config.toml.
		reportBackgroundLaunchInProgress(cmd.Context(), dataDir, "")
		return
	}
	defer func() { _ = launchLock.Unlock() }()

	RunServeBackground(cmd.Context(), cli.MustLoadConfig(cmd), os.Args[1:], opts)
}

// RunServeBackground preserves the serve --background CLI's fatal and output
// behavior around the reusable, error-returning background launch path.
func RunServeBackground(ctx context.Context,
	cfg config.Config, args []string, opts ServeReplacementOptions,
) {
	progress := &runtimestate.DaemonLaunchProgressWriter{W: os.Stdout}
	result, err := startServeBackgroundForRun(ctx,
		cfg, args, opts, BackgroundLaunchPolicy{
			Persistent: os.Getenv(updateRestartPersistentEnvVar) == "true",
			OnProgress: progress.Progress,
		},
	)
	if err != nil {
		cli.Fatal("%v", err)
	}
	if result.Runtime != nil {
		defer cli.ShowDesktopBetaNotice(cfg.DataDir, cfg.DisablePromo, os.Stdout, os.Stderr)
	}
	if result.Runtime != nil && !result.Started {
		fmt.Printf(
			"agentsview already running at %s (pid %d)\n",
			URLFromDaemonRuntime(result.Runtime),
			result.Runtime.Record.PID,
		)
		return
	}
	if !result.Started {
		return
	}
	if result.Runtime != nil {
		fmt.Printf(
			"agentsview running at %s (pid %d)\n",
			URLFromDaemonRuntime(result.Runtime),
			result.ChildPID,
		)
		fmt.Printf("Logs: %s\n", result.LogPath)
		return
	}

	fmt.Printf(
		"agentsview starting in background (pid %d)\n",
		result.ChildPID,
	)
	fmt.Printf("Logs: %s\n", result.LogPath)
}

// StartServeBackground generates the daemon auth token, checks for an existing
// writable daemon, and starts a detached child when needed. The caller must
// already hold the background launch lock. Unlike RunServeBackground, this
// lower-level entry point returns launch failures for non-CLI callers.
func StartServeBackground(ctx context.Context,
	cfg config.Config,
	args []string,
	opts ServeReplacementOptions,
	policy BackgroundLaunchPolicy,
) (BackgroundLaunchResult, error) {
	var result BackgroundLaunchResult
	operation := policy.operation()
	cfg.PersistentDaemon = cfg.PersistentDaemon || policy.Persistent
	if policy.ConfigOnly {
		cfg.NoSync = false
	}
	replacementCheckStarted := time.Now()
	if err := EnsureServeAuthToken(&cfg); err != nil {
		return result, fmt.Errorf(
			"%s: generating auth token: %w", operation, err,
		)
	}
	if cfg.RequireAuth {
		if cfg.AuthToken != "" {
			fmt.Println("Auth enabled. Token is configured.")
		}
	}
	if err := validateUniqueWritableDaemonSet(ctx, cfg.DataDir, cfg.AuthToken); err != nil {
		return result, fmt.Errorf("%s: %w", operation, err)
	}

	decision := decideServeDaemonReplacement(ctx, cfg, opts)
	switch decision.Action {
	case serveReplacementNone:
	case serveReplacementUseExisting:
		if rt := decision.Runtime; rt != nil {
			result.Runtime = rt
			result.ChildPID = rt.Record.PID
		}
		return result, nil
	case serveReplacementAuto, serveReplacementExplicit:
		waitedForExternalStartup := false
		if waited, err := waitForExternalServeStartupBeforeReplacement(
			ctx,
			cfg.DataDir,
			cfg.AuthToken,
			backgroundServeReadyTimeout,
		); waited {
			waitedForExternalStartup = true
			if err != nil {
				if errors.Is(err, errServeStartupInProgress) {
					fmt.Println(errServeStartupInProgress.Error() + ".")
					return result, nil
				}
				return result, fmt.Errorf("%s: %w", operation, err)
			}
		}
		decision = refreshServeDaemonReplacementDecision(ctx,
			cfg, opts, decision, waitedForExternalStartup,
			replacementCheckStarted,
		)
		switch decision.Action {
		case serveReplacementNone:
		case serveReplacementUseExisting:
			if rt := decision.Runtime; rt != nil {
				result.Runtime = rt
				result.ChildPID = rt.Record.PID
			}
			return result, nil
		case serveReplacementAuto, serveReplacementExplicit:
			// RunServeBackgroundCommand holds the background launch lock across
			// this stop/start sequence, so another CLI launcher cannot race into
			// the replacement gap.
			if err := PrepareBackgroundReplacement(ctx,
				&cfg, decision.Runtime, !policy.ConfigOnly,
			); err != nil {
				return result, fmt.Errorf("%s: %w", operation, err)
			}
			fmt.Println("Replacing agentsview daemon")
			for _, line := range serveDaemonReplacementLines(decision) {
				fmt.Println(line)
			}
			if err := StopDaemonRuntimeForUpgrade(ctx, cfg, decision.Runtime); err != nil {
				return result, fmt.Errorf(
					"%s: stopping daemon before restart: %w",
					operation, err,
				)
			}
		case serveReplacementRefuse:
			return result, fmt.Errorf(
				"%s: %s", operation,
				strings.Join(serveDaemonConflictLines(decision), "\n"),
			)
		default:
			return result, fmt.Errorf(
				"%s: unknown serve replacement action %d",
				operation, decision.Action,
			)
		}
	case serveReplacementRefuse:
		return result, fmt.Errorf(
			"%s: %s", operation,
			strings.Join(serveDaemonConflictLines(decision), "\n"),
		)
	default:
		return result, fmt.Errorf(
			"%s: unknown serve replacement action %d",
			operation, decision.Action,
		)
	}

	// A writable daemon (a foreground `serve` or a prior background launch)
	// is mid-startup and holds the start lock but has not yet published a
	// runtime record. Wait for it instead of racing a second server.
	if runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		reportBackgroundLaunchInProgress(ctx, cfg.DataDir, cfg.AuthToken)
		return result, nil
	}

	if policy.ConfigOnly {
		args = []string{"serve"}
	} else {
		args = ServeBackgroundChildArgs(args)
	}
	args = ServeBackgroundArgsWithNoSync(args, cfg.NoSync)
	logOffset := backgroundServeLogSize(cfg.DataDir)
	child, logPath, err := StartServeBackgroundProcessForRun(ctx, cfg, args)
	result.LogPath = logPath
	if err != nil {
		return result, fmt.Errorf("%s: %w", operation, err)
	}
	result.Started = true
	result.ChildPID = child.Process.Pid
	if policy.OnLaunch != nil {
		policy.OnLaunch(result.ChildPID, logPath)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- child.Wait()
	}()

	rt, err := waitForBackgroundServeReadyWithPolicy(
		ctx,
		cfg.DataDir,
		cfg.AuthToken,
		waitCh,
		backgroundServeReadyTimeout,
		backgroundServeReadyWaitPolicy{
			Attached: policy.Attached,
			Observe:  policy.OnProgress,
		},
	)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return result, fmt.Errorf(
				"%s: waiting for server readiness: %w", operation, err,
			)
		}
		result.errorIncludesLogPath = true
		return result, fmt.Errorf("%s: %w", operation,
			backgroundServeExitError(err, logPath, logOffset))
	}
	result.Runtime = rt
	return result, nil
}

func validateUniqueWritableDaemonSet(ctx context.Context, dataDir, authToken string) error {
	records, err := runtimestate.WritableDaemonRecords(ctx, dataDir, authToken)
	if err != nil {
		return fmt.Errorf("inspecting writable daemon runtimes: %w", err)
	}
	if len(records) <= 1 {
		return nil
	}
	return fmt.Errorf(
		"multiple writable agentsview daemons are running (pids %s); refusing startup or replacement; run `agentsview daemon status`, then `agentsview daemon stop` before retrying",
		formatRecordPIDList(records),
	)
}

func PrepareBackgroundReplacement(ctx context.Context,
	cfg *config.Config, rt *runtimestate.DaemonRuntime, adoptRuntimeOptions bool,
) error {
	if cfg == nil {
		return errors.New("nil replacement config")
	}
	if err := validateUniqueWritableDaemonSet(ctx, cfg.DataDir, cfg.AuthToken); err != nil {
		return err
	}
	if err := checkBackgroundReplacementDataVersion(ctx, cfg); err != nil {
		return err
	}
	if adoptRuntimeOptions {
		adoptDaemonRuntimeLaunchOptions(cfg, rt)
	}
	validationCfg := *cfg
	if validationCfg.Host == "" {
		// Config loading supplies the loopback default. Keep direct callers
		// and tests with a zero-value host aligned with that final child
		// configuration rather than treating an omitted host as non-loopback.
		validationCfg.Host = "127.0.0.1"
	}
	if err := managedcaddy.ValidateServeConfig(validationCfg); err != nil {
		return fmt.Errorf("invalid serve configuration: %w", err)
	}
	return nil
}

// Implicit launches re-exec serve with cfg.DataDir and preserve the
// incumbent's externally visible launch options (host, port, auth, and
// no-sync) so an upgrade replacement keeps existing bookmarks and bindings
// working. Validate what that child will load before stopping a healthy
// incumbent.
//
// The child reads require_auth from config.toml and the environment. When only
// the incumbent's --require-auth flag turned it on, childArgs carries that flag.
func prepareAutoStartReplacement(
	ctx context.Context, cfg *config.Config, rt *runtimestate.DaemonRuntime,
) (childArgs []string, stopCfg config.Config, err error) {
	effective, err := config.LoadReadOnlyAt(cfg.DataDir)
	if err != nil {
		return nil, config.Config{}, fmt.Errorf("loading replacement config: %w", err)
	}
	configHost := strings.TrimSpace(effective.Host)
	if configHost == "" {
		configHost = "127.0.0.1"
	}
	if !effective.RequireAuth && incumbentRequiresAuth(ctx, rt) {
		effective.RequireAuth = true
		childArgs = append(childArgs, "--require-auth")
	}
	// Preserve the caller's archive check and discovery credentials. Runtime
	// NoSync adoption must reach the child arguments after validation.
	effective.DBPath = cfg.DBPath
	effective.AuthToken = cfg.AuthToken
	effective.NoSync = cfg.NoSync || (rt != nil && rt.NoSync && !rt.Temporary())
	effective.PersistentDaemon = cfg.PersistentDaemon
	// Validate the loaded config first so an invalid config.toml (for example,
	// non-loopback host without require_auth) cannot be masked by adopting a
	// loopback incumbent host.
	if err := PrepareBackgroundReplacement(ctx, &effective, rt, true); err != nil {
		return nil, config.Config{}, err
	}
	stopCfg = *cfg
	stopCfg.Host = configHost
	stopCfg.Port = effective.Port
	stopCfg.PortExplicit = effective.PortExplicit
	stopCfg.RequireAuth = effective.RequireAuth
	stopCfg.NoSync = effective.NoSync
	stopCfg.PersistentDaemon = effective.PersistentDaemon
	if rt != nil {
		// Automatic CLI replacement keeps the running daemon's bind host and
		// port so open browser tabs and proxies do not break silently; run
		// `agentsview daemon restart` to switch to a changed host in config.
		incumbentHost := strings.TrimSpace(rt.Host)
		if incumbentHost != "" && incumbentHost != configHost &&
			(managedcaddy.IsLoopbackHost(incumbentHost) || effective.RequireAuth) {
			candidate := effective
			candidate.Host = incumbentHost
			if err := managedcaddy.ValidateServeConfig(candidate); err == nil {
				childArgs = append(childArgs, "--host", incumbentHost)
				stopCfg.Host = incumbentHost
			}
		}
		childArgs = append(childArgs, ServeHandoffPortArgs(rt.Port, rt.ExplicitPort)...)
		if rt.ExplicitPort != nil {
			stopCfg.Port = *rt.ExplicitPort
			stopCfg.PortExplicit = true
		}
	}
	cfg.NoSync = effective.NoSync
	cfg.PersistentDaemon = effective.PersistentDaemon
	return childArgs, stopCfg, nil
}

// incumbentRequiresAuth reports whether the running daemon asks for a token now.
// Its runtime record can be out of date, because Settings changes this while the
// daemon runs. Only a clear answer without a token means that it needs none.
func incumbentRequiresAuth(ctx context.Context, rt *runtimestate.DaemonRuntime) bool {
	info, err := runtimestate.ProbeRuntime(ctx, rt.Record, "", daemon.ProbeOptions{
		ExpectedService: runtimestate.DaemonService,
		Timeout:         runtimestate.RuntimeProbeTimeout(),
	})
	return err != nil || info.PID != rt.Record.PID
}

func EnsureBackgroundServe(
	ctx context.Context,
	cfg *config.Config,
	waitTimeout time.Duration,
	allowReplacement bool,
) (*runtimestate.DaemonRuntime, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if waitTimeout <= 0 {
		waitTimeout = BackgroundAutoStartReadyTimeout
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating data dir: %w", err)
	}

	var launchLock *flock.Flock
	var replacementArgs []string
	var replacedURL string
	var replacedBind string
	for {
		var ok bool
		launchLock, ok = AcquireBackgroundLaunchLock(cfg.DataDir)
		if ok {
			break
		}
		waitForBackgroundLaunchOwner(
			ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
		)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cfg.AuthToken == "" {
			AdoptBackgroundLaunchConfig(cfg)
		}
		if retryLock, retryOK := AcquireBackgroundLaunchLock(
			cfg.DataDir,
		); retryOK {
			_ = retryLock.Unlock()
			continue
		}
		if rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil &&
			!rt.ReadOnly {
			if allowReplacement && shouldReplaceDaemonRuntime(rt, buildinfo.Version) {
				return nil, errors.New("agentsview serve --background is already in progress")
			}
			return rt, nil
		}
		if rt, err := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
			cfg.DataDir, cfg.AuthToken,
		); err != nil {
			if !allowReplacement {
				return nil, longLivedDaemonCompatibilityError(err, DaemonRuntimeAhead(rt))
			}
			return nil, fmt.Errorf(
				"incompatible daemon is already running: %w; run "+
					"`agentsview daemon stop` before starting this version",
				err,
			)
		}
		if runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
			return nil, errors.New("agentsview serve --background is already in progress")
		}
		return nil, errors.New("agentsview serve --background did not publish a runtime record")
	}
	defer func() { _ = launchLock.Unlock() }()

	if err := EnsureServeAuthToken(cfg); err != nil {
		return nil, fmt.Errorf("generating auth token: %w", err)
	}
	if err := validateUniqueWritableDaemonSet(ctx, cfg.DataDir, cfg.AuthToken); err != nil {
		return nil, err
	}

probeDaemon:
	if rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil &&
		!rt.ReadOnly {
		if allowReplacement && ShouldReplaceForLookup(ctx, cfg, rt) {
			if waited, err := waitForExternalServeStartupBeforeReplacement(
				ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
			); waited {
				if err != nil {
					return nil, err
				}
				goto probeDaemon
			}
			if serveReplacementTargetChanged(ctx, *cfg, rt) {
				goto probeDaemon
			}
			childArgs, stopCfg, err := prepareAutoStartReplacement(ctx, cfg, rt)
			if err != nil {
				return nil, err
			}
			replacementArgs = childArgs
			replacedURL = URLFromDaemonRuntime(rt)
			replacedBind = daemonBindAddress(rt)
			if err := StopDaemonRuntimeForUpgrade(ctx, stopCfg, rt); err != nil {
				return nil, fmt.Errorf(
					"stopping daemon with different version before restart: %w",
					err,
				)
			}
		} else {
			return rt, nil
		}
	}
	if rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil &&
		!rt.ReadOnly {
		return rt, nil
	}
	if rt, err := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
		cfg.DataDir, cfg.AuthToken,
	); err != nil {
		if !allowReplacement {
			return nil, longLivedDaemonCompatibilityError(err, DaemonRuntimeAhead(rt))
		}
		if rt != nil && shouldReplaceIncompatibleDaemonRuntime(rt, buildinfo.Version) {
			if waited, err := waitForExternalServeStartupBeforeReplacement(
				ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
			); waited {
				if err != nil {
					return nil, err
				}
				goto probeDaemon
			}
			if serveReplacementTargetChanged(ctx, *cfg, rt) {
				goto probeDaemon
			}
			childArgs, stopCfg, err := prepareAutoStartReplacement(ctx, cfg, rt)
			if err != nil {
				return nil, err
			}
			replacementArgs = childArgs
			replacedURL = URLFromDaemonRuntime(rt)
			replacedBind = daemonBindAddress(rt)
			if stopErr := StopDaemonRuntimeForUpgrade(ctx, stopCfg, rt); stopErr != nil {
				return nil, fmt.Errorf(
					"stopping daemon with different version before restart: %w",
					stopErr,
				)
			}
		} else {
			return nil, fmt.Errorf(
				"incompatible daemon is already running: %w; run "+
					"`agentsview daemon stop` before starting this version",
				err,
			)
		}
	}
	if runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		waitForDaemonStartupForEnsure(
			ctx, cfg.DataDir, waitTimeout, cfg.AuthToken,
		)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil &&
			!rt.ReadOnly {
			return rt, nil
		}
		stoppedUpgradeable := false
		if rt, err := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
			cfg.DataDir, cfg.AuthToken,
		); err != nil {
			if !allowReplacement {
				return nil, longLivedDaemonCompatibilityError(err, DaemonRuntimeAhead(rt))
			}
			if rt != nil && shouldReplaceIncompatibleDaemonRuntime(rt, buildinfo.Version) {
				if waited, err := waitForExternalServeStartupBeforeReplacement(
					ctx, cfg.DataDir, cfg.AuthToken, waitTimeout,
				); waited {
					if err != nil {
						return nil, err
					}
					goto probeDaemon
				}
				if serveReplacementTargetChanged(ctx, *cfg, rt) {
					goto probeDaemon
				}
				childArgs, stopCfg, err := prepareAutoStartReplacement(ctx, cfg, rt)
				if err != nil {
					return nil, err
				}
				replacementArgs = childArgs
				replacedURL = URLFromDaemonRuntime(rt)
				replacedBind = daemonBindAddress(rt)
				if stopErr := StopDaemonRuntimeForUpgrade(ctx, stopCfg, rt); stopErr != nil {
					return nil, fmt.Errorf(
						"stopping daemon with different version before restart: %w",
						stopErr,
					)
				}
				stoppedUpgradeable = true
			} else {
				return nil, fmt.Errorf(
					"incompatible daemon is already running: %w; run "+
						"`agentsview daemon stop` before starting this version",
					err,
				)
			}
		}
		if !stoppedUpgradeable {
			return nil, cli.ErrLocalDaemonUnreachable
		}
	}

	// With no daemon visible, a held write lock means a server started here
	// could not open the archive. The launch lock keeps a foreground serve and
	// direct writers from taking the write lock during this probe.
	lock, err := runtimestate.TryAcquireWriteOwnerLock(runtimestate.WriteLockDataDir(*cfg))
	if err != nil {
		return nil, fmt.Errorf(
			"cannot auto-start the agentsview daemon: %w", err,
		)
	}
	if err := lock.Close(); err != nil {
		return nil, err
	}

	args := append([]string{"serve"}, replacementArgs...)
	args = ServeBackgroundArgsWithNoSync(args, cfg.NoSync)
	args = serveBackgroundArgsWithSkipInitialSync(args, cfg.SkipInitialSync)
	logOffset := backgroundServeLogSize(cfg.DataDir)
	child, logPath, err := StartServeBackgroundProcessForEnsure(ctx, *cfg, args)
	if err != nil {
		return nil, err
	}
	progress := runtimestate.DaemonLaunchProgressWriter{W: runtimestate.DaemonProgressWriter(ctx)}
	progress.Launch(child.Process.Pid, logPath)
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- child.Wait()
	}()
	rt, err := waitForBackgroundServeReady(
		ctx, cfg.DataDir, cfg.AuthToken, waitCh, waitTimeout,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, daemonWaitCanceledError("daemon autostart", BackgroundLaunchResult{
				ChildPID: child.Process.Pid, LogPath: logPath,
			})
		}
		return nil, backgroundServeExitError(err, logPath, logOffset)
	}
	if rt == nil {
		return nil, fmt.Errorf(
			"server did not become ready within %s; logs: %s",
			waitTimeout, logPath,
		)
	}
	if replacedURL != "" || replacedBind != "" {
		newURL := URLFromDaemonRuntime(rt)
		newBind := daemonBindAddress(rt)
		if replacedURL != "" && newURL != "" && newURL != replacedURL {
			fmt.Fprintf(
				runtimestate.DaemonProgressWriter(ctx),
				"agentsview: background server restarted at %s (previously %s)\n",
				newURL, replacedURL,
			)
		} else if replacedBind != "" && newBind != "" && newBind != replacedBind {
			fmt.Fprintf(
				runtimestate.DaemonProgressWriter(ctx),
				"agentsview: background server restarted on %s (previously bound %s)\n",
				newBind, replacedBind,
			)
		}
	}
	return rt, nil
}

func daemonBindAddress(rt *runtimestate.DaemonRuntime) string {
	if rt == nil || rt.Port <= 0 {
		return ""
	}
	host := strings.TrimSpace(rt.Host)
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(rt.Port))
}

func waitForExternalServeStartup(
	ctx context.Context,
	dataDir string,
	authToken string,
	waitTimeout time.Duration,
) (*runtimestate.DaemonRuntime, bool, error) {
	if !runtimestate.IsExternalDaemonStarting(ctx, dataDir) {
		return nil, false, nil
	}
	if waitTimeout <= 0 {
		waitTimeout = backgroundServeReadyTimeout
	}
	started := time.Now()
	deadline := started.Add(waitTimeout)
	progress := runtimestate.DaemonLaunchProgressWriter{W: runtimestate.DaemonProgressWriter(ctx)}
	var lastUpdate time.Time
	for runtimestate.IsExternalDaemonStarting(ctx, dataDir) {
		if backgroundServeProbeHook != nil {
			backgroundServeProbeHook()
		}
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		if rt := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); rt != nil &&
			!rt.ReadOnly && rt.RuntimeFallback {
			return rt, true, nil
		}
		state := runtimestate.ReadStartupState(dataDir)
		if state != nil && state.UpdatedAt.After(lastUpdate) {
			lastUpdate = state.UpdatedAt
			deadline = time.Now().Add(waitTimeout)
		}
		progress.Progress(state, runtimestate.StartupSnapshotElapsed(state, started, time.Now()))
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, true, errServeStartupInProgress
		}
		wait := min(remaining, runtimestate.StartProbeTick())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, true, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if rt := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken); rt != nil && !rt.ReadOnly {
		return rt, true, nil
	}
	if rt, err := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
		dataDir, authToken,
	); rt != nil && err != nil {
		return nil, true, fmt.Errorf(
			"incompatible daemon is already running: %w; run "+
				"`agentsview daemon stop` before starting this version",
			err,
		)
	}
	return nil, true, errors.New("agentsview serve startup finished without publishing a writable " +
		"runtime record",
	)
}

func waitForExternalServeStartupBeforeReplacement(
	ctx context.Context,
	dataDir string,
	authToken string,
	waitTimeout time.Duration,
) (bool, error) {
	rt, waited, err := waitForExternalServeStartup(
		ctx, dataDir, authToken, waitTimeout,
	)
	if rt != nil && rt.RuntimeFallback {
		return false, err
	}
	if !waited {
		return false, nil
	}
	if err != nil && (errors.Is(err, errServeStartupInProgress) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)) {
		return true, err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	return true, nil
}

func refreshServeDaemonReplacementDecision(
	ctx context.Context, cfg config.Config,
	opts ServeReplacementOptions,
	original serveReplacementDecision,
	waitedForExternalStartup bool,
	replacementCheckStarted time.Time,
) serveReplacementDecision {
	if !opts.Replace {
		decision := decideServeDaemonReplacement(ctx, cfg, opts)
		if decision.Runtime == nil &&
			replacementTargetStillStopConfirmed(cfg, original.Runtime) {
			return original
		}
		return decision
	}
	decision := decideServeDaemonReplacement(ctx,
		cfg, ServeReplacementOptions{},
	)
	if decision.Action == serveReplacementUseExisting &&
		!sameDaemonReplacementTarget(original.Runtime, decision.Runtime) {
		return decision
	}
	// A foreground startup may publish its runtime while still holding the
	// start lock. If that startup wins, reuse the daemon it just published
	// instead of treating --replace as permission to stop it.
	if waitedForExternalStartup &&
		decision.Action == serveReplacementUseExisting &&
		daemonRuntimeStartedAfter(decision.Runtime, replacementCheckStarted) {
		return decision
	}
	if decision.Runtime == nil &&
		replacementTargetStillStopConfirmed(cfg, original.Runtime) {
		return original
	}
	return decideServeDaemonReplacement(ctx, cfg, opts)
}

func daemonRuntimeStartedAfter(rt *runtimestate.DaemonRuntime, started time.Time) bool {
	return rt != nil &&
		!rt.Record.StartedAt.IsZero() &&
		rt.Record.StartedAt.After(started)
}

func serveReplacementTargetChanged(
	ctx context.Context, cfg config.Config, original *runtimestate.DaemonRuntime,
) bool {
	decision := decideServeDaemonReplacement(ctx, cfg, ServeReplacementOptions{})
	if decision.Runtime == nil {
		return !replacementTargetStillStopConfirmed(cfg, original)
	}
	return !sameDaemonReplacementTarget(original, decision.Runtime)
}

func replacementTargetStillStopConfirmed(
	cfg config.Config, original *runtimestate.DaemonRuntime,
) bool {
	return original != nil && StopTargetConfirmed(original.Record, cfg.AuthToken)
}

func sameDaemonReplacementTarget(a, b *runtimestate.DaemonRuntime) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Record.PID == b.Record.PID &&
		a.Record.Address == b.Record.Address
}

func checkBackgroundReplacementDataVersion(ctx context.Context, cfg *config.Config) error {
	if cfg == nil || cfg.DBPath == "" {
		return nil
	}
	return db.CheckDataVersion(ctx, cfg.DBPath)
}

func waitForBackgroundLaunchOwner(
	ctx context.Context,
	dataDir string,
	authToken string,
	waitTimeout time.Duration,
) {
	deadline := time.Now().Add(waitTimeout)
	incumbent := runtimestate.FindDaemonRuntime(ctx, dataDir, authToken)
	for {
		// waitForExternalServeStartup treats a non-positive timeout as its
		// default, so stop here rather than pass an expired deadline.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		if backgroundServeProbeHook != nil {
			backgroundServeProbeHook()
		}
		if runtimestate.IsExternalDaemonStarting(ctx, dataDir) {
			_, _, _ = waitForExternalServeStartup(
				ctx, dataDir, authToken, remaining,
			)
		}
		if ctx.Err() != nil {
			return
		}
		if launchOwnerPublishedRuntime(runtimestate.FindDaemonRuntime(ctx, dataDir, authToken), incumbent) {
			return
		}
		if runtimestate.IsLocalDaemonActive(ctx, dataDir, authToken) {
			if runtimestate.WaitForDaemonStartupContext(
				ctx, dataDir, time.Until(deadline), authToken,
			) && launchOwnerPublishedRuntime(
				runtimestate.FindDaemonRuntime(ctx, dataDir, authToken), incumbent,
			) {
				return
			}
			if err := ctx.Err(); err != nil {
				return
			}
			launchLock, ok := AcquireBackgroundLaunchLock(dataDir)
			if ok {
				_ = launchLock.Unlock()
				// The parent launch lock can clear before the child has
				// published its writable runtime. Keep waiting through that
				// handoff instead of treating a read-only mirror as success.
				if !runtimestate.IsDaemonStarting(ctx, dataDir) {
					return
				}
			}
		} else {
			launchLock, ok := AcquireBackgroundLaunchLock(dataDir)
			if ok {
				_ = launchLock.Unlock()
				return
			}
		}
		wait := min(time.Until(deadline), runtimestate.StartProbeTick())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// launchOwnerPublishedRuntime reports whether rt is a daemon the launch owner
// finished starting. While the owner holds the launch lock it may be stopping
// the incumbent (a restart) or an older daemon (a version replacement), so
// neither counts until the lock clears.
func launchOwnerPublishedRuntime(rt, incumbent *runtimestate.DaemonRuntime) bool {
	return rt != nil && !rt.ReadOnly &&
		!shouldReplaceDaemonRuntime(rt, buildinfo.Version) &&
		!sameDaemonReplacementTarget(rt, incumbent)
}

func AdoptBackgroundLaunchConfig(cfg *config.Config) {
	reloaded, err := config.LoadMinimal()
	if err != nil {
		return
	}
	if reloaded.DataDir != cfg.DataDir {
		return
	}
	cfg.RequireAuth = reloaded.RequireAuth
	cfg.AuthToken = reloaded.AuthToken
}

func StartServeBackgroundProcess(ctx context.Context,
	cfg config.Config,
	args []string,
) (*exec.Cmd, string, error) {
	logPath := runtimestate.ServeLogPath(cfg.DataDir)
	if err := ctx.Err(); err != nil {
		return nil, logPath, err
	}
	// Surface the actionable version error in the caller before re-exec hides
	// it behind a child exit status. The child also checks before any writes.
	if err := db.CheckDataVersion(ctx, cfg.DBPath); err != nil {
		return nil, logPath, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, logPath, fmt.Errorf("finding executable: %w", err)
	}
	// 0o600: the child writes its startup output here, which can include
	// auth details, so keep the log readable only by the owner.
	logFile, err := os.OpenFile(
		logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600,
	)
	if err != nil {
		return nil, logPath, fmt.Errorf("opening log file: %w", err)
	}
	defer logFile.Close()

	if _, err := fmt.Fprintf(
		logFile,
		"\n--- agentsview serve background start %s ---\n",
		time.Now().Format(time.RFC3339),
	); err != nil {
		return nil, logPath, fmt.Errorf("writing log header: %w", err)
	}

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return nil, logPath, fmt.Errorf("opening null device: %w", err)
	}
	defer devNull.Close()

	childArgs := ServeBackgroundChildArgs(args)
	// The daemon outlives the launcher; readiness still uses the caller context.
	cmd := consolewindow.CommandContext(context.WithoutCancel(ctx), exe, childArgs...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(env string) bool { return strings.HasPrefix(env, updateRestartPersistentEnvVar+"=") }), runtimestate.BackgroundChildEnvVar+"=1", PersistentDaemonEnvVar+"="+strconv.FormatBool(cfg.PersistentDaemon))
	if cfg.DataDir != "" {
		cmd.Env = append(cmd.Env, "AGENTSVIEW_DATA_DIR="+cfg.DataDir)
	}
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureServeBackgroundCommand(cmd)
	if err := cmd.Start(); err != nil {
		return nil, logPath, fmt.Errorf("starting server: %w", err)
	}
	return cmd, logPath, nil
}

func backgroundServeLogSize(dataDir string) int64 {
	if info, err := os.Stat(runtimestate.ServeLogPath(dataDir)); err == nil {
		return info.Size()
	}
	return 0
}

func backgroundServeExitError(cause error, logPath string, logOffset int64) error {
	err := fmt.Errorf("server exited before becoming ready: %w\nLogs: %s", cause, logPath)
	logFile, openErr := os.Open(logPath)
	if openErr != nil {
		return err
	}
	defer logFile.Close()
	info, statErr := logFile.Stat()
	if statErr != nil {
		return err
	}
	// Read only this launch's output, bounded even after a verbose startup.
	const maxOutput = 8 * 1024
	start := max(logOffset, info.Size()-maxOutput)
	output, readErr := io.ReadAll(io.NewSectionReader(logFile, start, maxOutput))
	if readErr != nil || len(strings.TrimSpace(string(output))) == 0 {
		return err
	}
	return fmt.Errorf("%w\n\n%s", err, strings.TrimSpace(string(output)))
}

func ServeBackgroundChildArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if isBackgroundChildStrippedFlagArg(arg) {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func adoptDaemonRuntimeLaunchOptions(cfg *config.Config, rt *runtimestate.DaemonRuntime) {
	if cfg == nil || rt == nil {
		return
	}
	cfg.PersistentDaemon = cfg.PersistentDaemon || rt.Persistent
}

func ServeBackgroundArgsWithNoSync(args []string, noSync bool) []string {
	if !noSync {
		return args
	}
	for _, arg := range args {
		for _, name := range []string{"--no-sync", "-no-sync"} {
			if arg == name || strings.HasPrefix(arg, name+"=") {
				return args
			}
		}
	}
	out := append([]string(nil), args...)
	return append(out, "--no-sync")
}

func serveBackgroundArgsWithSkipInitialSync(
	args []string, skipInitialSync bool,
) []string {
	if !skipInitialSync {
		return args
	}
	for _, arg := range args {
		if arg == "--skip-initial-sync" ||
			strings.HasPrefix(arg, "--skip-initial-sync=") {
			return args
		}
	}
	out := append([]string(nil), args...)
	return append(out, "--skip-initial-sync")
}

// isBackgroundChildStrippedFlagArg reports whether arg is a serve flag that
// belongs only to the launching parent. The legacy flag normalizer rewrites
// single-dash forms before Cobra parses, so raw child args still need both
// spellings stripped.
func isBackgroundChildStrippedFlagArg(arg string) bool {
	for _, name := range []string{
		"--background",
		"-background",
		"--replace",
		"-replace",
	} {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

// waitForBackgroundServeReady polls for the spawned child to publish a
// writable runtime record and clear its startup lock. It returns the runtime
// once ready, nil on timeout (the child is still starting), or an error if the
// child exits first.
func waitForBackgroundServeReady(
	ctx context.Context,
	dataDir string,
	authToken string,
	waitCh <-chan error,
	timeout time.Duration,
) (*runtimestate.DaemonRuntime, error) {
	progress := runtimestate.DaemonLaunchProgressWriter{W: runtimestate.DaemonProgressWriter(ctx)}
	return waitForBackgroundServeReadyWithPolicy(
		ctx, dataDir, authToken, waitCh, timeout,
		backgroundServeReadyWaitPolicy{Observe: progress.Progress},
	)
}

// probeBackgroundServeReady returns a ready writable runtime once startup has
// completed, or (nil, starting) while the child is still starting. A published
// runtime record is not ready to hand off until the child also releases its
// start lock; a startup-state fallback intentionally keeps that lock as its
// active marker.
func probeBackgroundServeReady(ctx context.Context, dataDir, authToken string) (*runtimestate.DaemonRuntime, bool) {
	rt := runtimestate.FindWritableDaemonRuntime(ctx, dataDir, authToken)
	if rt != nil && rt.RuntimeFallback {
		return rt, false
	}
	starting := runtimestate.IsDaemonStarting(ctx, dataDir)
	if rt != nil && !starting {
		return rt, false
	}
	return nil, starting
}

func waitForBackgroundServeReadyWithPolicy(
	ctx context.Context,
	dataDir string,
	authToken string,
	waitCh <-chan error,
	timeout time.Duration,
	policy backgroundServeReadyWaitPolicy,
) (*runtimestate.DaemonRuntime, error) {
	startedAt := time.Now()
	var timer *time.Timer
	var timeoutC <-chan time.Time
	if !policy.Attached {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}
	ticker := time.NewTicker(runtimestate.StartProbeTick())
	defer ticker.Stop()
	var lastStartupUpdate time.Time

	for {
		rt, starting := probeBackgroundServeReady(ctx, dataDir, authToken)
		if rt != nil {
			return rt, nil
		}
		var snapshot *runtimestate.StartupState
		if starting && (policy.Observe != nil || timer != nil) {
			snapshot = runtimestate.ReadStartupState(dataDir)
		}
		if timer != nil && snapshot != nil &&
			snapshot.UpdatedAt.After(lastStartupUpdate) {
			lastStartupUpdate = snapshot.UpdatedAt
			timer.Reset(timeout)
		}
		if policy.Observe != nil {
			policy.Observe(snapshot, runtimestate.StartupSnapshotElapsed(snapshot, startedAt, time.Now()))
		}

		select {
		case err := <-waitCh:
			if err == nil {
				err = errors.New("server process exited")
			}
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		case <-timeoutC:
			rt, starting := probeBackgroundServeReady(ctx, dataDir, authToken)
			if rt != nil {
				return rt, nil
			}
			var latest *runtimestate.StartupState
			if starting {
				latest = runtimestate.ReadStartupState(dataDir)
			}
			if latest != nil && latest.UpdatedAt.After(lastStartupUpdate) {
				lastStartupUpdate = latest.UpdatedAt
				timer.Reset(timeout)
				continue
			}
			return nil, nil
		}
	}
}
