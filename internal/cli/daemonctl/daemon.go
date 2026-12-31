// Package daemonctl finds, starts, stops and restarts the local daemon, picks the
// way a command reaches the archive, and opens the archive for reading or writing.
package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/kit/daemon"
)

type DaemonLaunchLock interface {
	Unlock() error
}

type DaemonLaunchObservation struct {
	LockHeld           bool
	Starting           bool
	Snapshot           *runtimestate.StartupState
	Records            []daemon.RuntimeRecord
	UnconfirmedRecords []daemon.RuntimeRecord
	Err                error
}

type daemonLaunchWaitDeps struct {
	acquireLaunchLock  func(string) (*flock.Flock, bool, error)
	LoadReadOnlyConfig func() (config.Config, error)
	WritableRecords    func(context.Context, string, string) ([]daemon.RuntimeRecord, error)
	confirmed          func(daemon.RuntimeRecord, string) bool
	probe              func(daemon.RuntimeRecord, string) bool
	isStarting         func(context.Context, string) bool
	readStartupState   func(string) *runtimestate.StartupState
	now                func() time.Time
	sleep              func(time.Duration)
	timeout            time.Duration
	tick               time.Duration
	OnAttempt          func()
}

func DefaultDaemonLaunchWaitDeps() daemonLaunchWaitDeps {
	return daemonLaunchWaitDeps{
		acquireLaunchLock:  acquireBackgroundLaunchLockWithError,
		LoadReadOnlyConfig: config.LoadReadOnly,
		WritableRecords:    runtimestate.WritableDaemonRecords,
		// Discovery may reuse a reachable daemon in another PID namespace.
		// Only signaling requires a confirmed local process identity.
		confirmed: func(rec daemon.RuntimeRecord, authToken string) bool {
			return DaemonRecordPingConfirmed(rec, authToken) || processIdentityConfirmed(rec)
		},
		probe:            DaemonRecordPingConfirmed,
		isStarting:       runtimestate.IsDaemonStarting,
		readStartupState: runtimestate.ReadStartupState,
		now:              time.Now,
		sleep:            time.Sleep,
		timeout:          backgroundServeReadyTimeout,
		tick:             runtimestate.StartProbeTick(),
	}
}

type DaemonCommandDeps struct {
	PersistRuntime             func(context.Context, config.Config, *runtimestate.DaemonRuntime) error
	ResolveDataDir             func() (string, error)
	MkdirAll                   func(string, os.FileMode) error
	LoadConfig                 func() (config.Config, error)
	LoadReadOnlyConfig         func() (config.Config, error)
	AcquireLaunchLockWithError func(string) (DaemonLaunchLock, bool, error)
	WaitContendedLaunch        func(context.Context, string) DaemonLaunchObservation
	WritableRecords            func(context.Context, string, string) ([]daemon.RuntimeRecord, error)
	StatusRecords              func(context.Context, string, string) ([]daemon.RuntimeRecord, error)
	IsStarting                 func(context.Context, string) bool
	ReadStartupState           func(string) *runtimestate.StartupState
	StartBackground            func(context.Context, config.Config, []string, ServeReplacementOptions, BackgroundLaunchPolicy) (BackgroundLaunchResult, error)
	StopTargetConfirmed        func(daemon.RuntimeRecord, string) bool
	StopProcess                func(daemon.RuntimeRecord, time.Duration) error
	StopCaddy                  func(io.Writer, daemon.RuntimeRecord) error
	ValidateConfig             func(config.Config) error
	CheckDataVersion           func(context.Context, string) error
	ProbeRecord                func(daemon.RuntimeRecord, string) (daemon.PingInfo, bool)
	rawSyncStatusLines         func(context.Context, string, string, bool) []string
	writableRuntime            func(context.Context, string, string) *runtimestate.DaemonRuntime
	Now                        func() time.Time
}

func DefaultDaemonCommandDeps() DaemonCommandDeps {
	return DaemonCommandDeps{
		PersistRuntime:     persistDaemonRuntime,
		ResolveDataDir:     config.ResolveDataDir,
		MkdirAll:           os.MkdirAll,
		LoadConfig:         config.LoadMinimal,
		LoadReadOnlyConfig: config.LoadReadOnly,
		AcquireLaunchLockWithError: func(dataDir string) (DaemonLaunchLock, bool, error) {
			return acquireBackgroundLaunchLockWithError(dataDir)
		},
		WaitContendedLaunch: waitForDaemonLaunchContention,
		WritableRecords:     runtimestate.WritableDaemonRecords,
		StatusRecords:       DaemonStatusRecords,
		IsStarting:          runtimestate.IsDaemonStarting,
		ReadStartupState:    runtimestate.ReadStartupState,
		StartBackground:     StartServeBackground,
		StopTargetConfirmed: StopTargetConfirmed,
		StopProcess:         StopDaemonProcess,
		StopCaddy:           StopOrphanedCaddyChildWithWriter,
		ValidateConfig:      managedcaddy.ValidateServeConfig,
		CheckDataVersion:    db.CheckDataVersion,
		ProbeRecord:         probeDaemonRecord,
		rawSyncStatusLines:  RawSyncStatusLines,
		writableRuntime: func(ctx context.Context, dataDir, authToken string) *runtimestate.DaemonRuntime {
			return runtimestate.FindWritableDaemonRuntime(ctx, dataDir, authToken)
		},
		Now: time.Now,
	}
}

