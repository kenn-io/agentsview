package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

type serveReplacementAction int

const (
	serveReplacementNone serveReplacementAction = iota
	serveReplacementUseExisting
	serveReplacementAuto
	serveReplacementExplicit
	serveReplacementRefuse
)

type ServeReplacementOptions struct {
	Replace            bool
	TakeOverBackground bool
}

type serveReplacementDecision struct {
	Action           serveReplacementAction
	Runtime          *runtimestate.DaemonRuntime
	CompatibilityErr error
	Reason           string
}

var foregroundServeLaunchLocks sync.Map

func PrepareForegroundServeDaemon(ctx context.Context,
	cfg *config.Config, opts ServeReplacementOptions,
) (bool, func(), error) {
	noRelease := func() {}
	if cfg == nil {
		return false, noRelease, errors.New("nil config")
	}
	decision := decideServeDaemonReplacement(ctx, *cfg, opts)
	switch decision.Action {
	case serveReplacementNone:
		if release, ok := foregroundServeLaunchLocks.Load(backgroundLaunchLockPath(cfg.DataDir)); ok {
			return true, release.(func()), nil
		}
		if runtimestate.RunningAsBackgroundChild() {
			return true, noRelease, nil
		}
		// A normal foreground start marks the daemon as starting after this
		// function returns. Hold the launch lock first so background
		// replacement cannot stop an incumbent during that handoff.
		releaseLaunchLock, err := AcquireForegroundServeLaunchLock(*cfg)
		if err != nil {
			return false, noRelease, err
		}
		return true, releaseLaunchLock, nil
	case serveReplacementUseExisting:
		return false, noRelease, fmt.Errorf(
			"agentsview already running at %s (pid %d)",
			URLFromDaemonRuntime(decision.Runtime), decision.Runtime.Record.PID,
		)
	case serveReplacementAuto, serveReplacementExplicit:
		releaseReplacementLock, err := AcquireForegroundServeLaunchLock(*cfg)
		if err != nil {
			return false, noRelease, err
		}
		decision = decideServeDaemonReplacement(ctx, *cfg, opts)
		switch decision.Action {
		case serveReplacementNone:
			return true, releaseReplacementLock, nil
		case serveReplacementUseExisting:
			releaseReplacementLock()
			return false, noRelease, fmt.Errorf(
				"agentsview already running at %s (pid %d)",
				URLFromDaemonRuntime(decision.Runtime), decision.Runtime.Record.PID,
			)
		case serveReplacementRefuse:
			releaseReplacementLock()
			return false, noRelease, errors.New(strings.Join(serveDaemonConflictLines(decision), "\n"))
		case serveReplacementAuto, serveReplacementExplicit:
			if err := checkForegroundReplacementDataVersion(ctx, *cfg, decision); err != nil {
				releaseReplacementLock()
				return false, noRelease, err
			}
		}

		ownsStartLock, acquiredStartLock := runtimestate.TryMarkDaemonStarting(ctx, cfg.DataDir)
		if !ownsStartLock {
			releaseReplacementLock()
			return false, noRelease, errors.New("agentsview serve startup is already in progress; " +
				"wait for it to finish or run `agentsview daemon status`",
			)
		}
		fmt.Println("Replacing agentsview daemon")
		for _, line := range serveDaemonReplacementLines(decision) {
			fmt.Println(line)
		}
		if err := StopDaemonRuntimeForUpgrade(ctx, *cfg, decision.Runtime); err != nil {
			if acquiredStartLock {
				runtimestate.UnmarkDaemonStarting(cfg.DataDir)
			}
			releaseReplacementLock()
			return false, noRelease, err
		}
		return true, releaseReplacementLock, nil
	case serveReplacementRefuse:
		return false, noRelease, errors.New(strings.Join(
			serveDaemonConflictLines(decision), "\n",
		))
	default:
		return false, noRelease, fmt.Errorf("unknown serve replacement action %d",
			decision.Action)
	}
}

var errForegroundLaunchInProgress = errors.New(
	"agentsview serve --background is already in progress; " +
		"wait for it to finish or run `agentsview daemon status`",
)

