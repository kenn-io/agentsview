// ABOUTME: serve status and serve stop inspect and terminate a running
// ABOUTME: agentsview server using its kit daemon runtime record.
package daemonctl

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/codexcloud"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/kit/daemon"
)

var StopDaemonRuntimeForUpgrade = StopDaemonRuntimeForUpgradeImpl

type daemonStopOperations struct {
	confirmed func(daemon.RuntimeRecord, string) bool
	stop      func(daemon.RuntimeRecord, time.Duration) error
	cleanup   func(io.Writer, daemon.RuntimeRecord) error
}

// stopWritableDaemonRecordsSafely prevalidates the identity of every target
// before signalling any of them. This prevents a corrupt multi-writer runtime
// set from being only partially stopped when one record is stale or its PID
// has been reused.
func stopWritableDaemonRecordsSafely(
	ctx context.Context,
	w io.Writer,
	cfg config.Config,
	records []daemon.RuntimeRecord,
	ops daemonStopOperations,
) error {
	_, unconfirmedRecords := partitionConfirmedDaemonRecords(
		records, cfg.AuthToken, ops.confirmed,
	)
	var unconfirmed []string
	for _, rec := range unconfirmedRecords {
		detail := fmt.Sprintf("pid %d", rec.PID)
		if rec.SourcePath != "" {
			detail += " (runtime record " + rec.SourcePath + ")"
		}
		unconfirmed = append(unconfirmed, detail)
	}
	if len(unconfirmed) > 0 {
		return fmt.Errorf(
			"cannot confirm every writable agentsview daemon: %s; no process was signalled; verify each process and terminate it manually before retrying",
			strings.Join(unconfirmed, ", "),
		)
	}
	stopped := make([]int, 0, len(records))
	for i, rec := range records {
		if !ops.confirmed(rec, cfg.AuthToken) {
			if len(stopped) == 0 {
				return fmt.Errorf(
					"stop aborted before signaling; no process was signalled; remaining pids %s; pid %d identity changed; verify remaining processes and terminate them manually before retrying",
					formatRecordPIDList(records[i:]), rec.PID,
				)
			}
			return partialDaemonStopError(
				stopped, records[i:],
				fmt.Errorf("pid %d identity changed before signaling", rec.PID),
			)
		}
		if err := ops.stop(rec, runtimestate.ServeStopGraceTimeout); err != nil {
			return partialDaemonStopError(
				stopped, records[i:], fmt.Errorf("stopping pid %d: %w", rec.PID, err),
			)
		}
		stopped = append(stopped, rec.PID)
		fmt.Fprintf(w, "Stopped agentsview (pid %d).\n", rec.PID)
		if err := ops.cleanup(w, rec); err != nil {
			return partialDaemonStopError(
				stopped, records[i+1:],
				fmt.Errorf("managed caddy cleanup for pid %d: %w", rec.PID, err),
			)
		}
	}
	return runtimestate.WaitForStoppedDaemonWriter(ctx, cfg)
}

func partitionConfirmedDaemonRecords(
	records []daemon.RuntimeRecord,
	authToken string,
	confirmed func(daemon.RuntimeRecord, string) bool,
) (confirmedRecords, unconfirmedRecords []daemon.RuntimeRecord) {
	for _, rec := range records {
		if confirmed(rec, authToken) {
			confirmedRecords = append(confirmedRecords, rec)
		} else {
			unconfirmedRecords = append(unconfirmedRecords, rec)
		}
	}
	return confirmedRecords, unconfirmedRecords
}

func formatRecordPIDList(records []daemon.RuntimeRecord) string {
	pids := make([]int, 0, len(records))
	for _, rec := range records {
		pids = append(pids, rec.PID)
	}
	return formatPIDList(pids)
}

func partialDaemonStopError(
	stopped []int, remaining []daemon.RuntimeRecord, cause error,
) error {
	stoppedText := "none"
	if len(stopped) > 0 {
		stoppedText = formatPIDList(stopped)
	}
	remainingPIDs := make([]int, 0, len(remaining))
	for _, rec := range remaining {
		remainingPIDs = append(remainingPIDs, rec.PID)
	}
	remainingText := "none"
	if len(remainingPIDs) > 0 {
		remainingText = formatPIDList(remainingPIDs)
	}
	return fmt.Errorf(
		"partial stop: stopped pid%s %s; remaining pids %s; %w; verify remaining processes and terminate them manually before retrying",
		PluralSuffix(len(stopped)), stoppedText, remainingText, cause,
	)
}