func NewDaemonCommand() *cobra.Command {
	deps := DefaultDaemonCommandDeps()
	clientDeps := deps
	clientDeps.LoadConfig = func() (config.Config, error) {
		cfg, err := config.LoadMinimalFor(config.ScopeLocal)
		if err == nil {
			err = cfg.ApplyDeploymentAuth()
		}
		return cfg, err
	}
	clientDeps.LoadReadOnlyConfig = func() (config.Config, error) {
		cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		if err == nil {
			err = cfg.ApplyDeploymentAuth()
		}
		return cfg, err
	}
	return newDaemonCommandWithClientDeps(deps, clientDeps)
}

func NewDaemonCommandWithDeps(deps DaemonCommandDeps) *cobra.Command {
	return newDaemonCommandWithClientDeps(deps, deps)
}

func newDaemonCommandWithClientDeps(deps, clientDeps DaemonCommandDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the background server",
		Long: "Manage the writable server for the current data directory.\n\n" +
			"The daemon is the same server as `agentsview serve`: it provides the\n" +
			"web UI, API, session sync, and file watchers in one process.\n" +
			"`daemon start` runs it in the background.\n" +
			"Stopping it also stops the web UI and sync. These commands also manage\n" +
			"a writable server started by `serve` or automatically by a CLI command.\n\n" +
			"Read-only `replica pg serve` and `replica clickhouse serve` processes are managed separately.",
		Example: "  agentsview daemon status\n" +
			"  agentsview daemon start",
		GroupID:      cli.GroupCore,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
	}
	cmd.AddCommand(
		&cobra.Command{
			Use: "start", Short: "Start the background server",
			Long: "Start the writable server in the background using saved configuration. " +
				"It stays running until stopped. " +
				"Keeps a running daemon in place unless an upgrade is needed. " +
				"This is also the explicit startup step when automatic startup is disabled.",
			Example:      "  agentsview daemon start",
			SilenceUsage: true, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				ctx, stop := signal.NotifyContext(
					cmd.Context(), os.Interrupt, syscall.SIGTERM,
				)
				defer stop()
				return runDaemonStart(ctx, cmd.OutOrStdout(), deps)
			},
		},
		&cobra.Command{
			Use: "status", Short: "Show background server status",
			Long: "Print the writable daemon's status and URL for this data directory. " +
				"No running daemon is a successful status query with human output, not a failing health check. " +
				"This command has no --json flag.",
			Example:      "  agentsview daemon status",
			SilenceUsage: true, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return RunDaemonStatus(cmd.Context(), cmd.OutOrStdout(), clientDeps)
			},
		},
		&cobra.Command{
			Use: "stop", Short: "Stop the background server",
			Long: "Stop only the writable daemon, including its web UI, source sync, and file watchers. " +
				"Read-only PostgreSQL and ClickHouse servers are left running.",
			Example:      "  agentsview daemon stop",
			SilenceUsage: true, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return RunDaemonStop(cmd.Context(), cmd.OutOrStdout(), clientDeps)
			},
		},
		&cobra.Command{
			Use: "restart", Short: "Restart the background server",
			Long: "Restart the writable background server using the saved configuration. " +
				"Use this after changing settings or when a running daemon needs replacement; read-only mirror servers are separate.",
			Example:      "  agentsview daemon restart",
			SilenceUsage: true, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				ctx, stop := signal.NotifyContext(
					cmd.Context(), os.Interrupt, syscall.SIGTERM,
				)
				defer stop()
				return runDaemonRestartAttached(ctx, cmd.OutOrStdout(), deps)
			},
		},
	)
	return cmd
}

func prepareDaemonMutation(deps DaemonCommandDeps) (string, error) {
	dataDir, err := deps.ResolveDataDir()
	if err != nil {
		return "", fmt.Errorf("resolving data dir: %w", err)
	}
	if err := deps.MkdirAll(dataDir, 0o700); err != nil {
		return "", fmt.Errorf("creating data dir: %w", err)
	}
	return dataDir, nil
}

