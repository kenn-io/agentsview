// ABOUTME: `session usage <id>` subcommand — prints per-session
// ABOUTME: token statistics and a cost estimate (JSON or human).
package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/sync"
)

var (
	sessionUsageWaitTimeout  = startupWaitTimeout
	sessionUsagePollInterval = time.Second
)

var sessionUsageHTTPClient = &http.Client{Timeout: 30 * time.Second}

func newSessionUsageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "usage <id>",
		Short: "Show token usage and cost estimate for a session",
		Long: "Show token usage and cost estimate for a session.\n\n" +
			"Totals include archived subagent usage. Source refresh can find " +
			"Claude subagent transcripts beside the named session. " +
			"--own-only reports the named transcript's usage.\n\n" +
			"Missing daemon IDs return a retry error while startup ingestion or an archive rebuild is pending; " +
			"otherwise they return exit 2. --wait retries missing IDs for 30 seconds after daemon discovery, extending the deadline while a scoped upgrade makes progress; at the deadline, a confirmed absence with clear status returns exit 2, and an incomplete check returns a retry error. Known sessions can refresh during catch-up. Direct and --pg reads do not wait. " +
			"HTTP --own-only reads archived usage and can start deferred ingestion with --wait. --no-sync answers from the archive without waiting for source sync. " +
			"If refresh is refused or fails, the command shows archived usage with a warning; " +
			"JSON sets refresh_incomplete. Direct mode keeps its targeted source lookup.\n\n" +
			"Exit 0 means token data, cost, or plan figures are present. " +
			"A report without any of those figures is printed before a silent exit 3.",
		Example: "  agentsview session usage <id> --json\n" +
			"  agentsview session usage <id> --own-only --no-sync --json",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionUsage(cmd, args[0], outputFormat(cmd))
		},
	}
	cmd.Flags().Bool("wait", false, "Wait for ingestion and refresh; progress extends the 30-second deadline")
	cmd.Flags().Bool("no-sync", false,
		"Use archived usage without synchronizing source transcripts")
	cmd.Flags().Bool("own-only", false,
		"Report only this session's own usage, excluding subagents")
	return cmd
}

// runSessionUsage computes usage for one session and renders it,
// returning the shared usage exit code (0 = token data or cost,
// 2 = not found, 3 = neither) through the CLI error boundary.
func runSessionUsage(cmd *cobra.Command, sessionID, format string) error {
	out, code, err := sessionUsageDataForCommand(cmd, sessionID)
	if err != nil {
		return withExitCode(err, tokenUseExitErr)
	}
	if out != nil {
		if format == "json" {
			enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
			if encErr := json.MarshalEncode(enc, out); encErr != nil {
				return withExitCode(encErr, tokenUseExitErr)
			}
		} else if rerr := renderSessionUsageHuman(
			cmd.OutOrStdout(), out,
		); rerr != nil {
			return withExitCode(rerr, tokenUseExitErr)
		}
	}
	return sessionUsageExitError(sessionID, code)
}

func sessionUsageExitError(sessionID string, code int) error {
	switch code {
	case tokenUseExitOK:
		return nil
	case tokenUseExitNotFound:
		return withCLIHint(withExitCode(
			fmt.Errorf("%w: %s", errSessionNotFound, sessionID), code,
		), "Run `agentsview session list --json` to find a session ID, then retry `agentsview session usage <id>`.")
	default:
		// A successfully rendered report carries no error diagnostic, even when
		// it contains no token, cost, or plan figures.
		return withSilentExitCode(errors.New("session has no usage data"), code)
	}
}

func sessionUsageDataForCommand(
	cmd *cobra.Command, sessionID string,
) (*sessionUsageOutput, int, error) {
	read, cleanup, err := resolveSessionUsageReader(cmd)
	if err != nil {
		return nil, tokenUseExitErr, err
	}
	defer closeArchiveQueryBackend(cleanup)
	return read(sessionID)
}

