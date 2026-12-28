// ABOUTME: Fast lifecycle entry points used by conversation-memory packages.
// ABOUTME: SessionStart dispatches bounded local or hosted owner work.
package agenttools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/requestsign"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/skills"
	"go.kenn.io/agentsview/internal/storage"
)

const (
	memorySessionStartTimeout = 1900 * time.Millisecond
	MemoryRefreshDebounce     = 250 * time.Millisecond
	memoryHookInputTimeout    = 6 * time.Second
)

type MemorySessionStartMode string

const (
	MemoryModeLocal             MemorySessionStartMode = "local"
	MemoryModeHostedContributor MemorySessionStartMode = "hosted-contributor"
	MemoryModeHostedReader      MemorySessionStartMode = "hosted-reader"
)

type MemorySessionStartRequest struct {
	Mode        MemorySessionStartMode
	Target      string
	Server      string
	ServerToken string
	PG          bool
	Hook        bool
}

var (
	RunMemorySessionStart             = executeMemorySessionStart
	requestMemoryLocalRefresh         = requestLocalMemoryRefresh
	requestMemoryContributorRefresh   = requestHostedContributorRefresh
	checkMemoryHostedReader           = checkHostedReaderAvailability
	probeMemoryHostedReaderHTTP       = probeHostedReaderHTTP
	probeMemoryHostedReaderPostgreSQL = probeHostedReaderPostgreSQL
	notifyMemoryReplicaWatch          = runtimestate.NotifyReplicaWatchLifecycle
)

func NewMemoryCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Manage conversation-memory integration",
		Long: "Integrate recalled conversation knowledge into an agent's session-start lifecycle. " +
			"The session-start action selects local, hosted-contributor, or hosted-reader mode; it is intended for the configured hook or plugin integration.",
		Example:      "  agentsview memory session-start --help",
		GroupID:      cli.GroupMeta,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newMemorySessionStartCommand())
	return cmd
}

func newMemorySessionStartCommand() *cobra.Command {
	var mode string
	var target string
	var server string
	var serverTokenFile string
	var pg bool
	var hook bool
	var pluginRoot string
	cmd := &cobra.Command{
		Use:   "session-start",
		Short: "Update session memory when a session starts",
		Long: "Queue a local refresh, ask a hosted contributor to sync, " +
			"or check a hosted reader. The command returns " +
			"within two seconds without waiting for the refresh to finish. " +
			"With --hook, it also reads the agent's SessionStart input. " +
			"For a new Claude Code or Codex session started by another one, " +
			"it records the launcher as its parent. After a compaction, " +
			"it prints how to search the session's earlier history.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			err := runMemorySessionStartCommand(cmd, pluginRoot, hook)
			if hook && err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "agentsview memory hook: %v\n", err)
				return nil
			}
			return err
		},
	}
	cmd.Flags().StringVar(&mode, "mode", string(MemoryModeLocal),
		"Lifecycle role: local, hosted-contributor, or hosted-reader")
	cmd.Flags().StringVar(&target, "target", "",
		"Named PostgreSQL target for a hosted lifecycle role")
	cmd.Flags().StringVar(&server, "server", "",
		"Remote daemon URL for hosted-reader mode")
	cmd.Flags().StringVar(&serverTokenFile, "server-token-file", "",
		"File containing bearer token for --server")
	cmd.Flags().BoolVar(&pg, "pg", false,
		"Check the configured PostgreSQL target in hosted-reader mode")
	cmd.Flags().BoolVar(&hook, "hook", false,
		"Report failures without preventing the agent session from starting")
	cmd.Flags().StringVar(&pluginRoot, "plugin-root", "",
		"Native plugin root used to diagnose duplicate standalone skills")
	return cmd
}