func writableRuntimeFallbackForCommand(ctx context.Context, cfg config.Config, deps DaemonCommandDeps) *runtimestate.DaemonRuntime {
	if deps.writableRuntime == nil {
		return nil
	}
	rt := deps.writableRuntime(ctx, cfg.DataDir, cfg.AuthToken)
	if rt == nil || !rt.RuntimeFallback {
		return nil
	}
	return rt
}

func runDaemonStart(ctx context.Context, w io.Writer, deps DaemonCommandDeps) error {
	dataDir, err := prepareDaemonMutation(deps)
	if err != nil {
		return fmt.Errorf("daemon start: %w", err)
	}
	launchLock, ok, err := deps.AcquireLaunchLockWithError(dataDir)
	if err != nil {
		return fmt.Errorf("daemon start: acquiring launch lock: %w", err)
	}
	if !ok {
		observation := deps.WaitContendedLaunch(ctx, dataDir)
		if observation.Err != nil || observation.LockHeld || len(observation.UnconfirmedRecords) > 0 || len(observation.Records) != 1 {
			return ReportDaemonLaunchContention(w, dataDir, observation, deps.Now())
		}
		launchLock, ok, err = deps.AcquireLaunchLockWithError(dataDir)
		if err != nil {
			return fmt.Errorf("daemon start: reacquiring launch lock: %w", err)
		}
		if !ok {
			observation.LockHeld = true
			return ReportDaemonLaunchContention(w, dataDir, observation, deps.Now())
		}
	}
	defer func() { _ = launchLock.Unlock() }()

	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("daemon start: loading config: %w", err)
	}
	if err := validateLockedDataDir(dataDir, cfg.DataDir); err != nil {
		return fmt.Errorf("daemon start: %w", err)
	}
	incumbent := deps.writableRuntime(ctx, cfg.DataDir, cfg.AuthToken)
	if incumbent != nil && (incumbent.RuntimeFallback || !shouldReplaceDaemonRuntime(incumbent, buildinfo.Version)) {
		if !incumbent.RuntimeFallback {
			if err := validateUniqueWritableDaemonSet(ctx, cfg.DataDir, cfg.AuthToken); err != nil {
				return fmt.Errorf("daemon start: %w", err)
			}
		}
		if !incumbent.Persistent {
			if err := deps.PersistRuntime(ctx, cfg, incumbent); err != nil {
				return err
			}
		}
		writeDaemonStartResult(w, BackgroundLaunchResult{Runtime: incumbent}, false)
		cli.ShowDesktopBetaNotice(cfg.DataDir, cfg.DisablePromo, w, os.Stderr)
		return nil
	}
	if deps.IsStarting(ctx, cfg.DataDir) {
		return daemonPersistentStartupError("daemon start", cfg.DataDir, deps.ReadStartupState(cfg.DataDir), deps.Now())
	}

	progress := &runtimestate.DaemonLaunchProgressWriter{W: w}
	result, err := deps.StartBackground(ctx,
		cfg, []string{"serve"}, ServeReplacementOptions{},
		BackgroundLaunchPolicy{
			ConfigOnly: true, Persistent: true, Operation: "daemon start",
			Attached: true,
			OnLaunch: progress.Launch, OnProgress: progress.Progress,
		},
	)
	if err != nil {
		if result.Started &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return daemonWaitCanceledError("daemon start", result)
		}
		return backgroundResultError(err, result)
	}
	if result.Started && result.Runtime == nil {
		return daemonSlowStartupError("daemon start", result)
	}
	if !result.Started && result.Runtime == nil {
		if deps.IsStarting(ctx, cfg.DataDir) {
			return daemonPersistentStartupError("daemon start", cfg.DataDir, deps.ReadStartupState(cfg.DataDir), deps.Now())
		}
		return errors.New("daemon start: startup did not publish a writable runtime; inspect serve.log before retrying")
	}
	// The attached launch callback already printed the log path alongside
	// the child identity; keep the completion output to the result line.
	result.LogPath = ""
	writeDaemonStartResult(w, result, false)
	cli.ShowDesktopBetaNotice(cfg.DataDir, cfg.DisablePromo, w, os.Stderr)
	return nil
}