func formatPIDList(pids []int) string {
	parts := make([]string, 0, len(pids))
	for _, pid := range pids {
		parts = append(parts, strconv.Itoa(pid))
	}
	return strings.Join(parts, ", ")
}

func PluralSuffix(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

// RunServeStatus reports whether a server owns this data dir, and where to
// reach it. It always exits zero; the output distinguishes the states.
func RunServeStatus(ctx context.Context, cfg config.Config) {
	var readOnly *runtimestate.DaemonRuntime
	if rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil {
		if rt.ReadOnly {
			readOnly = rt
		} else {
			for _, line := range serveStatusLines(rt) {
				fmt.Println(line)
			}
			for _, line := range CodexCloudStatusLines(
				ctx, URLFromDaemonRuntime(rt), cfg.AuthToken,
			) {
				fmt.Println(line)
			}
			for _, line := range RawSyncStatusLines(
				ctx, URLFromDaemonRuntime(rt), cfg.AuthToken, cfg.RawSyncUploadEnabled(),
			) {
				fmt.Println(line)
			}
			return
		}
	}
	if rt, compatErr := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
		cfg.DataDir, cfg.AuthToken,
	); rt != nil {
		for _, line := range serveIncompatibleDaemonStatusLines(rt, compatErr) {
			fmt.Println(line)
		}
		return
	}
	if runtimestate.IsDaemonStarting(ctx, cfg.DataDir) {
		fmt.Println("agentsview is starting up.")
		st := runtimestate.ReadStartupState(cfg.DataDir)
		for _, line := range serveStartingStatusLines(st, time.Now()) {
			fmt.Println(line)
		}
		if st != nil && st.Host != "" && st.Port > 0 && st.RuntimeError != "" {
			fmt.Println("  stale fallback: endpoint or process identity could not be confirmed")
		}
		return
	}
	if readOnly != nil {
		for _, line := range serveStatusLines(readOnly) {
			fmt.Println(line)
		}
		return
	}
	if recs := runtimestate.LiveDaemonRecords(ctx, cfg.DataDir); len(recs) > 0 {
		fmt.Printf(
			"agentsview process running (pid %d) but not responding "+
				"to health checks.\n",
			recs[0].PID,
		)
		return
	}
	fmt.Println("No agentsview server is running.")
	writeStoppedServeLog(os.Stdout, cfg.DataDir)
}

// writeStoppedServeLog names serve.log when a background start has left one, so
// someone whose service has since died can find out why.
func writeStoppedServeLog(w io.Writer, dataDir string) {
	path := runtimestate.ServeLogPath(dataDir)
	if _, err := os.Stat(path); err == nil {
		fmt.Fprintf(w, "Logs: %s\n", path)
	}
}

// codexCloudStatusTimeout bounds the codex-cloud status request.
const codexCloudStatusTimeout = 5 * time.Second

func fetchDaemonStatusBody(
	baseURL, authToken, label string,
	call func(*apiclient.Client) (int, []byte, *http.Response, error),
) ([]byte, bool, []string) {
	unavailable := func(reason string) []string {
		return []string{"  " + label + " status unavailable: " + reason}
	}
	api, err := apiclient.NewHTTPClient(baseURL, authToken, &http.Client{Timeout: codexCloudStatusTimeout})
	if err != nil {
		return nil, false, unavailable(fmt.Sprintf("the server address %s could not be used.", baseURL))
	}
	statusCode, body, httpResp, err := call(api)
	if httpResp != nil {
		defer httpResp.Body.Close()
	}
	if err != nil && statusCode == 0 {
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			return nil, false, unavailable(fmt.Sprintf("the server did not answer within %d seconds. It may be busy; "+
				"run `agentsview serve status` again in a moment.", int(codexCloudStatusTimeout.Seconds())))
		}
		return nil, false, unavailable("the server could not be reached. It may have just stopped; " +
			"run `agentsview serve status` again to check.")
	}
	switch statusCode {
	case http.StatusOK:
		return body, true, nil
	case http.StatusNotFound:
		return nil, false, nil
	case http.StatusUnauthorized:
		if authToken == "" {
			return nil, false, unavailable("the server needs an auth token, and this command has none. " +
				"Set auth_token in config.toml, or AGENTSVIEW_AUTH_TOKEN, to the server's token.")
		}
		return nil, false, unavailable("the server did not accept this command's auth token. " +
			"Check that auth_token in config.toml, or AGENTSVIEW_AUTH_TOKEN, matches the server's.")
	default:
		return nil, false, unavailable(fmt.Sprintf("the server answered with HTTP status %d. The AgentsView log, "+
			"debug.log in its data directory, may say why.", statusCode))
	}
}