// resolveSessionUsageReader selects and opens one backend for all requested IDs.
func resolveSessionUsageReader(cmd *cobra.Command) (
	func(string) (*sessionUsageOutput, int, error), func(), error,
) {
	noSync, _ := cmd.Flags().GetBool("no-sync")
	backend, err := resolveSessionUsageBackend(cmd, noSync)
	if err != nil {
		return nil, nil, err
	}
	return backend.read, backend.cleanup, nil
}

type sessionUsageBackend struct {
	read    func(string) (*sessionUsageOutput, int, error)
	service service.SessionService
	cleanup func()
}

// resolveSessionUsageBackend shares transport selection with archive diagnostics.
func resolveSessionUsageBackend(cmd *cobra.Command, noSync bool) (*sessionUsageBackend, error) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
		cmd.SetContext(ctx)
	}
	if err := applySavedRemote(cmd); err != nil {
		return nil, err
	}
	ctx = cmd.Context()

	ownOnly, _ := cmd.Flags().GetBool("own-only")
	wait, _ := cmd.Flags().GetBool("wait")
	query := sessionUsageQuery{
		OwnOnly: ownOnly, NoSync: noSync, Wait: wait,
	}
	if savedRemoteSelected(cmd) {
		query.NoSync = true
		fmt.Fprintln(cmd.ErrOrStderr(), "usage read from the remote archive; not synced, results may lag")
	}

	remote, _ := cmd.Flags().GetString("server")
	if remote != "" {
		if pgReadRequested(cmd) {
			return nil, errors.New("--server and --pg are mutually exclusive")
		}
		token, err := explicitServerToken(cmd)
		if err != nil {
			return nil, err
		}
		if query.Wait {
			capabilities, err := servicehttp.ProbeHTTPServerCapabilities(ctx, remote, token)
			if err != nil {
				return nil, err
			}
			if capabilities.APIVersion > server.APIVersion {
				return nil, fmt.Errorf("server API version %d is newer than this client supports; upgrade the client", capabilities.APIVersion)
			}
			minimum := server.UsageWaitAPIVersion
			if query.OwnOnly || query.NoSync {
				minimum = server.SyncPendingAPIVersion
			}
			if capabilities.APIVersion < minimum {
				return nil, fmt.Errorf("server API version %d does not support --wait; upgrade or restart the server", capabilities.APIVersion)
			}
			query.APIVersion = capabilities.APIVersion
		}
		if !query.OwnOnly && !query.Wait {
			version, err := requireRemoteSubagentUsageSupport(
				ctx, remote, token, !query.NoSync,
			)
			if err != nil {
				return nil, err
			}
			query.APIVersion = version
		}
		return &sessionUsageBackend{
			service: servicehttp.NewHTTPBackend(remote, token, false, ""),
			read: func(id string) (*sessionUsageOutput, int, error) {
				query.SessionID = id
				return httpSessionUsageData(ctx, remote, token, query)
			},
		}, nil
	}
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	if pgReadRequested(cmd) {
		pgCfg, _, err := resolvePGReadConfig(cmd, cfg)
		if err != nil {
			return nil, err
		}
		store, cleanup, err := openPGReadStore(ctx, cfg, pgCfg)
		if err != nil {
			closeArchiveQueryBackend(cleanup)
			return nil, fmt.Errorf("opening pg store: %w", err)
		}
		return &sessionUsageBackend{
			service: service.NewReadOnlyBackend(store), cleanup: cleanup,
			read: func(id string) (*sessionUsageOutput, int, error) {
				query.SessionID = id
				return storeSessionUsageData(ctx, "pg", cfg, store, query)
			},
		}, nil
	}
	backend, cleanup, err := resolveArchiveQueryBackendWithConfig(
		ctx,
		cfg,
		archiveQueryPolicy{
			NoSync:               noSync,
			AutoStart:            true,
			SkipInitialSync:      true,
			ReadOnlyDaemon:       archiveQueryUseReadOnlyDaemon,
			DirectReadOnlyAction: "refresh session usage directly",
		},
	)
	if err != nil {
		return nil, err
	}
	var svc service.SessionService
	switch b := backend.(type) {
	case daemonArchiveQueryBackend:
		if query.Wait && b.tr.Runtime != nil {
			query.APIVersion = b.tr.Runtime.API
		}
		svc = servicehttp.NewHTTPBackend(b.tr.URL, b.authToken, b.tr.ReadOnly, b.tr.BrowserURL)
	case localArchiveQueryBackend:
		svc = service.NewReadOnlyBackend(b.database)
	}
	return &sessionUsageBackend{
		service: svc, cleanup: cleanup,
		read: func(id string) (*sessionUsageOutput, int, error) {
			query.SessionID = id
			return backend.SessionUsage(ctx, query)
		},
	}, nil
}