func ReportDaemonLaunchContention(
	w io.Writer, dataDir string, observation DaemonLaunchObservation, now time.Time,
) error {
	if observation.Err != nil {
		return fmt.Errorf("daemon start: inspecting concurrent launch: %w", observation.Err)
	}
	if observation.LockHeld {
		if observation.Starting {
			return daemonPersistentStartupError("daemon start", dataDir, observation.Snapshot, now)
		}
		return fmt.Errorf(
			"daemon start: launch is still in progress under %s; retry later and verify the owning process manually if it persists",
			backgroundLaunchLockPath(dataDir),
		)
	}
	if len(observation.UnconfirmedRecords) > 0 {
		return unconfirmedWritableDaemonError(
			"daemon start", observation.UnconfirmedRecords,
		)
	}
	if len(observation.Records) > 1 {
		return fmt.Errorf(
			"daemon start: multiple writable agentsview daemons are running (pids %s); run `agentsview daemon status`, then `agentsview daemon stop` before retrying",
			formatRecordPIDList(observation.Records),
		)
	}
	if len(observation.Records) > 0 {
		rt := runtimestate.DaemonRuntimeFromRecord(observation.Records[0])
		fmt.Fprintf(w, "agentsview already running at %s (pid %d)\n", URLFromDaemonRuntime(rt), rt.Record.PID)
		return nil
	}
	if observation.Starting {
		return daemonPersistentStartupError("daemon start", dataDir, observation.Snapshot, now)
	}
	return errors.New("daemon start: concurrent startup failed without publishing a writable runtime; inspect serve.log before retrying")
}

func waitForDaemonLaunchContention(ctx context.Context, dataDir string) DaemonLaunchObservation {
	return WaitForDaemonLaunchContentionWithDeps(ctx,
		dataDir, DefaultDaemonLaunchWaitDeps(),
	)
}

func WaitForDaemonLaunchContentionWithDeps(
	ctx context.Context, dataDir string, deps daemonLaunchWaitDeps,
) DaemonLaunchObservation {
	deadline := deps.now().Add(deps.timeout)
	for {
		lock, acquired, err := deps.acquireLaunchLock(dataDir)
		if deps.OnAttempt != nil {
			deps.OnAttempt()
		}
		if err != nil {
			return DaemonLaunchObservation{Err: err}
		}
		if acquired {
			cfg, configErr := deps.LoadReadOnlyConfig()
			if configErr != nil {
				_ = lock.Unlock()
				return DaemonLaunchObservation{
					Err: fmt.Errorf("loading read-only config: %w", configErr),
				}
			}
			if dataDirErr := validateLockedDataDir(dataDir, cfg.DataDir); dataDirErr != nil {
				_ = lock.Unlock()
				return DaemonLaunchObservation{Err: dataDirErr}
			}
			records, recordsErr := deps.WritableRecords(ctx, dataDir, cfg.AuthToken)
			if recordsErr != nil {
				_ = lock.Unlock()
				return DaemonLaunchObservation{Err: recordsErr}
			}
			confirmed, unconfirmed := partitionConfirmedDaemonRecords(
				records, cfg.AuthToken, deps.confirmed,
			)
			if len(unconfirmed) == 0 {
				for _, rec := range confirmed {
					if !deps.probe(rec, cfg.AuthToken) {
						_ = lock.Unlock()
						return DaemonLaunchObservation{Err: fmt.Errorf(
							"writable daemon pid %d is not responding to its health probe; run `agentsview daemon restart` to replace it",
							rec.PID,
						)}
					}
					if compatibilityErr := runtimestate.DaemonRuntimeCompatibilityError(
						runtimestate.DaemonRuntimeFromRecord(rec),
					); compatibilityErr != nil {
						_ = lock.Unlock()
						return DaemonLaunchObservation{Err: fmt.Errorf(
							"writable daemon pid %d is incompatible: %w; run `agentsview daemon restart` to replace it",
							rec.PID, compatibilityErr,
						)}
					}
				}
			}
			starting := deps.isStarting(ctx, dataDir)
			var snapshot *runtimestate.StartupState
			if starting {
				snapshot = deps.readStartupState(dataDir)
			}
			_ = lock.Unlock()
			return DaemonLaunchObservation{
				Starting:           starting,
				Snapshot:           snapshot,
				Records:            confirmed,
				UnconfirmedRecords: unconfirmed,
			}
		}
		if deps.now().After(deadline) {
			starting := deps.isStarting(ctx, dataDir)
			var snapshot *runtimestate.StartupState
			if starting {
				snapshot = deps.readStartupState(dataDir)
			}
			return DaemonLaunchObservation{
				LockHeld: true, Starting: starting, Snapshot: snapshot,
			}
		}
		deps.sleep(deps.tick)
	}
}