// CodexCloudStatusLines reads the daemon's codex-cloud status rows. An
// older daemon has no such route and adds no lines. A failure gets a plain
// sentence; the request's own error is noise next to the daemon lines.
func CodexCloudStatusLines(ctx context.Context, baseURL, authToken string) []string {
	body, ok, unavailable := fetchDaemonStatusBody(baseURL, authToken, "codex-cloud",
		func(api *apiclient.Client) (int, []byte, *http.Response, error) {
			resp, err := api.GetAPIV1CodexCloudStatusWithResponse(ctx)
			if resp == nil {
				return 0, nil, nil, err
			}
			return resp.StatusCode, resp.Body, resp.HTTPResponse, err
		},
	)
	if !ok {
		return unavailable
	}
	var rows []codexcloud.HomeStatus
	if err := json.Unmarshal(body, &rows); err != nil {
		return []string{"  codex-cloud status unavailable: the server's reply could not be read. " +
			"The server may run a different AgentsView version than this command; " +
			"after an upgrade, restart the server so both match."}
	}
	var lines []string
	for _, row := range rows {
		for _, line := range codexcloud.StatusLines(row) {
			lines = append(lines, "  "+line)
		}
	}
	return lines
}

// RawSyncStatusLines reads the daemon's hosted raw-capture status snapshot.
// Disabled raw sync or an older daemon without the route adds no lines. When
// showUnavailable is false, connection/auth errors are suppressed so users who
// have not enabled [raw_sync] upload do not see raw-sync errors.
func RawSyncStatusLines(ctx context.Context, baseURL, authToken string, showUnavailable bool) []string {
	body, ok, unavailable := fetchDaemonStatusBody(baseURL, authToken, "raw-sync",
		func(api *apiclient.Client) (int, []byte, *http.Response, error) {
			resp, err := api.GetAPIV1DaemonRawSyncWithResponse(ctx)
			if resp == nil {
				return 0, nil, nil, err
			}
			return resp.StatusCode, resp.Body, resp.HTTPResponse, err
		},
	)
	if !ok {
		if !showUnavailable {
			return nil
		}
		return unavailable
	}
	var status rawwatch.UploadStatus
	if err := json.Unmarshal(body, &status); err != nil {
		if !showUnavailable {
			return nil
		}
		return []string{"  raw-sync status unavailable: the server's reply could not be read. " +
			"The server may run a different AgentsView version than this command; " +
			"after an upgrade, restart the server so both match."}
	}
	var lines []string
	for _, line := range rawwatch.StatusLines(status) {
		lines = append(lines, "  "+line)
	}
	return lines
}

// serveStatusLines renders the human-readable status of a discovered daemon.
func serveStatusLines(rt *runtimestate.DaemonRuntime) []string {
	lines := []string{
		"agentsview running at " + URLFromDaemonRuntime(rt),
	}
	if !rt.ReadOnly && rt.IdleTimeout != nil {
		lifetime := "Stays running until agentsview daemon stop"
		if *rt.IdleTimeout > 0 {
			duration := rt.IdleTimeout.String()
			if *rt.IdleTimeout%time.Minute == 0 {
				duration = fmt.Sprintf("%dm", *rt.IdleTimeout/time.Minute)
			}
			lifetime = fmt.Sprintf("Exits after %s idle", duration)
		}
		lines = append(lines, "  "+lifetime)
	}
	lines = append(lines, fmt.Sprintf("  pid:     %d", rt.Record.PID))
	if rt.Record.Version != "" {
		lines = append(lines, "  version: "+rt.Record.Version)
	}
	if !rt.Record.StartedAt.IsZero() {
		uptime := time.Since(rt.Record.StartedAt).Round(time.Second)
		lines = append(lines, fmt.Sprintf("  uptime:  %s", uptime))
	}
	if rt.CollectionOff() {
		lines = append(lines, "  sync:    off")
	}
	if rt.ReadOnly {
		lines = append(lines, "  mode:    read-only")
	}
	if rt.RuntimeFallback {
		lines = append(lines, "  runtime record unwritten: "+rt.RuntimeError)
	}
	return lines
}