func AcquireForegroundServeLaunchLock(cfg config.Config) (func(), error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating data dir: %w", err)
	}
	lock, ok := AcquireBackgroundLaunchLock(cfg.DataDir)
	if !ok {
		return nil, errForegroundLaunchInProgress
	}
	path := backgroundLaunchLockPath(cfg.DataDir)
	release := sync.OnceFunc(func() {
		foregroundServeLaunchLocks.Delete(path)
		_ = lock.Unlock()
	})
	foregroundServeLaunchLocks.Store(path, release)
	return release, nil
}

// WaitForegroundServeLaunchLock retries while a replacement that was just
// started still holds the launch lock, until it publishes its runtime record.
func WaitForegroundServeLaunchLock(ctx context.Context, cfg config.Config) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, backgroundServeReadyTimeout)
	defer cancel()
	for ctx.Err() == nil {
		release, err := AcquireForegroundServeLaunchLock(cfg)
		if !errors.Is(err, errForegroundLaunchInProgress) {
			return release, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
	return nil, ctx.Err()
}

func ownsForegroundServeLaunchLock(dataDir string) bool {
	_, ok := foregroundServeLaunchLocks.Load(
		backgroundLaunchLockPath(dataDir),
	)
	return ok
}

func checkForegroundReplacementDataVersion(ctx context.Context,
	cfg config.Config, decision serveReplacementDecision,
) error {
	if cfg.DBPath == "" {
		return nil
	}
	switch decision.Action {
	case serveReplacementAuto, serveReplacementExplicit:
	default:
		return nil
	}
	return db.CheckDataVersion(ctx, cfg.DBPath)
}

func decideServeDaemonReplacement(
	ctx context.Context, cfg config.Config, opts ServeReplacementOptions,
) serveReplacementDecision {
	if rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil &&
		!rt.ReadOnly {
		return decideCompatibleServeDaemonReplacement(rt, opts)
	}

	rt, compatErr := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
		cfg.DataDir, cfg.AuthToken,
	)
	if rt == nil {
		if opts.Replace {
			if rt := findConfirmedUnreachableWritableDaemonRuntime(ctx, cfg); rt != nil {
				return serveReplacementDecision{
					Action:  serveReplacementExplicit,
					Runtime: rt,
					Reason:  "replacement requested with --replace",
				}
			}
		}
		return serveReplacementDecision{Action: serveReplacementNone}
	}
	return decideIncompatibleServeDaemonReplacement(rt, compatErr, opts)
}

func findConfirmedUnreachableWritableDaemonRuntime(
	ctx context.Context, cfg config.Config,
) *runtimestate.DaemonRuntime {
	for _, rec := range runtimestate.LiveDaemonRecords(ctx, cfg.DataDir) {
		rt := runtimestate.DaemonRuntimeFromRecord(rec)
		if rt.ReadOnly {
			continue
		}
		if DaemonRecordPingConfirmed(rec, cfg.AuthToken) {
			continue
		}
		if !StopTargetConfirmed(rec, cfg.AuthToken) {
			continue
		}
		return rt
	}
	return nil
}

func decideCompatibleServeDaemonReplacement(
	rt *runtimestate.DaemonRuntime, opts ServeReplacementOptions,
) serveReplacementDecision {
	decision := serveReplacementDecision{Runtime: rt}
	if opts.Replace {
		decision.Action = serveReplacementExplicit
		decision.Reason = "replacement requested with --replace"
		return decision
	}
	if shouldReplaceDaemonRuntime(rt, buildinfo.Version) {
		decision.Action = serveReplacementAuto
		decision.Reason = serveDaemonVersionMismatchReason(rt)
		return decision
	}
	// A zero timeout keeps the daemon alive, but doesn't make it persistent.
	if opts.TakeOverBackground && rt.ReplaceableByForeground() && rt.Record.Version == buildinfo.Version {
		decision.Action = serveReplacementAuto
		decision.Reason = "background daemon; foreground server takes over"
		return decision
	}
	decision.Action = serveReplacementUseExisting
	decision.Reason = "compatible writable daemon is already running"
	return decision
}