func unconfirmedWritableDaemonError(
	operation string, records []daemon.RuntimeRecord,
) error {
	details := make([]string, 0, len(records))
	for _, rec := range records {
		detail := fmt.Sprintf("pid %d", rec.PID)
		if rec.SourcePath != "" {
			detail += " (runtime record " + rec.SourcePath + ")"
		}
		details = append(details, detail)
	}
	return fmt.Errorf(
		"%s: cannot confirm existing writable daemon identity: %s; refusing to launch another writer; verify each process and terminate it manually before retrying",
		operation, strings.Join(details, ", "),
	)
}

func daemonPersistentStartupError(
	operation, dataDir string, st *runtimestate.StartupState, now time.Time,
) error {
	var details []string
	if st != nil {
		if st.PID > 0 {
			details = append(details, fmt.Sprintf("pid %d", st.PID))
		}
		if !st.StartedAt.IsZero() && !now.Before(st.StartedAt) {
			details = append(details, fmt.Sprintf("elapsed %s", now.Sub(st.StartedAt).Round(time.Second)))
		}
		if st.Phase != "" {
			details = append(details, "phase "+st.Phase)
		}
		if st.LogPath != "" {
			details = append(details, "log "+st.LogPath)
		}
	}
	detail := ""
	if len(details) > 0 {
		detail = " (" + strings.Join(details, ", ") + ")"
	}
	return fmt.Errorf(
		"%s: startup is still in progress%s; runtime publication may have failed; verify the process and terminate it manually before retrying (startup state: %s)",
		operation, detail, runtimestate.StartupStatePath(dataDir),
	)
}

// startupStateStopRecord turns a pre-runtime startup snapshot into the
// identity-bearing record used by daemon stop and restart. Older snapshots
// without an OS process create time remain deliberately un-stoppable: a PID
// alone is not enough evidence to signal a process safely.
func startupStateStopRecord(st *runtimestate.StartupState) (daemon.RuntimeRecord, bool) {
	if st == nil || st.PID <= 0 || st.CreateTime == "" {
		return daemon.RuntimeRecord{}, false
	}
	rec := daemon.RuntimeRecord{
		PID:       st.PID,
		Service:   runtimestate.DaemonService,
		Version:   st.Version,
		StartedAt: st.StartedAt,
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: st.CreateTime,
			runtimestate.RuntimePersistent: strconv.FormatBool(st.Persistent),
		},
	}
	if st.CaddyPID > 0 {
		rec.Metadata[runtimestate.RuntimeCaddyPID] = strconv.Itoa(st.CaddyPID)
	}
	if st.CaddyCreateTime != "" {
		rec.Metadata[runtimestate.RuntimeCaddyCreateTime] = st.CaddyCreateTime
	}
	return rec, true
}

func writeDaemonStartResult(w io.Writer, result BackgroundLaunchResult, restarted bool) {
	if result.Runtime != nil && !result.Started {
		fmt.Fprintf(w, "agentsview already running at %s (pid %d)\n", URLFromDaemonRuntime(result.Runtime), result.Runtime.Record.PID)
		return
	}
	verb := "running"
	if restarted {
		verb = "restarted"
	}
	if result.Runtime != nil {
		fmt.Fprintf(w, "agentsview %s at %s (pid %d)\n", verb, URLFromDaemonRuntime(result.Runtime), result.Runtime.Record.PID)
	} else {
		fmt.Fprintf(w, "agentsview %s in background (pid %d)\n", verb, result.ChildPID)
	}
	if result.LogPath != "" {
		fmt.Fprintf(w, "Logs: %s\n", result.LogPath)
	}
}

func backgroundResultError(err error, result BackgroundLaunchResult) error {
	if result.LogPath != "" && !result.errorIncludesLogPath {
		return fmt.Errorf("%w\nLogs: %s", err, result.LogPath)
	}
	return err
}

func daemonSlowStartupError(
	operation string, result BackgroundLaunchResult,
) error {
	details := []string{fmt.Sprintf("pid %d", result.ChildPID)}
	if result.LogPath != "" {
		details = append(details, "log "+result.LogPath)
	}
	return fmt.Errorf(
		"%s: startup is still in progress (%s); the child continues running; retry `agentsview daemon status`",
		operation, strings.Join(details, ", "),
	)
}

func validateLockedDataDir(locked, loaded string) error {
	if filepath.Clean(locked) == filepath.Clean(loaded) {
		return nil
	}
	return fmt.Errorf(
		"data dir changed after launch lock: locked %q, loaded %q",
		locked, loaded,
	)
}