func requireRemoteSubagentUsageSupport(
	ctx context.Context, baseURL, token string, refresh bool,
) (int, error) {
	capabilities, err := servicehttp.ProbeHTTPServerCapabilities(
		ctx, baseURL, token,
	)
	if err != nil {
		return 0, err
	}
	if capabilities.APIVersion < server.SubagentUsageAPIVersion {
		return 0, fmt.Errorf(
			"server API version %d does not support combined subagent usage; "+
				"upgrade or restart the server, or pass --own-only",
			capabilities.APIVersion,
		)
	}
	if refresh && capabilities.APIVersion < server.UsageRefreshAPIVersion {
		return 0, fmt.Errorf(
			"server API version %d does not support usage refresh without waiting for ingestion; "+
				"upgrade or restart the server, or pass --no-sync",
			capabilities.APIVersion,
		)
	}
	return capabilities.APIVersion, nil
}

func readOnlySessionUsageDaemonError(url string) error {
	return fmt.Errorf(
		"daemon at %s is read-only; use --pg to query "+
			"a read-only mirror, or stop it to refresh local "+
			"session usage",
		url,
	)
}

func httpSessionUsageData(
	ctx context.Context,
	baseURL string,
	token string,
	query sessionUsageQuery,
) (*sessionUsageOutput, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := query.SessionID
	backend := servicehttp.NewHTTPBackend(baseURL, token, false, "")
	if query.APIVersion != 0 {
		backend = servicehttp.NewHTTPBackendForServer(baseURL, token, servicehttp.HTTPServerCapabilities{APIVersion: query.APIVersion})
	}
	waitCtx := ctx
	extend := func() {}
	if query.Wait {
		var cancel context.CancelCauseFunc
		waitCtx, cancel = context.WithCancelCause(ctx)
		timer := time.AfterFunc(sessionUsageWaitTimeout, func() { cancel(context.DeadlineExceeded) })
		extend = func() { timer.Reset(sessionUsageWaitTimeout) }
		defer func() { timer.Stop(); cancel(nil) }()
	}
	resolvedID, err := resolveServiceSessionID(waitCtx, backend, sessionID)
	missing := errors.Is(err, errSessionNotFound)
	if err != nil && !missing && (!query.Wait || errors.Is(err, errAmbiguousSessionID)) && waitCtx.Err() == nil {
		return nil, tokenUseExitErr, err
	}
	refresh := !query.OwnOnly && !query.NoSync
	if missing && !query.Wait && !refresh {
		return nil, tokenUseExitNotFound, nil
	}
	var waitErr error
	if query.Wait || missing {
		resolvedID, waitErr = waitSessionUsageReady(waitCtx, baseURL, token, backend, sessionID, resolvedID, query.Wait, !query.NoSync, refresh, extend)
		if ctx.Err() != nil {
			return nil, tokenUseExitErr, ctx.Err()
		}
		if errors.Is(waitErr, errSessionNotFound) {
			return nil, tokenUseExitNotFound, nil
		}
		if errors.Is(waitErr, errAmbiguousSessionID) {
			return nil, tokenUseExitErr, waitErr
		}
		if !query.Wait && waitErr != nil {
			return nil, tokenUseExitErr, waitErr
		}
		if waitErr != nil && resolvedID == "" {
			return nil, tokenUseExitErr, fmt.Errorf("waiting for session usage: %w; wait for syncing or rebuilding to finish, then retry", waitErr)
		}
	}
	refreshIncomplete := false
	if refresh {
		syncErr := waitErr
		if syncErr == nil {
			syncErr = refreshSessionUsage(waitCtx, backend, resolvedID, query.Wait)
		}
		if ctx.Err() != nil {
			return nil, tokenUseExitErr, ctx.Err()
		}
		if syncErr != nil && !errors.Is(syncErr, db.ErrReadOnly) {
			refreshIncomplete = true
			fmt.Fprintf(os.Stderr, "warning: couldn't refresh usage; saved totals may be out of date: %v\n", syncErr)
		}
	}
	if waitErr != nil && !refresh {
		fmt.Fprintf(os.Stderr, "warning: waiting for ingestion did not finish; saved totals may be out of date: %v\n", waitErr)
	}
	// The shared HTTP backend requests the full breakdown and the same
	// subagent scope as the direct store paths, so --server and local
	// agree field for field. The request keeps the CLI's usage timeout.
	usageCtx := ctx
	if timeout := sessionUsageHTTPClient.Timeout; timeout > 0 {
		var cancel context.CancelFunc
		usageCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	usage, err := backend.SessionUsage(usageCtx, service.SessionUsageRequest{
		ID: resolvedID, OwnOnly: query.OwnOnly,
	})
	if err != nil {
		return nil, tokenUseExitErr, fmt.Errorf("usage: %w", err)
	}
	if usage == nil {
		return nil, tokenUseExitNotFound, nil
	}
	out := &sessionUsageOutput{
		SessionUsageReport: *usage,
		ServerRunning:      true, RefreshIncomplete: refreshIncomplete, WaitIncomplete: waitErr != nil && !refresh,
	}
	return out, usageExitCode(out), nil
}

func sessionUsageRetryError(wait bool, err error) error {
	if !wait || errors.Is(err, errAmbiguousSessionID) {
		return backoff.Permanent(err)
	}
	return err
}

func waitSessionUsageReady(ctx context.Context, baseURL, token string, backend service.SessionService, sessionID, resolvedID string, wait, allowSync, refresh bool, extend func()) (string, error) {
	started := false
	observedStartup := false
	recheckBareID := resolvedID != "" && resolvedID != sessionID && uuid.Validate(sessionID) == nil
	var lastProgress time.Time
	var startErr error
	startupCtx, cancelStartup := context.WithCancel(ctx)
	result := make(chan error, 1)
	defer func() {
		cancelStartup()
		if started && result != nil {
			<-result
		}
	}()
	collectStart := func() {
		select {
		case err := <-result:
			result = nil
			if err != nil {
				startErr = fmt.Errorf("starting ingestion: %w", err)
			}
		default:
		}
	}
	id, err := backoff.Retry(ctx, func() (string, error) {
		collectStart()
		startup, stale, upgradePending, pending, progress, statusErr := httpSessionSyncStatus(ctx, baseURL, token)
		if statusErr != nil {
			return resolvedID, sessionUsageRetryError(wait, fmt.Errorf("checking sync status: %w", statusErr))
		}
		observedStartup = observedStartup || startup
		if wait && upgradePending && progress != nil && progress.UpdatedAt != nil && (progress.Stalled == nil || !*progress.Stalled) {
			if !lastProgress.IsZero() && progress.UpdatedAt.After(lastProgress) {
				extend()
			}
			lastProgress = *progress.UpdatedAt
		} else {
			lastProgress = time.Time{}
		}
		if !wait && (startup || stale || upgradePending || pending) {
			return resolvedID, backoff.Permanent(errors.New("session usage is not ready; wait for syncing, parser upgrades, or rebuilding to finish, then retry"))
		}
		if !startup && !stale && !upgradePending && resolvedID == "" {
			found, lookupErr := resolveServiceSessionID(ctx, backend, sessionID)
			if lookupErr == nil {
				resolvedID = found
			} else if !errors.Is(lookupErr, errSessionNotFound) {
				return resolvedID, sessionUsageRetryError(wait, lookupErr)
			} else if !pending {
				if !wait {
					return resolvedID, backoff.Permanent(errSessionNotFound)
				}
				return resolvedID, errSessionNotFound
			}
		}
		if resolvedID != "" && !startup && !stale && !upgradePending && (!pending || refresh) {
			if observedStartup && recheckBareID {
				found, lookupErr := resolveServiceSessionID(ctx, backend, sessionID)
				if lookupErr != nil {
					return resolvedID, sessionUsageRetryError(wait, lookupErr)
				}
				resolvedID = found
			}
			return resolvedID, nil
		}
		if startup && !stale && allowSync && !started {
			started = true
			// Startup may become ready before the sync finishes draining sources.
			go func() {
				_, err := postDaemonPush[sync.SyncStats, sync.Progress](startupCtx, transport{URL: baseURL}, token, startupSyncOperation, apiclient.DaemonPushRequest{}, nil)
				result <- err
			}()
		}
		return resolvedID, errors.New("session usage is not ready")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(sessionUsagePollInterval)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err == nil {
		return id, nil
	}
	collectStart()
	err = backoff.AsRetryError(err).LastErr
	if errors.Is(err, errSessionNotFound) {
		return id, err
	}
	if ctx.Err() != nil {
		err = errors.Join(context.Cause(ctx), err)
	}
	return id, errors.Join(err, startErr)
}

func refreshSessionUsage(ctx context.Context, backend service.SessionService, id string, wait bool) error {
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		_, err := backend.Sync(ctx, service.SyncInput{ID: id, Subagents: true, UsageRefresh: true})
		if err == nil {
			return struct{}{}, nil
		}
		if !wait || !errors.Is(err, sync.ErrSessionRefreshNotStarted) {
			return struct{}{}, backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(sessionUsagePollInterval)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err == nil {
		return nil
	}
	return backoff.AsRetryError(err).LastErr
}

func httpSessionSyncStatus(
	ctx context.Context, baseURL, token string,
) (startupPending, archiveStale, upgradePending, syncPending bool, progress *apiclient.SyncProgress, err error) {
	api, err := apiclient.NewHTTPClient(baseURL, token, sessionUsageHTTPClient)
	if err != nil {
		return false, false, false, false, nil, err
	}
	response, err := api.GetAPIV1SyncStatusWithResponse(ctx)
	if err != nil {
		return false, false, false, false, nil, err
	}
	if response == nil {
		return false, false, false, false, nil, io.ErrUnexpectedEOF
	}
	if response.JSON200 == nil {
		return false, false, false, false, nil, fmt.Errorf(
			"sync status: HTTP %d: %s", response.StatusCode, response.Body,
		)
	}
	return response.JSON200.StartupPending, response.JSON200.ArchiveStale,
		response.JSON200.UpgradePending, response.JSON200.SyncPending, response.JSON200.Progress, nil
}

func storeSessionUsageData(
	ctx context.Context,
	storeName string,
	cfg config.Config,
	store db.Store,
	query sessionUsageQuery,
) (*sessionUsageOutput, int, error) {
	if len(cfg.CustomModelPricing) > 0 {
		if priced, ok := store.(customPricingStore); ok {
			priced.SetCustomPricing(cfg.CustomModelPricing)
		}
	}

	sessionID := query.SessionID
	resolvedID, err := resolveStoreSessionID(ctx, store, sessionID)
	if err != nil {
		if !errors.Is(err, errSessionNotFound) {
			return nil, tokenUseExitErr,
				fmt.Errorf("resolving %s session id: %w", storeName, err)
		}
		return nil, tokenUseExitNotFound, nil
	}

	u, err := service.LoadSessionUsage(ctx, store, service.SessionUsageRequest{
		ID: resolvedID, OwnOnly: query.OwnOnly,
	})
	if err != nil {
		return nil, tokenUseExitErr,
			fmt.Errorf("querying %s session usage: %w", storeName, err)
	}
	if u == nil {
		return nil, tokenUseExitNotFound, nil
	}
	out := &sessionUsageOutput{SessionUsageReport: *u}
	return out, usageExitCode(out), nil
}

func resolveStoreSessionID(
	ctx context.Context, store db.Store, sessionID string,
) (string, error) {
	matches, err := findAmbiguousStoreSessionID(ctx, store, sessionID)
	if err != nil && !errors.Is(err, db.ErrSessionTrashed) {
		return "", err
	}
	if len(matches) > 0 {
		if slices.Contains(matches, sessionID) {
			return sessionID, nil
		}
		if len(matches) > 1 {
			fmt.Fprintf(os.Stderr,
				"warning: ambiguous session id %q matches "+
					"multiple sessions, using most recent (%s)\n",
				sessionID, matches[0],
			)
		}
		return matches[0], nil
	}
	return resolveServiceSessionID(
		ctx, service.NewReadOnlyBackend(store), sessionID,
	)
}

func findAmbiguousStoreSessionID(ctx context.Context, store db.Store, sessionID string) ([]string, error) {
	matches, err := store.FindSessionIDsByRawSuffix(ctx, sessionID, db.MaxSessionLimit)
	if err == nil {
		if ids := ambiguousProviderIDs(sessionID, matches); len(ids) > 1 {
			return nil, ambiguousSessionIDError(sessionID, ids)
		}
	}
	return matches, err
}

// renderSessionUsageHuman writes a compact key/value summary. The
// cost line shows "~$X.XX (models)" when a complete estimate exists,
// otherwise "n/a" (noting any unpriced models). The tilde marks the
// figure as a model-pricing estimate. A "Subagents" line appears only
// when the figures cover subagent transcripts, so the reader can tell
// why the total exceeds what the session's own file records.
func renderSessionUsageHuman(w io.Writer, out *sessionUsageOutput) error {
	return renderSessionUsageHumanAt(w, out, time.Local) //nolint:forbidigo // Display timestamps in the system's local timezone.
}

func renderSessionUsageHumanAt(w io.Writer, out *sessionUsageOutput, loc *time.Location) error {
	label := func(name string) string {
		return fmt.Sprintf("%-14s", name+":")
	}
	fmt.Fprintf(w, "%s %s\n", label("Session"),
		sanitizeTerminal(out.SessionID))
	fmt.Fprintf(w, "%s %s\n", label("Agent"),
		sanitizeTerminal(out.Agent))
	// A Codex cloud session that live capture never saw has only plan
	// usage; zeros would read as a session that used nothing. Plan figures
	// are shares of the plan's limits, never output or context tokens.
	planOnly := out.Agent == string(parser.AgentCodexCloud) && !out.HasTokenData && !out.HasCost
	if planOnly {
		fmt.Fprintf(w, "%s n/a\n", label("Output"))
		fmt.Fprintf(w, "%s n/a\n", label("Peak ctx"))
	} else {
		fmt.Fprintf(w, "%s %d\n", label("Output"), out.TotalOutputTokens)
		fmt.Fprintf(w, "%s %d\n", label("Peak ctx"), out.PeakContextTokens)
	}
	if out.SubagentCount > 0 {
		fmt.Fprintf(w, "%s %d (included)\n", label("Subagents"),
			out.SubagentCount)
	}
	switch {
	case planOnly && hasPlanFigures(out.Plan):
		fmt.Fprintf(w, "%s billed as plan usage\n", label("Cost"))
	case planOnly:
		fmt.Fprintf(w, "%s n/a\n", label("Cost"))
	case out.HasCost:
		models := strings.Join(out.Models, ", ")
		prefix := "~"
		if out.CostSource == export.CostSourceReported {
			prefix = ""
		}
		suffix := ""
		if models != "" {
			suffix = " (" + sanitizeTerminal(models) + ")"
		}
		fmt.Fprintf(w, "%s %s%s%s\n", label("Cost"), prefix,
			money.FormatUSD(out.Cost, money.DisplayCents), suffix)
	case len(out.UnpricedModels) > 0:
		fmt.Fprintf(w, "%s n/a (unpriced: %s)\n", label("Cost"),
			sanitizeTerminal(strings.Join(out.UnpricedModels, ", ")))
	default:
		fmt.Fprintf(w, "%s n/a\n", label("Cost"))
	}
	if line := recordedCostLine(out.RecordedCost); line != "" {
		fmt.Fprintf(w, "%s %s\n", label("Agent cost"), line)
	}
	if line := sessionTotalLine(out.SessionTotal); line != "" {
		fmt.Fprintf(w, "%s %s\n", label("Agent total"), sanitizeTerminal(line))
	}
	if out.AICredits > 0 {
		fmt.Fprintf(w, "%s %.0f\n", label("AI Credits"), out.AICredits)
	}
	if out.RefreshIncomplete {
		fmt.Fprintln(w, "Usage refresh is incomplete. Saved totals may be out of date.")
	}
	if line := planUsageLine(out.Agent, out.Plan, loc); line != "" {
		fmt.Fprintf(w, "%s %s\n", label("Plan usage"), sanitizeTerminal(line))
	}
	if line := captureCoverageLine(out.Coverage, out.Plan, loc); line != "" {
		fmt.Fprintf(w, "%s %s\n", label("Captured"), sanitizeTerminal(line))
	}
	return nil
}

// recordedCostLine compares the cost the agent recorded with AgentsView's
// cost for the same rows, "" when no row carries a recorded cost.
func recordedCostLine(rc *db.SessionRecordedCost) string {
	if rc == nil {
		return ""
	}
	line := fmt.Sprintf("the agent recorded %s; AgentsView charged %s for the same usage",
		money.FormatUSD(rc.Recorded, money.DisplayCents),
		money.FormatUSD(rc.Computed, money.DisplayCents))
	var notes []string
	if rc.FallbackRows > 0 {
		notes = append(notes, fmt.Sprintf("%d priced from the agent's figure because no catalog rate exists", rc.FallbackRows))
	}
	if rc.UnpricedRows > 0 {
		notes = append(notes, fmt.Sprintf("%d with no price from either", rc.UnpricedRows))
	}
	if len(notes) > 0 {
		line += " (" + strings.Join(notes, "; ") + ")"
	}
	return line
}

// sessionTotalLine describes the total the agent recorded for the whole
// session, "" when it recorded none. The scope note says which AgentsView
// figure it compares with: one that includes subagents, or the session's
// own usage.
func sessionTotalLine(total *db.SessionUsageTotal) string {
	if total == nil || total.Cost == nil {
		return ""
	}
	line := money.FormatUSD(*total.Cost, money.DisplayCents) + " for the session"
	switch total.SubagentScope {
	case parser.SubagentScopeIncluded:
		line += ", including subagents"
	case parser.SubagentScopeExcluded:
		line += ", excluding subagents"
	}
	if total.Incomplete {
		line += "; the agent could not price every model"
	}
	return line
}

// planUsageLine describes a session's plan usage in one line, "" for a
// session that is not a codex-cloud chat and has no plan usage.
func planUsageLine(agent string, plan *db.PlanUsageView, loc *time.Location) string {
	// A codex-cloud chat with nothing recorded yet has an empty row, so it
	// counts as plan usage; it reads the same as having no row.
	if plan == nil || (!hasPlanFigures(plan) && plan.OutcomeKind == "" &&
		plan.OutcomeAt == "" && plan.DataAsOf == "" && !plan.Final) {
		if agent == string(parser.AgentCodexCloud) {
			return "not checked yet; a sync checks it when Codex cloud import is on"
		}
		return ""
	}
	if plan.OutcomeKind == "counted_under" {
		return "counted under session " + plan.CountedUnder
	}
	if !hasPlanFigures(plan) {
		if msg := planOutcomeMessage(plan); msg != "" {
			return msg
		}
		if plan.Final {
			return "not reported by OpenAI"
		}
		return "not reported yet" + asOfLocal(cmp.Or(plan.OutcomeAt, plan.DataAsOf), loc)
	}
	var parts []string
	if plan.WeeklyPercent != nil {
		parts = append(parts, planFigure(*plan.WeeklyPercent)+"% of weekly limit")
	}
	if plan.FiveHourPercent != nil {
		parts = append(parts, planFigure(*plan.FiveHourPercent)+"% of 5-hour limit")
	}
	if plan.Credits != nil {
		parts = append(parts, planCredits(*plan.Credits)+" credits")
	}
	line := strings.Join(parts, ", ") + asOfLocal(plan.DataAsOf, loc)
	if plan.DataStatus == "partial" {
		if plan.Final {
			line = "partial: " + line
		} else {
			line = "still updating: " + line
		}
	}
	// The stored outcome is newer than the figures, so the figures may
	// be stale; say what the later check found.
	if plan.OutcomeKind != "" {
		line += "; later, " + laterPlanCheck(plan.OutcomeKind)
		if at := localTime(plan.OutcomeAt, loc); at != "" {
			line += " (" + at + ")"
		}
		line += ", so these figures may be out of date"
	}
	return line
}

// laterPlanCheck says what a plan usage check after the stored figures
// found.
func laterPlanCheck(kind string) string {
	switch kind {
	case "could_not_check":
		return "AgentsView could not check plan usage"
	case "account_unavailable":
		return "usage became unavailable for this account"
	case "too_many_descendants":
		return "the chat had too many sub-agent chats for OpenAI's usage report"
	case "settled_no_row":
		return "OpenAI stopped reporting this chat"
	default:
		return "OpenAI's usage report left this chat out"
	}
}

// planOutcomeMessage describes a plan usage outcome that ends a root's
// checks without a row, or "" for the other outcomes.
func planOutcomeMessage(plan *db.PlanUsageView) string {
	switch plan.OutcomeKind {
	case "account_unavailable":
		return "usage isn't available for this account"
	case "too_many_descendants":
		return "too many sub-agent chats for OpenAI's usage report"
	case "could_not_check":
		return "AgentsView could not check plan usage"
	case "settled_no_row":
		return "not reported by OpenAI"
	default:
		return ""
	}
}

// hasPlanFigures reports whether a plan usage row carries any figure.
func hasPlanFigures(plan *db.PlanUsageView) bool {
	return plan != nil && (plan.WeeklyPercent != nil || plan.FiveHourPercent != nil || plan.Credits != nil)
}

// planFigure rounds a plan usage percentage or credit amount to two
// decimal places. A nonzero amount that rounds to zero prints as "<0.01",
// so a small share never reads as none.
func planFigure(v float64) string {
	rounded := math.Round(v*100) / 100
	if rounded == 0 && v > 0 {
		return "<0.01"
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

// planCredits formats OpenAI's decimal credits string, such as "0E-10",
// like a percentage. A string that is not a number prints as sent.
func planCredits(credits string) string {
	v, err := strconv.ParseFloat(credits, 64)
	if err != nil {
		return credits
	}
	return planFigure(v)
}

// captureCoverageLine describes live token capture for a session, "" when
// no live capture saw it.
func captureCoverageLine(
	coverage *db.CaptureCoverageView, plan *db.PlanUsageView, loc *time.Location,
) string {
	if coverage == nil {
		return ""
	}
	line := "tokens captured live" + asOfLocal(coverage.LastCaptureAt, loc)
	if coverage.UncapturedTurns == 0 {
		return line
	}
	turns := "turns"
	if coverage.UncapturedTurns == 1 {
		turns = "turn"
	}
	line += fmt.Sprintf("; %d %s not captured", coverage.UncapturedTurns, turns)
	if coverage.UncapturedTurns == 1 {
		line += ", so some of its tokens may be missing from the totals"
	} else {
		line += ", so some of their tokens may be missing from the totals"
	}
	// A complete report with no later failure counts every turn that ran
	// before its data time. Whether a missed turn ran before it is not
	// known here, so the line names the time instead of claiming it.
	if plan == nil || plan.DataStatus != "available" || plan.OutcomeKind != "" || !hasPlanFigures(plan) {
		return line
	}
	asOf := localTime(plan.DataAsOf, loc)
	if asOf == "" {
		return line
	}
	if coverage.UncapturedTurns == 1 {
		return line + "; plan usage counts it if it ran before " + asOf
	}
	return line + "; plan usage counts the ones that ran before " + asOf
}

// asOfLocal renders an RFC 3339 time as ", as of <local time>", or "" when
// the time is absent or unreadable.
func asOfLocal(ts string, loc *time.Location) string {
	if t := localTime(ts, loc); t != "" {
		return ", as of " + t
	}
	return ""
}

// localTime renders an RFC 3339 time in the local zone, or "" when the
// time is absent or unreadable.
func localTime(ts string, loc *time.Location) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	return t.In(loc).Format("2006-01-02 15:04 MST")
}
