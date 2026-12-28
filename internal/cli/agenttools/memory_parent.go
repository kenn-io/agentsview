// ABOUTME: Records which Claude Code or Codex session launched a new session
// ABOUTME: when the new session's SessionStart hook runs.
package agenttools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/gittrailer"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
)

const (
	// launcherAncestryLimit bounds the walk from the hook to the launcher:
	// hook shell, child agent, its wrapper, the launcher's shell, launcher.
	launcherAncestryLimit  = 32
	launcherHookInputLimit = 1 << 20

	launchParentRetryDelay    = 100 * time.Millisecond
	launchParentRetryMaxDelay = 400 * time.Millisecond
)

// launchProcess is the part of a process the launcher walk reads.
type launchProcess struct {
	Name    string
	PPID    int32
	Cmdline func(context.Context) ([]string, error)
	Environ func(context.Context) ([]string, error)
}

var (
	lookupLaunchProcess    = lookupGopsutilProcess
	resolveLaunchAnnotator = func(ctx context.Context, cmd *cobra.Command) (service.SessionAnnotator, func(), error) {
		return query.ResolveSessionAnnotatorContext(ctx, cmd, false)
	}
)

func lookupGopsutilProcess(ctx context.Context, pid int32) (launchProcess, error) {
	p, err := process.NewProcessWithContext(ctx, pid)
	if err != nil {
		return launchProcess{}, err
	}
	name, err := p.NameWithContext(ctx)
	if err != nil {
		return launchProcess{}, err
	}
	ppid, err := p.PpidWithContext(ctx)
	if err != nil {
		return launchProcess{}, err
	}
	return launchProcess{Name: name, PPID: ppid, Cmdline: p.CmdlineSliceWithContext, Environ: p.EnvironWithContext}, nil
}

// processAgent names the agent a process runs, or "" for any other process.
func processAgent(name string) string {
	switch strings.TrimSuffix(strings.ToLower(name), ".exe") {
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	}
	return ""
}

// oneShotRun reports whether the agent's command line is a one-shot run
// (claude -p, claude --print, codex exec) rather than an interactive session.
func oneShotRun(ctx context.Context, p launchProcess, agent string) bool {
	if p.Cmdline == nil {
		return false
	}
	args, err := p.Cmdline(ctx)
	if err != nil {
		return false
	}
	return parser.OneShotRunArgs(agent, args)
}

// launcherVariables lists the variables an agent sets for commands it runs,
// in gittrailer.Discover's order of preference.
var launcherVariables = map[string][]string{
	"claude": {"CLAUDE_CODE_SESSION_ID"},
	"codex":  {"CODEX_THREAD_ID", "CODEX_SESSION_ID"},
}

// launchAgents finds the agent running this hook and the agent that started
// it. The child's environment is what the launcher's shell passed to it.
func launchAgents(ctx context.Context, pid int32) (child launchProcess, childAgent string, launcher launchProcess, launcherAgent string, err error) {
	for range launcherAncestryLimit {
		if pid <= 1 {
			break
		}
		p, err := lookupLaunchProcess(ctx, pid)
		if err != nil {
			return child, childAgent, launcher, "", err
		}
		if agent := processAgent(p.Name); agent != "" {
			if childAgent == "" {
				child, childAgent = p, agent
			} else {
				return child, childAgent, p, agent, nil
			}
		}
		pid = p.PPID
	}
	return child, childAgent, launcher, "", nil
}

func processEnv(ctx context.Context, p launchProcess) (map[string]string, error) {
	values := map[string]string{}
	if p.Environ == nil {
		return values, nil
	}
	env, err := p.Environ(ctx)
	if err != nil {
		return values, err
	}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		values[name] = value
	}
	return values, nil
}

// launcherSessionID reads the launcher's ID from the child's starting environment.
func launcherSessionID(env map[string]string, launcher string) (string, error) {
	values := map[string]string{}
	for _, name := range launcherVariables[launcher] {
		values[name] = env[name]
	}
	session, err := gittrailer.Discover(func(name string) string { return values[name] })
	if err != nil || session.Agent != launcher {
		return "", err
	}
	return session.ID, nil
}

// storedSessionID adds the agent's archive prefix to a native ID.
func storedSessionID(agent, id string) (string, error) {
	def, ok := parser.AgentByType(parser.AgentType(agent))
	if !ok {
		return "", fmt.Errorf("unknown agent %q", agent)
	}
	return def.IDPrefix + id, nil
}

type sessionStartCapture struct {
	agenthook.NoopHandler
	input *agenthook.SessionStartInput
}

func (c *sessionStartCapture) SessionStart(
	_ context.Context, input agenthook.SessionStartInput,
) (agenthook.SessionStartOutput, error) {
	c.input = &input
	return agenthook.SessionStartOutput{}, nil
}