func RunDaemonStatus(ctx context.Context, w io.Writer, deps DaemonCommandDeps) error {
	cfg, err := deps.LoadReadOnlyConfig()
	if err != nil {
		return fmt.Errorf("daemon status: loading config: %w", err)
	}
	records, err := deps.StatusRecords(ctx, cfg.DataDir, cfg.AuthToken)
	if err != nil {
		if rt := writableRuntimeFallbackForCommand(ctx, cfg, deps); rt != nil {
			for _, line := range serveStatusLines(rt) {
				fmt.Fprintln(w, line)
			}
			return nil
		}
		return fmt.Errorf("daemon status: inspecting runtime store: %w", err)
	}

	var writable []daemon.RuntimeRecord
	for _, rec := range records {
		if !runtimestate.DaemonRuntimeFromRecord(rec).ReadOnly {
			writable = append(writable, rec)
		}
	}
	if len(writable) > 1 {
		fmt.Fprintln(w, "warning: multiple writable agentsview daemons are running; the single-writer invariant is violated.")
		for _, rec := range writable {
			writeDaemonRecordStatus(ctx, w, cfg, rec, deps)
		}
		return nil
	}
	if len(writable) == 1 {
		writeDaemonRecordStatus(ctx, w, cfg, writable[0], deps)
		return nil
	}
	if deps.writableRuntime != nil {
		if rt := deps.writableRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil {
			for _, line := range serveStatusLines(rt) {
				fmt.Fprintln(w, line)
			}
			return nil
		}
	}
	if deps.IsStarting(ctx, cfg.DataDir) {
		fmt.Fprintln(w, "agentsview daemon is starting up.")
		for _, line := range serveStartingStatusLines(deps.ReadStartupState(cfg.DataDir), deps.Now()) {
			fmt.Fprintln(w, line)
		}
		return nil
	}
	fmt.Fprintln(w, "No agentsview daemon is running.")
	writeStoppedServeLog(w, cfg.DataDir)
	return nil
}

func writeDaemonRecordStatus(
	ctx context.Context, w io.Writer, cfg config.Config, rec daemon.RuntimeRecord, deps DaemonCommandDeps,
) {
	rt := runtimestate.DaemonRuntimeFromRecord(rec)
	compatErr := runtimestate.DaemonRuntimeCompatibilityError(rt)
	info, responding := deps.ProbeRecord(rec, cfg.AuthToken)
	if responding && info.Version != "" {
		rt.Record.Version = info.Version
	}
	if compatErr != nil {
		fmt.Fprintln(w, "agentsview found an incompatible running writable daemon.")
		for _, line := range serveStatusLines(rt) {
			fmt.Fprintln(w, line)
		}
		fmt.Fprintf(w, "  compatibility: %v\n", compatErr)
		if !responding {
			fmt.Fprintln(w, "  health: not responding to health checks")
		}
		if rec.SourcePath != "" {
			fmt.Fprintf(w, "  runtime: %s\n", rec.SourcePath)
		}
		return
	}
	if !responding {
		fmt.Fprintln(w, "agentsview daemon process is running but not responding to health checks.")
		for _, line := range serveStatusLines(rt) {
			fmt.Fprintln(w, line)
		}
		if rec.SourcePath != "" {
			fmt.Fprintf(w, "  runtime: %s\n", rec.SourcePath)
		}
		return
	}
	for _, line := range serveStatusLines(rt) {
		fmt.Fprintln(w, line)
	}
	if deps.rawSyncStatusLines != nil {
		for _, line := range deps.rawSyncStatusLines(ctx, URLFromDaemonRuntime(rt), cfg.AuthToken, cfg.RawSyncUploadEnabled()) {
			fmt.Fprintln(w, line)
		}
	}
}