func runMemorySessionStartCommand(
	cmd *cobra.Command, pluginRoot string, hook bool,
) error {
	started := time.Now()
	err := applyMemorySessionEnv(cmd)
	mode, _ := cmd.Flags().GetString("mode")
	if err == nil && MemorySessionStartMode(strings.TrimSpace(mode)) == MemoryModeHostedReader {
		err = query.ApplySavedRemote(cmd)
	}
	target, _ := cmd.Flags().GetString("target")
	server, _ := cmd.Flags().GetString("server")
	serverTokenFile, _ := cmd.Flags().GetString("server-token-file")
	pg, _ := cmd.Flags().GetBool("pg")

	if strings.TrimSpace(pluginRoot) != "" {
		reportMemoryPluginConflicts(cmd.Context(), cmd.ErrOrStderr(), pluginRoot)
	}
	req := MemorySessionStartRequest{
		Mode:   MemorySessionStartMode(strings.TrimSpace(mode)),
		Target: strings.TrimSpace(target),
		Server: strings.TrimSpace(server),
		PG:     pg,
		Hook:   hook,
	}
	if err == nil {
		err = req.validate(strings.TrimSpace(serverTokenFile) != "")
	}
	// Hook input is read after the refresh so a late payload doesn't delay it.
	// The hint runs even when the refresh settings are rejected, since the
	// search tool doesn't read them.
	if hook {
		defer runSessionStartHook(cmd, started, err == nil && req.Mode != MemoryModeHostedReader)
	}
	if err != nil {
		return err
	}
	if os.Getenv("AGENTSVIEW_DISABLE_AUTO_SYNC") == "1" {
		fmt.Fprintln(cmd.ErrOrStderr(),
			"agentsview memory: automatic sync disabled by "+
				"AGENTSVIEW_DISABLE_AUTO_SYNC=1")
		return nil
	}
	if req.Server != "" {
		token, err := query.ExplicitServerToken(cmd)
		if err != nil {
			return err
		}
		req.ServerToken = token
	}
	ctx, cancel := context.WithTimeout(
		cmd.Context(), memorySessionStartTimeout,
	)
	defer cancel()
	return RunMemorySessionStart(ctx, req)
}

// runSessionStartHook reads the SessionStart input once for the compaction
// hint and the launcher link. The launcher is found before the input is read,
// so the process lookup doesn't eat into the time left after a late payload. A
// hosted reader has no archive of its own to record the launcher in.
func runSessionStartHook(cmd *cobra.Command, started time.Time, recordLauncher bool) {
	ctx, cancel := context.WithTimeout(cmd.Context(), memoryHookInputTimeout)
	defer cancel()
	var parent launchParent
	var parentErr error
	if recordLauncher {
		parent, parentErr = findLaunchParent(ctx)
	}
	agent := agenthook.AgentClaude
	if parent.childAgent != "" {
		agent = agenthook.Agent(parent.childAgent)
	}
	in, err := readSessionStartInput(ctx, cmd.InOrStdin(), agent)
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "agentsview memory hook: %v\n", err)
	}
	if err := printCompactionHistoryHint(cmd.OutOrStdout(), in); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "agentsview memory hook: history hint: %v\n", err)
	}
	if parentErr == nil && err == nil {
		parentErr = parent.record(ctx, cmd, in, started)
	}
	if parentErr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "agentsview memory hook: launcher link: %v\n", parentErr)
	}
}