// serveStartingStatusLines renders the detail lines for a daemon that
// holds the start lock, from its published startup state. A nil state
// (legacy daemon version, unreadable or mid-write file) yields no
// extra lines; the state is only trusted while the start lock is
// held, so staleness needs no handling here.
func serveStartingStatusLines(st *runtimestate.StartupState, now time.Time) []string {
	if st == nil {
		return nil
	}
	var lines []string
	if st.PID > 0 {
		lines = append(lines, fmt.Sprintf("  pid:     %d", st.PID))
	}
	if st.Version != "" {
		lines = append(lines, "  version: "+st.Version)
	}
	if !st.StartedAt.IsZero() {
		if elapsed := now.Sub(st.StartedAt).Round(time.Second); elapsed >= 0 {
			lines = append(lines, fmt.Sprintf("  elapsed: %s", elapsed))
		}
	}
	if st.Phase != "" {
		phase := st.Phase
		if st.Detail != "" {
			phase += ": " + st.Detail
		}
		lines = append(lines, "  phase:   "+phase)
	}
	if st.LogPath != "" {
		lines = append(lines, "  log:     "+st.LogPath)
	}
	return lines
}

func serveIncompatibleDaemonStatusLines(
	rt *runtimestate.DaemonRuntime, compatErr error,
) []string {
	decision := serveReplacementDecision{
		Action:           serveReplacementRefuse,
		Runtime:          rt,
		CompatibilityErr: compatErr,
		Reason:           serveDaemonRefusalReason(rt, compatErr),
	}
	lines := serveDaemonDecisionLines(
		"agentsview found an incompatible running writable daemon.",
		decision,
	)
	return append(lines,
		"Run `agentsview daemon restart` to replace it, or "+
			"`agentsview daemon stop` to stop it first.",
	)
}

// RunServeStop terminates every agentsview server owning this data dir whose
// identity it can confirm. A record is signalled only once its PID is confirmed
// to identify the recorded daemon in the caller's PID namespace. A matching
// process identity also keeps a hung-but-alive daemon stoppable.
func RunServeStop(ctx context.Context, cfg config.Config) {
	records, _ := runtimestate.LocalWritableDaemonRecordsWithFallback(ctx,
		cfg.DataDir, cfg.AuthToken,
	)
	if len(records) == 0 {
		if runtimestate.IsDaemonStarting(ctx, cfg.DataDir) {
			cli.Fatal("serve stop: a server is starting; retry once it is ready")
		}
		fmt.Println("No agentsview server is running.")
		return
	}
	stopped, skipped := 0, 0
	stoppedWriter := false
	for _, rec := range records {
		if !StopTargetConfirmed(rec, cfg.AuthToken) {
			fmt.Printf(
				"Skipping pid %d: cannot confirm it is the recorded "+
					"agentsview daemon (stale record or reused pid).\n",
				rec.PID,
			)
			skipped++
			continue
		}
		if err := StopDaemonProcess(rec, runtimestate.ServeStopGraceTimeout); err != nil {
			cli.Fatal("serve stop: stopping pid %d: %v", rec.PID, err)
		}
		StopOrphanedCaddyChild(rec)
		fmt.Printf("Stopped agentsview (pid %d).\n", rec.PID)
		stopped++
		stoppedWriter = stoppedWriter || !runtimestate.DaemonRuntimeFromRecord(rec).ReadOnly
	}
	if stoppedWriter {
		if err := runtimestate.WaitForStoppedDaemonWriter(ctx, cfg); err != nil {
			cli.Fatal("serve stop: %v", err)
		}
	}
	if stopped == 0 && skipped > 0 {
		fmt.Println(
			"No agentsview server was stopped; runtime records may be stale.",
		)
	}
}