func RunDaemonStop(ctx context.Context, w io.Writer, deps DaemonCommandDeps) error {
	dataDir, err := prepareDaemonMutation(deps)
	if err != nil {
		return fmt.Errorf("daemon stop: %w", err)
	}
	launchLock, ok, err := deps.AcquireLaunchLockWithError(dataDir)
	if err != nil {
		return fmt.Errorf("daemon stop: acquiring launch lock: %w", err)
	}
	if !ok {
		return fmt.Errorf("daemon stop: launch lock %s is busy; retry later", backgroundLaunchLockPath(dataDir))
	}
	defer func() { _ = launchLock.Unlock() }()

	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("daemon stop: loading config: %w", err)
	}
	if err := validateLockedDataDir(dataDir, cfg.DataDir); err != nil {
		return fmt.Errorf("daemon stop: %w", err)
	}
	starting := deps.IsStarting(ctx, cfg.DataDir)
	startupSnapshot := deps.ReadStartupState(cfg.DataDir)
	records, err := deps.WritableRecords(ctx, cfg.DataDir, cfg.AuthToken)
	if err != nil {
		fallback := writableRuntimeFallbackForCommand(ctx, cfg, deps)
		if fallback == nil {
			if startupRecord, ok := startupStateStopRecord(startupSnapshot); starting && ok {
				records = []daemon.RuntimeRecord{startupRecord}
			} else {
				return fmt.Errorf("daemon stop: inspecting runtime store: %w", err)
			}
		} else {
			records = []daemon.RuntimeRecord{fallback.Record}
		}
	} else {
		var fallback bool
		records, fallback = runtimestate.WritableDaemonRecordsWithFallback(records, func() *runtimestate.DaemonRuntime {
			return writableRuntimeFallbackForCommand(ctx, cfg, deps)
		})
		if !fallback && starting {
			if startupRecord, ok := startupStateStopRecord(startupSnapshot); ok && len(records) == 0 {
				records = []daemon.RuntimeRecord{startupRecord}
			} else {
				return daemonPersistentStartupError("daemon stop", cfg.DataDir, startupSnapshot, deps.Now())
			}
		}
	}
	if len(records) == 0 {
		fmt.Fprintln(w, "agentsview daemon is not running.")
		return nil
	}
	return stopWritableDaemonRecordsSafely(w, cfg, records, daemonStopOperations{
		confirmed: deps.StopTargetConfirmed,
		stop:      deps.StopProcess,
		cleanup:   deps.StopCaddy,
	})
}

func RunDaemonRestart(ctx context.Context, w io.Writer, deps DaemonCommandDeps) error {
	return runDaemonRestartWithPolicy(ctx, w, deps, BackgroundLaunchPolicy{})
}

func runDaemonRestartAttached(
	ctx context.Context, w io.Writer, deps DaemonCommandDeps,
) error {
	return runDaemonRestartWithPolicy(ctx, w, deps, BackgroundLaunchPolicy{Persistent: true, Attached: true})
}

func runDaemonRestartWithPolicy(
	ctx context.Context, w io.Writer, deps DaemonCommandDeps, policy BackgroundLaunchPolicy,
) error {
	dataDir, err := prepareDaemonMutation(deps)
	if err != nil {
		return fmt.Errorf("daemon restart: %w", err)
	}
	launchLock, ok, err := deps.AcquireLaunchLockWithError(dataDir)
	if err != nil {
		return fmt.Errorf("daemon restart: acquiring launch lock: %w", err)
	}
	if !ok {
		return fmt.Errorf("daemon restart: launch lock %s is busy; retry later", backgroundLaunchLockPath(dataDir))
	}
	defer func() { _ = launchLock.Unlock() }()

	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("daemon restart: loading config: %w", err)
	}
	if err := validateLockedDataDir(dataDir, cfg.DataDir); err != nil {
		return fmt.Errorf("daemon restart: %w", err)
	}
	starting := deps.IsStarting(ctx, cfg.DataDir)
	startupSnapshot := deps.ReadStartupState(cfg.DataDir)
	fallback := writableRuntimeFallbackForCommand(ctx, cfg, deps)
	var startupRecord *daemon.RuntimeRecord
	if fallback == nil && starting {
		rec, ok := startupStateStopRecord(startupSnapshot)
		if !ok {
			return daemonPersistentStartupError("daemon restart", cfg.DataDir, startupSnapshot, deps.Now())
		}
		startupRecord = &rec
	}
	if err := deps.ValidateConfig(cfg); err != nil {
		return fmt.Errorf("daemon restart: invalid config: %w", err)
	}
	if err := deps.CheckDataVersion(ctx, cfg.DBPath); err != nil {
		return fmt.Errorf("daemon restart: checking data version: %w", err)
	}
	records, err := deps.WritableRecords(ctx, cfg.DataDir, cfg.AuthToken)
	if err != nil {
		if fallback == nil && startupRecord == nil {
			return fmt.Errorf("daemon restart: inspecting runtime store: %w", err)
		}
	}
	if fallback != nil {
		records = []daemon.RuntimeRecord{fallback.Record}
	} else if startupRecord != nil {
		if len(records) > 0 {
			return daemonPersistentStartupError("daemon restart", cfg.DataDir, startupSnapshot, deps.Now())
		}
		records = []daemon.RuntimeRecord{*startupRecord}
	}
	for _, rec := range records {
		policy.Persistent = policy.Persistent || runtimestate.DaemonRuntimeFromRecord(rec).Persistent
	}
	wasRunning := len(records) > 0
	if wasRunning {
		if err := stopWritableDaemonRecordsSafely(w, cfg, records, daemonStopOperations{
			confirmed: deps.StopTargetConfirmed,
			stop:      deps.StopProcess,
			cleanup:   deps.StopCaddy,
		}); err != nil {
			return fmt.Errorf("daemon restart: %w", err)
		}
	}
	if wasRunning {
		if err := runtimestate.WaitForStoppedDaemonWriter(ctx, cfg); err != nil {
			return fmt.Errorf("daemon restart: %w", err)
		}
	}
	policy.ConfigOnly = true
	policy.Operation = "daemon restart"
	if policy.Attached {
		progress := &runtimestate.DaemonLaunchProgressWriter{W: w}
		policy.OnLaunch = progress.Launch
		policy.OnProgress = progress.Progress
	}
	result, err := deps.StartBackground(ctx,
		cfg, []string{"serve"}, ServeReplacementOptions{},
		policy,
	)
	if err != nil {
		if policy.Attached && result.Started &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return daemonWaitCanceledError("daemon restart", result)
		}
		return backgroundResultError(err, result)
	}
	if result.Started && result.Runtime == nil {
		return daemonSlowStartupError("daemon restart", result)
	}
	if !result.Started && result.Runtime == nil {
		if deps.IsStarting(ctx, cfg.DataDir) {
			return daemonPersistentStartupError("daemon restart", cfg.DataDir, deps.ReadStartupState(cfg.DataDir), deps.Now())
		}
		return errors.New("daemon restart: startup did not publish a writable runtime; inspect serve.log before retrying")
	}
	if policy.Attached {
		// The attached launch callback already printed the log path alongside
		// the child identity; keep the completion output to its existing result.
		result.LogPath = ""
	}
	if wasRunning {
		writeDaemonStartResult(w, result, true)
	} else {
		fmt.Fprintln(w, "agentsview started (was not running).")
		if result.Runtime != nil {
			fmt.Fprintf(w, "agentsview running at %s (pid %d)\n", URLFromDaemonRuntime(result.Runtime), result.Runtime.Record.PID)
		}
		if result.LogPath != "" {
			fmt.Fprintf(w, "Logs: %s\n", result.LogPath)
		}
	}
	return nil
}