func decideIncompatibleServeDaemonReplacement(
	rt *runtimestate.DaemonRuntime, compatErr error, opts ServeReplacementOptions,
) serveReplacementDecision {
	decision := serveReplacementDecision{
		Runtime:          rt,
		CompatibilityErr: compatErr,
	}
	if opts.Replace {
		decision.Action = serveReplacementExplicit
		decision.Reason = "replacement requested with --replace"
		return decision
	}
	if shouldReplaceIncompatibleDaemonRuntime(rt, buildinfo.Version) {
		decision.Action = serveReplacementAuto
		decision.Reason = serveDaemonVersionMismatchReason(rt)
		return decision
	}
	decision.Action = serveReplacementRefuse
	decision.Reason = serveDaemonRefusalReason(rt, compatErr)
	return decision
}

func serveDaemonVersionMismatchReason(rt *runtimestate.DaemonRuntime) string {
	daemonVersion := serveDaemonVersion(rt)
	if rt == nil || rt.Record.Version == "" {
		return fmt.Sprintf(
			"daemon version is unknown; restarting with current "+
				"binary version %s",
			serveCurrentVersion(),
		)
	}
	return fmt.Sprintf(
		"daemon version %s differs from current binary version %s",
		daemonVersion, serveCurrentVersion(),
	)
}

func serveDaemonRefusalReason(
	rt *runtimestate.DaemonRuntime, compatErr error,
) string {
	if rt != nil && (rt.API > runtimestate.DaemonAPIVersion ||
		rt.Data > db.CurrentDataVersion()) {
		return fmt.Sprintf(
			"daemon API/data version is ahead of this binary "+
				"(daemon API %d, data %d; current API %d, data %d)",
			rt.API, rt.Data, runtimestate.DaemonAPIVersion, db.CurrentDataVersion(),
		)
	}
	return fmt.Sprintf(
		"daemon version %s cannot serve current binary version %s: %v",
		serveDaemonVersion(rt), serveCurrentVersion(), compatErr,
	)
}

func serveDaemonConflictLines(decision serveReplacementDecision) []string {
	lines := serveDaemonDecisionLines(
		"agentsview found a running writable daemon that will not be replaced.",
		decision,
	)
	if decision.Runtime == nil {
		return lines
	}
	switch decision.Action {
	case serveReplacementRefuse:
		return append(lines,
			"Run `agentsview daemon restart` to restart it from config.toml, "+
				"`agentsview serve --replace` to replace it with these serve "+
				"flags, or `agentsview daemon stop` to stop it first.",
		)
	case serveReplacementUseExisting:
		return append(lines,
			"Using the existing daemon. Run `agentsview daemon stop` "+
				"to stop it first.",
		)
	default:
		return append(lines,
			"Run `agentsview daemon stop` to stop it first.",
		)
	}
}

func serveDaemonReplacementLines(decision serveReplacementDecision) []string {
	lines := serveDaemonDecisionLines(
		"agentsview will replace a running writable daemon.",
		decision,
	)
	if decision.Runtime == nil {
		return lines
	}
	return append(lines,
		"Run `agentsview daemon stop` to stop it manually instead.",
	)
}

func serveDaemonDecisionLines(
	header string, decision serveReplacementDecision,
) []string {
	rt := decision.Runtime
	if rt == nil {
		return []string{"No writable agentsview daemon is running."}
	}
	lines := []string{
		header,
		"  url:             " + URLFromDaemonRuntime(rt),
		fmt.Sprintf("  pid:             %d", rt.Record.PID),
		"  daemon version:  " + serveDaemonVersion(rt),
		"  binary version:  " + serveCurrentVersion(),
		fmt.Sprintf(
			"  API version:     daemon %d, current %d",
			rt.API, runtimestate.DaemonAPIVersion,
		),
		fmt.Sprintf(
			"  data version:    daemon %d, current %d",
			rt.Data, db.CurrentDataVersion(),
		),
	}
	if decision.CompatibilityErr != nil {
		lines = append(lines,
			fmt.Sprintf("  compatibility:   %v", decision.CompatibilityErr),
		)
	}
	if decision.Reason != "" {
		lines = append(lines, "  reason:          "+decision.Reason)
	}
	return lines
}

func serveDaemonVersion(rt *runtimestate.DaemonRuntime) string {
	if rt == nil || rt.Record.Version == "" {
		return "(unknown)"
	}
	return rt.Record.Version
}

func serveCurrentVersion() string {
	if buildinfo.Version == "" {
		return "(unknown)"
	}
	return buildinfo.Version
}