func StopDaemonRuntimeForUpgradeImpl(ctx context.Context,
	cfg config.Config, rt *runtimestate.DaemonRuntime,
) error {
	if rt == nil {
		return nil
	}
	if !StopTargetConfirmed(rt.Record, cfg.AuthToken) {
		return fmt.Errorf(
			"cannot confirm pid %d is the recorded agentsview daemon",
			rt.Record.PID,
		)
	}
	// Reject a known port collision before taking down the incumbent. Its
	// own bind endpoint, including a wildcard bind, is replaceable.
	if cfg.PortExplicit && cfg.Port != 0 {
		reusesEndpoint := cfg.Port == rt.Port && cfg.Host == rt.Host
		if cfg.Port == rt.Port && !reusesEndpoint {
			port := strconv.Itoa(cfg.Port)
			requested, requestedErr := net.ResolveTCPAddr("tcp", net.JoinHostPort(cfg.Host, port))
			incumbent, incumbentErr := net.ResolveTCPAddr("tcp", net.JoinHostPort(rt.Host, port))
			if requestedErr == nil && incumbentErr == nil {
				reusesEndpoint = (requested.IP.Equal(incumbent.IP) && requested.Zone == incumbent.Zone) ||
					len(incumbent.IP) == 0 || incumbent.IP.IsUnspecified()
			}
		}
		// A wider bind may also overlap an unrelated listener on the same port.
		if !reusesEndpoint {
			if _, err := PrepareServeRuntimeConfig(ctx, cfg, ServeRuntimeOptions{RequestedPort: cfg.Port}); err != nil {
				return err
			}
		}
	}
	if err := StopDaemonProcess(rt.Record, runtimestate.ServeStopGraceTimeout); err != nil {
		return fmt.Errorf("stopping pid %d: %w", rt.Record.PID, err)
	}
	StopOrphanedCaddyChild(rt.Record)
	return runtimestate.WaitForStoppedDaemonWriter(ctx, cfg)
}

func StopWritableDaemonsForUpdate(ctx context.Context,
	cfg config.Config,
) (updateDaemonStopResult, error) {
	records, _ := runtimestate.LocalWritableDaemonRecordsWithFallback(ctx,
		cfg.DataDir, cfg.AuthToken,
	)
	var result updateDaemonStopResult
	for _, rec := range records {
		rt := runtimestate.DaemonRuntimeFromRecord(rec)
		if rt.ReadOnly {
			continue
		}
		// A data dir supports one writable daemon. If multiple live writable
		// records somehow exist, stop every old writer before the update but
		// restart one replacement using the first runtime's externally visible
		// settings. Restarting multiple writers would recreate the invalid
		// state this path is trying to collapse.
		if !result.Stopped {
			result.Host = rt.Host
			result.Port = rt.Port
			result.ExplicitPort = rt.ExplicitPort
			result.RequireAuth = rt.RequireAuth
			result.RequireAuthKnown = rt.RequireAuthKnown
			result.NoSync = rt.NoSync
			result.Persistent = rt.Persistent
		}
		if err := StopDaemonRuntimeForUpgrade(ctx, cfg, rt); err != nil {
			return result, err
		}
		result.Stopped = true
	}
	if !result.Stopped && runtimestate.IsDaemonStarting(ctx, cfg.DataDir) {
		return result, errors.New("agentsview server is starting; retry the update once it is ready")
	}
	return result, nil
}

// StopTargetConfirmed reports whether rec's live PID is safe to signal as the
// recorded agentsview daemon. A ping identifies the HTTP endpoint, but its PID
// may identify a different process in the caller's PID namespace.
func StopTargetConfirmed(rec daemon.RuntimeRecord, _ string) bool {
	return processIdentityConfirmed(rec)
}

// DaemonRecordPingConfirmed reports whether rec's PID answers the kit ping
// probe as the agentsview daemon it claims to be.
func DaemonRecordPingConfirmed(
	rec daemon.RuntimeRecord, authToken string,
) bool {
	_, confirmed := probeDaemonRecord(rec, authToken)
	return confirmed
}