func daemonWaitCanceledError(operation string, result BackgroundLaunchResult) error {
	details := []string{fmt.Sprintf("pid %d", result.ChildPID)}
	if result.LogPath != "" {
		details = append(details, "log "+result.LogPath)
	}
	return fmt.Errorf(
		"%s: wait canceled (%s); the child continues running; run `agentsview daemon status` to inspect it",
		operation, strings.Join(details, ", "),
	)
}

func DaemonStatusRecords(
	ctx context.Context, dataDir string, authToken string,
) ([]daemon.RuntimeRecord, error) {
	runtimestate.MigrateLegacyDaemonRuntimes(ctx, dataDir, authToken)
	store := runtimestate.RuntimeStore(dataDir)
	if _, err := store.CleanupDead(); err != nil {
		return nil, fmt.Errorf("clean dead daemon runtime records: %w", err)
	}
	records, err := store.List()
	if err != nil {
		return nil, fmt.Errorf("list daemon runtime records: %w", err)
	}
	alive := make([]daemon.RuntimeRecord, 0, len(records))
	for _, rec := range records {
		if rec.Service != "" && rec.Service != runtimestate.DaemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		state := runtimestate.RuntimeRecordIdentityState(rec)
		if state == runtimestate.ProcessCreateTimeMismatch {
			if rec.SourcePath != "" {
				if err := os.Remove(rec.SourcePath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("remove mismatched daemon runtime record %s: %w", rec.SourcePath, err)
				}
			}
			continue
		}
		stale, err := runtimestate.ReclaimStaleOwnerLockedRecord(store, rec, true)
		if err != nil {
			return nil, err
		}
		if stale {
			continue
		}
		alive = append(alive, rec)
	}
	return alive, nil
}

func persistDaemonRuntime(ctx context.Context, cfg config.Config, rt *runtimestate.DaemonRuntime) error {
	tr := TransportFromRuntime(rt)
	client, err := apiclient.NewHTTPClient(tr.URL, cfg.AuthToken, &http.Client{Timeout: 10 * time.Second})
	if err != nil {
		return err
	}
	resp, err := client.PostAPIV1DaemonPersistWithResponse(ctx)
	if resp != nil && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon start: persistence request failed (HTTP %d %s; daemon %s, CLI %s): %s; run agentsview daemon restart to reload saved configuration", resp.StatusCode, http.StatusText(resp.StatusCode), rt.Record.Version, buildinfo.Version, strings.TrimSpace(string(resp.Body)))
	}
	if err != nil {
		return fmt.Errorf("daemon start: confirming persistence: %w", err)
	}
	return nil
}