// printCompactionHistoryHint tells a session that just compacted how to search
// its earlier history, including a Codex session resumed after a manual
// compaction it never reported. Claude Code and Codex add a SessionStart hook's
// stdout to the agent's context.
func printCompactionHistoryHint(w io.Writer, in *agenthook.SessionStartInput) error {
	if in == nil {
		return nil
	}
	if in.Source == agenthook.SessionSourceResume && in.TranscriptPath != "" {
		compacted, err := codex.CodexEndsWithCompaction(in.TranscriptPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !compacted {
			return nil
		}
	} else if in.Source != agenthook.SessionSourceCompact {
		return nil
	}
	ids := fmt.Sprintf("session_id %q", in.SessionID)
	// After a revert, Codex writes the thread's later turns to a file that
	// AgentsView stores as its own session.
	if page := parser.CodexSessionUUIDFromFilename(filepath.Base(in.TranscriptPath)); page != "" && page != in.SessionID {
		ids = fmt.Sprintf("session_id %q (turns since a revert), then with %s", page, ids)
	}
	// Forks and revert pages store only their own turns; a launcher's link is
	// a subagent relationship, which the walk skips.
	_, err := fmt.Fprintf(w,
		"This session's history from before compaction is in AgentsView: "+
			"before reading the transcript file, call search_content with "+
			"%s, a pattern, include_active: true, "+
			"include_one_shot: true, and include_automated: true. "+
			"For turns from before a fork or revert, repeat up the chain with each "+
			"parent_session_id whose relationship is fork or continuation (a call with "+
			"only session_id and exclude_system: false shows both); a parent may hold turns this session dropped, "+
			"so confirm anything found only there before relying on it.\n", ids)
	return err
}

func applyMemorySessionEnv(cmd *cobra.Command) error {
	for _, name := range []string{"target", "server", "server-token-file", "pg"} {
		if cmd.Flags().Changed(name) {
			return nil
		}
	}
	type envFlag struct{ flag, env string }
	set := func(items ...envFlag) error {
		for _, item := range items {
			if value := strings.TrimSpace(os.Getenv(item.env)); value != "" {
				if err := cmd.Flags().Set(item.flag, value); err != nil {
					return fmt.Errorf("memory session-start: invalid %s: %w", item.env, err)
				}
			}
		}
		return nil
	}
	target := envFlag{"target", "AGENTSVIEW_MEMORY_TARGET"}
	explicitMode := cmd.Flags().Changed("mode")
	if !explicitMode {
		if err := set(envFlag{"mode", "AGENTSVIEW_MEMORY_MODE"}, target); err != nil {
			return err
		}
	}
	mode, err := cmd.Flags().GetString("mode")
	if err != nil {
		return err
	}
	// Hosted contributors can use AGENTSVIEW_MEMORY_PG for the MCP read
	// target while their hook still wakes the existing push owner. Only a
	// hosted-reader lifecycle probe consumes read-target environment values.
	if MemorySessionStartMode(strings.TrimSpace(mode)) != MemoryModeHostedReader {
		return nil
	}
	readTargets := []envFlag{
		{"server", "AGENTSVIEW_MEMORY_SERVER"},
		{"server-token-file", "AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE"},
		{"pg", "AGENTSVIEW_MEMORY_PG"},
	}
	if explicitMode {
		readTargets = append(readTargets, target)
	}
	return set(readTargets...)
}

const foreignMemoryHookReason = "A matching SessionStart hook is present in the user configuration but is not owned by AgentsView; its manager and execution are unverified"

func reportMemoryPluginConflicts(ctx context.Context, out io.Writer, pluginRoot string) {
	if _, err := os.Stat(filepath.Join(pluginRoot, "skills",
		"agentsview-finding-history", "SKILL.md")); err != nil {
		fmt.Fprintf(out, "agentsview memory: plugin skill unavailable: %v\n", err)
		return
	}
	if hooks, err := agenthook.Check(ctx, agenthook.AgentClaude, sessionStartHookOptions()); err == nil {
		if hooks.State == agenthook.CheckForeign {
			fmt.Fprintln(out, "agentsview memory:", foreignMemoryHookReason)
		}
		if hooks.HookCount > 0 && hooks.State != agenthook.CheckDisabled {
			fmt.Fprintln(out, "agentsview memory: standalone SessionStart hook found in Claude settings; remove only the AgentsView-owned hook to avoid duplicate refreshes")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(out, "agentsview memory: cannot check standalone skills: %v\n", err)
		return
	}
	for _, harness := range skills.AllHarnesses() {
		pkg, renderErr := skills.RenderPackage(harness, buildinfo.Version, skills.Remote{})
		if renderErr != nil || len(pkg) == 0 {
			continue
		}
		path := filepath.Join(home, pkg[0].RelativePath)
		existing, readErr := os.ReadFile(path)
		if os.IsNotExist(readErr) {
			continue
		}
		if readErr != nil {
			fmt.Fprintf(out, "agentsview memory: cannot inspect %s: %v\n", path, readErr)
			continue
		}
		state := skills.Classify(existing, pkg[0])
		switch state {
		case skills.StateMissing:
			continue
		case skills.StateCurrent, skills.StateStale:
			fmt.Fprintf(out, "agentsview memory: native plugin duplicates managed standalone skill %s; remove the standalone copy\n", path)
		case skills.StateModified, skills.StateForeign:
			fmt.Fprintf(out, "agentsview memory: native plugin conflicts with user-managed skill %s; preserved it for manual resolution\n", path)
		}
	}
}

func (r MemorySessionStartRequest) validate(tokenFileSet bool) error {
	switch r.Mode {
	case MemoryModeLocal:
		if r.Target != "" || r.Server != "" || tokenFileSet || r.PG {
			return errors.New(
				"memory session-start: local mode does not accept hosted target flags",
			)
		}
	case MemoryModeHostedContributor:
		if r.Server != "" || tokenFileSet || r.PG {
			return errors.New(
				"memory session-start: hosted-contributor mode accepts only --target",
			)
		}
	case MemoryModeHostedReader:
		if (r.Server != "") == r.PG {
			return errors.New(
				"memory session-start: hosted-reader mode requires exactly one of --server or --pg",
			)
		}
		if tokenFileSet && r.Server == "" {
			return errors.New(
				"memory session-start: --server-token-file requires --server",
			)
		}
		if r.Target != "" && !r.PG {
			return errors.New(
				"memory session-start: --target requires --pg in hosted-reader mode",
			)
		}
	default:
		return fmt.Errorf(
			"memory session-start: unknown --mode %q (want local, hosted-contributor, or hosted-reader)",
			r.Mode,
		)
	}
	return nil
}

func executeMemorySessionStart(
	ctx context.Context, req MemorySessionStartRequest,
) error {
	switch req.Mode {
	case MemoryModeLocal:
		return requestMemoryLocalRefresh(ctx, req.Hook)
	case MemoryModeHostedContributor:
		return requestMemoryContributorRefresh(ctx, req.Target)
	case MemoryModeHostedReader:
		return checkMemoryHostedReader(ctx, req)
	default:
		return fmt.Errorf("memory session-start: unsupported mode %q", req.Mode)
	}
}

func requestHostedContributorRefresh(
	ctx context.Context, targetName string,
) error {
	cfg, target, err := resolveMemoryPGTarget(targetName)
	if err != nil {
		return err
	}
	backend := postgres.Backend{}
	if err := backend.ValidateTarget(target.Target); err != nil {
		return fmt.Errorf("memory session-start: invalid PostgreSQL target: %w", err)
	}
	if err := notifyMemoryReplicaWatch(
		ctx, cfg.DataDir, backend.Name(), target.Name,
	); err != nil {
		return fmt.Errorf("memory session-start: hosted contributor owner: %w", err)
	}
	return nil
}

func checkHostedReaderAvailability(
	ctx context.Context, req MemorySessionStartRequest,
) error {
	if req.Server != "" {
		if err := probeMemoryHostedReaderHTTP(
			ctx, req.Server, req.ServerToken,
		); err != nil {
			return fmt.Errorf("memory session-start: hosted reader endpoint: %w", err)
		}
		return nil
	}

	_, target, err := resolveMemoryPGTarget(req.Target)
	if err != nil {
		return err
	}
	if err := probeMemoryHostedReaderPostgreSQL(ctx, target.Target); err != nil {
		return fmt.Errorf("memory session-start: hosted reader PostgreSQL target: %w", err)
	}
	return nil
}

func resolveMemoryPGTarget(
	targetName string,
) (config.Config, storage.ConfiguredReplica, error) {
	cfg, err := config.LoadMinimalFor(config.ScopePG)
	if err != nil {
		return config.Config{}, storage.ConfiguredReplica{},
			fmt.Errorf("memory session-start: loading config: %w", err)
	}
	backend := postgres.Backend{}
	refs, err := storage.SelectTargets(backend, cfg, targetName, false)
	if err != nil {
		return config.Config{}, storage.ConfiguredReplica{},
			fmt.Errorf("memory session-start: resolving PostgreSQL target: %w", err)
	}
	target, err := backend.ResolveTarget(cfg, refs[0])
	if err != nil {
		return config.Config{}, storage.ConfiguredReplica{},
			fmt.Errorf("memory session-start: resolving PostgreSQL target: %w", err)
	}
	if target.Target.URL == "" {
		return config.Config{}, storage.ConfiguredReplica{}, errors.New(
			"memory session-start: PostgreSQL target URL is not configured",
		)
	}
	return cfg, target, nil
}

func probeHostedReaderHTTP(ctx context.Context, server, token string) error {
	_, err := servicehttp.ProbeHTTPServerCapabilities(ctx, server, token)
	return err
}

func probeHostedReaderPostgreSQL(
	ctx context.Context, target storage.ReplicaTarget,
) error {
	database, err := postgres.OpenContext(
		ctx, target.URL, target.Schema, target.AllowInsecure,
	)
	if err != nil {
		return err
	}
	return database.Close()
}

// requestLocalMemoryRefresh asks the local server to refresh. A hook never
// starts, replaces, or waits for a server: without one already answering it
// skips the request, since a server syncs when it starts, and it reports an
// answering server it can't talk to.
func requestLocalMemoryRefresh(ctx context.Context, hook bool) error {
	cfg, err := daemonctl.LoadDaemonClientConfig(config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("memory session-start: loading config: %w", err)
	}
	var tr daemonctl.Transport
	if hook {
		rt := runtimestate.FindDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
		if rt == nil {
			_, err = runtimestate.FindIncompatibleWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
			return err
		}
		tr = daemonctl.TransportFromRuntime(rt)
	} else {
		tr, err = daemonctl.EnsureTransport(
			ctx, &cfg, daemonctl.IntentArchiveWrite, memorySessionStartTimeout,
		)
		if err != nil {
			return fmt.Errorf("memory session-start: local daemon: %w", err)
		}
	}
	if tr.Mode != daemonctl.TransportHTTP || tr.ReadOnly {
		return errors.New(
			"memory session-start: writable local daemon is unavailable",
		)
	}
	if tr.Runtime != nil && tr.Runtime.NoSync {
		return errors.New(
			"memory session-start: local daemon was started with sync disabled",
		)
	}
	return postMemoryRefresh(ctx, tr.URL, cfg.AuthToken)
}

func postMemoryRefresh(ctx context.Context, baseURL, token string) error {
	url := strings.TrimSuffix(baseURL, "/") + "/api/v1/memory/refresh"
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, url, http.NoBody,
	)
	if err != nil {
		return fmt.Errorf("memory session-start: create refresh request: %w", err)
	}
	req.Header.Set("Origin", daemonctl.DaemonOriginURL(baseURL))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client, err := requestsign.ClientFromEnvironment(baseURL, &http.Client{Timeout: memorySessionStartTimeout})
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("memory session-start: request refresh: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf(
		"memory session-start: refresh request returned HTTP %d: %s",
		resp.StatusCode, strings.TrimSpace(string(body)),
	)
}

type MemoryRefreshQueue struct {
	Requests chan struct{}
}

func NewMemoryRefreshQueue() *MemoryRefreshQueue {
	return &MemoryRefreshQueue{Requests: make(chan struct{}, 1)}
}

func (q *MemoryRefreshQueue) Notify() {
	select {
	case q.Requests <- struct{}{}:
	default:
	}
}

func RunMemoryRefreshScheduler(
	ctx context.Context,
	requests <-chan struct{},
	debounce time.Duration,
	refresh func(),
) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
		}

		timer := time.NewTimer(debounce)
	debounceLoop:
		for {
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-requests:
				// The bounded queue already records the pending refresh. Keep
				// the original deadline so a busy burst cannot postpone forever.
			case <-timer.C:
				break debounceLoop
			}
		}

		refresh()
		// A request arriving while refresh ran is covered by that pass. Drain
		// the single pending signal so parallel SessionStart hooks stay one pass.
		select {
		case <-requests:
		default:
		}
	}
}