// probeDaemonRecord returns the ping identity when rec's PID answers as the
// agentsview daemon it claims to be.
func probeDaemonRecord(
	rec daemon.RuntimeRecord, authToken string,
) (daemon.PingInfo, bool) {
	info, err := runtimestate.ProbeRuntime(
		context.Background(), rec, authToken, daemon.ProbeOptions{
			ExpectedService: runtimestate.DaemonService,
			Timeout:         500 * time.Millisecond,
		},
	)
	return info.PingInfo, err == nil && info.PID == rec.PID
}

// processIdentityConfirmed reports whether the process now holding rec.PID is
// the same one that wrote the record. Kit's v2 identity takes precedence when
// present; older records use the persisted create time.
func processIdentityConfirmed(rec daemon.RuntimeRecord) bool {
	return runtimestate.RuntimeRecordIdentityState(rec) == runtimestate.ProcessCreateTimeMatch
}

// StopOrphanedCaddyChild terminates a managed Caddy child recorded in rec if it
// is still alive after the server stopped. When the server shuts down
// gracefully it stops Caddy itself, so by here Caddy is already gone and this
// is a no-op. When the server had to be force-killed (it ignored SIGTERM until
// the grace timeout, then took SIGKILL), its cleanup never ran and Caddy would
// otherwise keep holding the public port. The create time is matched exactly
// before signalling, so a reused Caddy PID is never touched.
func StopOrphanedCaddyChild(rec daemon.RuntimeRecord) {
	if err := StopOrphanedCaddyChildWithWriter(os.Stdout, rec); err != nil {
		raw := rec.Metadata[runtimestate.RuntimeCaddyPID]
		fmt.Printf(
			"warning: could not stop managed caddy (pid %s): %v\n", raw, err,
		)
	}
}

// StopOrphanedCaddyChildWithWriter is the canonical, error-returning managed
// Caddy cleanup path. Callers choose the output writer and decide whether a
// cleanup failure is fatal to a larger lifecycle transition.
func StopOrphanedCaddyChildWithWriter(
	w io.Writer, rec daemon.RuntimeRecord,
) error {
	raw := rec.Metadata[runtimestate.RuntimeCaddyPID]
	if raw == "" {
		return nil
	}
	pid, err := strconv.Atoi(raw)
	if err != nil || pid <= 0 {
		return nil //nolint:nilerr // Invalid optional PID metadata cannot identify a process to stop.
	}
	if !daemon.ProcessAlive(pid) {
		return nil
	}
	caddyCreateTime := rec.Metadata[runtimestate.RuntimeCaddyCreateTime]
	switch runtimestate.ProcessCreateTimeStateForPID(pid, caddyCreateTime) {
	case runtimestate.ProcessCreateTimeMismatch:
		return nil
	case runtimestate.ProcessCreateTimeUnknown:
		return fmt.Errorf(
			"managed caddy pid %d identity could not be confirmed; refusing to signal it",
			pid,
		)
	case runtimestate.ProcessCreateTimeMatch:
		// Exact identity authorizes shutdown below.
	default:
		return fmt.Errorf(
			"managed caddy pid %d identity could not be confirmed; refusing to signal it",
			pid,
		)
	}
	if err := StopDaemonProcess(
		caddyStopRecord(pid, caddyCreateTime), runtimestate.ServeStopGraceTimeout,
	); err != nil {
		return err
	}
	fmt.Fprintf(w, "Stopped managed caddy (pid %d).\n", pid)
	return nil
}

// caddyStopRecord builds the record used to stop a managed Caddy child. It has
// no SourcePath, so StopDaemonProcess only signals and waits and removes no
// record file. The Caddy create time is carried as RuntimeCreateTime so
// StopDaemonProcess's pre-force-kill identity check guards a Caddy PID that was
// reused during the grace wait.
func caddyStopRecord(pid int, createTime string) daemon.RuntimeRecord {
	return daemon.RuntimeRecord{
		PID:      pid,
		Metadata: map[string]string{runtimestate.RuntimeCreateTime: createTime},
	}
}