// readHookInput returns stdin. A harness closes stdin after writing the
// payload; the deadline covers one that doesn't, and the abandoned read ends
// with the process.
func readHookInput(ctx context.Context, r io.Reader) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, launcherHookInputLimit))
		done <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		return res.data, res.err
	}
}

// launchParent is the Claude Code or Codex session whose command started this
// one, found from the process chain.
type launchParent struct{ childAgent, parentID string }

// findLaunchParent identifies the launcher of a one-shot session. It needs no
// hook input, so it runs while the harness is still writing that input.
func findLaunchParent(ctx context.Context) (launchParent, error) {
	child, childAgent, _, launcher, err := launchAgents(ctx, int32(os.Getppid()))
	if childAgent == "" || !oneShotRun(ctx, child, childAgent) {
		return launchParent{}, err
	}
	env, envErr := processEnv(ctx, child)
	if envErr != nil {
		if launcher != "" {
			return launchParent{}, nil
		}
		return launchParent{}, envErr
	}
	if launcher == "" {
		claude := env["CLAUDE_CODE_SESSION_ID"] != ""
		codex := env["CODEX_THREAD_ID"] != "" || env["CODEX_SESSION_ID"] != ""
		if claude == codex {
			return launchParent{}, nil
		} else if claude {
			launcher = "claude"
		} else {
			launcher = "codex"
		}
	}
	native, err := launcherSessionID(env, launcher)
	if err != nil || native == "" {
		return launchParent{}, err
	}
	parentID := native
	if launcher == "codex" {
		parentID = "codex:" + native
	}
	return launchParent{childAgent: childAgent, parentID: parentID}, nil
}

// record links the session in names to its launcher. It records nothing for
// a session with no agent launcher, and only on startup, so a resume or clear
// cannot restore a link the user removed.
func (p launchParent) record(
	ctx context.Context, cmd *cobra.Command, in *agenthook.SessionStartInput, started time.Time,
) error {
	if p.parentID == "" || in == nil || in.Source != agenthook.SessionSourceStartup || in.AgentID != "" {
		return nil
	}
	childID, err := storedSessionID(p.childAgent, in.SessionID)
	if err != nil {
		return err
	}
	return RecordLaunchParent(ctx, cmd, childID, p.parentID, started)
}

// readSessionStartInput reads and parses the hook input. It returns nil when
// the harness sent none.
func readSessionStartInput(
	ctx context.Context, r io.Reader, agent agenthook.Agent,
) (*agenthook.SessionStartInput, error) {
	data, err := readHookInput(ctx, r)
	if err != nil || len(data) == 0 {
		return nil, err
	}
	capture := &sessionStartCapture{}
	if err := agenthook.Handle(
		ctx, agent, bytes.NewReader(data), io.Discard, capture,
	); err != nil {
		return nil, err
	}
	return capture.input, nil
}

// RecordLaunchParent queues a link when the archive cannot accept it, and
// stops once a parent edit started after the hook did.
func RecordLaunchParent(ctx context.Context, cmd *cobra.Command, childID, parentID string, started time.Time) error {
	cfg, cfgErr := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if cfgErr == nil && cfg.HostedRawMode() {
		return nil
	}
	dataDir := ""
	if cfgErr == nil {
		dataDir = cfg.DataDir
	}
	ctx = service.WithLauncherStart(ctx, started)
	delay := launchParentRetryDelay
	var err error
	for {
		err = writeLaunchParent(ctx, cmd, childID, parentID)
		if err == nil || errors.Is(err, db.ErrSessionExternalParentInvalid) {
			return err
		}
		if errors.Is(err, config.ErrHostedRawMode) {
			return nil
		}
		if errors.Is(err, db.ErrReadOnly) {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errIfSaveFails(dataDir, cfgErr, childID, parentID, started, err)
		case <-timer.C:
		}
		delay = min(2*delay, launchParentRetryMaxDelay)
	}
	return errIfSaveFails(dataDir, cfgErr, childID, parentID, started, err)
}

func writeLaunchParent(ctx context.Context, cmd *cobra.Command, childID, parentID string) error {
	annotator, cleanup, err := resolveLaunchAnnotator(ctx, cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	if _, err := annotator.SetSessionParent(ctx, childID, parentID); err != nil {
		return fmt.Errorf("recording launcher: %w", err)
	}
	return nil
}

func errIfSaveFails(dataDir string, cfgErr error, childID, parentID string, started time.Time, writeErr error) error {
	if cfgErr == nil {
		cfgErr = daemonctl.SavePendingLaunch(dataDir, childID, parentID, started)
	}
	if cfgErr != nil {
		return errors.Join(writeErr, cfgErr)
	}
	return nil
}