// StopDaemonProcess confirms the local process identity before each signal,
// asks the daemon to shut down, then escalates to a forced kill after grace.
// It cleans up the runtime record if the process leaves one behind.
func StopDaemonProcess(rec daemon.RuntimeRecord, grace time.Duration) error {
	return stopDaemonProcessWithIdentity(
		rec, grace, runtimestate.RuntimeRecordIdentityState,
	)
}

func stopDaemonProcessWithIdentity(
	rec daemon.RuntimeRecord,
	grace time.Duration,
	identityStateForRecord func(daemon.RuntimeRecord) runtimestate.ProcessCreateTimeState,
) error {
	switch identityStateForRecord(rec) {
	case runtimestate.ProcessCreateTimeMismatch:
		removeRuntimeRecordFile(rec)
		return nil
	case runtimestate.ProcessCreateTimeMatch:
		// Only a matching local process identity authorizes the first signal.
	default:
		return processIdentityUnconfirmedError(rec, "before graceful shutdown")
	}
	proc, err := os.FindProcess(rec.PID)
	if err != nil {
		return fmt.Errorf("finding process: %w", err)
	}
	if err := terminateProcess(proc); err != nil {
		return fmt.Errorf("signalling shutdown: %w", err)
	}
	if waitForProcessExit(rec.PID, grace) {
		removeRuntimeRecordFile(rec)
		return nil
	}
	identityState := identityStateForRecord(rec)
	switch identityState {
	case runtimestate.ProcessCreateTimeMismatch:
		// The PID is alive but its identity no longer matches the record: the
		// daemon exited during the grace wait and the PID was reused by an
		// unrelated process. Do not force-kill the impostor; just drop the
		// stale record.
		removeRuntimeRecordFile(rec)
		return nil
	case runtimestate.ProcessCreateTimeUnknown:
		return processIdentityUnconfirmedError(rec, "after graceful shutdown")
	case runtimestate.ProcessCreateTimeMatch:
		// Only an exact identity match authorizes force-kill escalation.
	default:
		return processIdentityUnconfirmedError(rec, "after graceful shutdown")
	}
	if err := proc.Kill(); err != nil {
		return fmt.Errorf("force killing: %w", err)
	}
	if waitForProcessExit(rec.PID, grace) {
		removeRuntimeRecordFile(rec)
		return nil
	}
	identityState = identityStateForRecord(rec)
	switch identityState {
	case runtimestate.ProcessCreateTimeMismatch:
		// The daemon exited after SIGKILL and the PID was reused. The record
		// is now proven stale, so remove it without signalling the new owner.
		removeRuntimeRecordFile(rec)
		return nil
	case runtimestate.ProcessCreateTimeUnknown:
		return processIdentityUnconfirmedError(rec, "after force kill")
	case runtimestate.ProcessCreateTimeMatch:
		// The recorded daemon genuinely outlived even SIGKILL. Keep the
		// runtime record so other commands still see it owns the DB rather
		// than racing it.
		return fmt.Errorf("process %d still running after force kill", rec.PID)
	default:
		return processIdentityUnconfirmedError(rec, "after force kill")
	}
}

func processIdentityUnconfirmedError(
	rec daemon.RuntimeRecord, phase string,
) error {
	if rec.SourcePath != "" {
		return fmt.Errorf(
			"process %d identity could not be confirmed %s; refusing further signaling; runtime record preserved at %s for manual recovery",
			rec.PID, phase, rec.SourcePath,
		)
	}
	return fmt.Errorf(
		"process %d identity could not be confirmed %s; refusing further signaling; inspect the process manually",
		rec.PID, phase,
	)
}

// waitForProcessExit polls until pid is gone or timeout elapses. It reports
// whether the process exited.
func waitForProcessExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !daemon.ProcessAlive(pid) {
			return true
		}
		time.Sleep(runtimestate.StartProbeTick())
	}
	return !daemon.ProcessAlive(pid)
}

// removeRuntimeRecordFile deletes the daemon's runtime record. A graceful
// shutdown removes its own record; a forced kill does not, so clean up the
// stale file to keep discovery accurate.
func removeRuntimeRecordFile(rec daemon.RuntimeRecord) {
	if rec.SourcePath == "" {
		return
	}
	_ = os.Remove(rec.SourcePath)
}
