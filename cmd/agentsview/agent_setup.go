package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/agentsview/internal/skills"
)

func newAgentCommand() *cobra.Command {
	group := &cobra.Command{Use: "agent", Short: "Set up coding agents", Long: "Connect Claude Code and Codex to conversation memory by installing skills, a SessionStart hook, and the agentsview MCP server.", GroupID: groupMeta}
	var force bool
	mcp := true
	cmd := agentsetup.NewCommand(agentsetup.Options{
		SetupCommand: "agentsview agent setup",
		Items: func(agent string) ([]agentsetup.Item, error) {
			return setupItems(agent, force, true)
		},
	})
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if mcp {
			return run(cmd, args)
		}
		if printOnly, _ := cmd.Flags().GetBool("print"); printOnly {
			return errors.New("--print requires MCP setup; remove --mcp=false")
		}
		agents, _ := cmd.Flags().GetStringSlice("agent")
		check, _ := cmd.Flags().GetBool("check")
		replace, err := cmd.Flags().GetBool("replace")
		if err != nil {
			return fmt.Errorf("read --replace: %w", err)
		}
		setup := agentsetup.NewCommand(agentsetup.Options{
			Agents: agents, CheckOnly: check, ReplaceForeign: replace, SetupCommand: "agentsview agent setup --mcp=false",
			Items: func(agent string) ([]agentsetup.Item, error) { return setupItems(agent, force, false) },
		})
		if err := setup.Flags().Set("json", cmd.Flag("json").Value.String()); err != nil {
			return err
		}
		setup.SetOut(cmd.OutOrStdout())
		setup.SetContext(cmd.Context())
		err = setup.RunE(setup, args)
		cmd.SilenceUsage, cmd.SilenceErrors = setup.SilenceUsage, setup.SilenceErrors
		return err
	}
	format := formatFlag("human")
	cmd.Flags().Var(&format, "format", "Output format: human or json")
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if format == "json" {
			return cmd.Flags().Set("json", "true")
		}
		return nil
	}
	cmd.Flags().BoolVar(&mcp, "mcp", true, "Register and check the MCP server")
	cmd.Flags().BoolVar(&force, "force", false,
		"Overwrite edited skills and a different MCP entry")
	group.AddCommand(cmd)
	return group
}

func setupItems(agent string, force, withMCP bool) ([]agentsetup.Item, error) {
	var harness skills.Harness
	switch agent {
	case "claude":
		harness = skills.HarnessClaude
	case "codex":
		harness = skills.HarnessAgents
	default:
		return nil, errors.New("agent setup supports Claude Code and Codex")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("resolve home directory")
	}
	remote, err := skillRemoteFromEnv()
	if err != nil {
		return nil, err
	}
	skillRemote := skillRemoteSource{env: remote}
	checkSkills := func(context.Context) (agentsetup.Status, error) {
		rows, err := listSkillRows(
			home, false, []skills.Harness{harness}, skillRemote)
		if err != nil {
			//nolint:nilerr // The failed status is included in the setup report.
			return agentsetup.Status{
				State:  agentsetup.StateFailed,
				Reason: "Unable to read skill files",
			}, nil
		}
		state := agentsetup.StateOK
		for _, row := range rows {
			switch row.State {
			case "missing":
				state = agentsetup.StateMissing
			case "stale":
				if state == agentsetup.StateOK {
					state = agentsetup.StateOutdated
				}
			case "modified", "foreign":
				next := fmt.Sprintf("agentsview agent setup --agent %s --force", agent)
				if !withMCP {
					next = fmt.Sprintf("agentsview agent setup --mcp=false --agent %s --force", agent)
				}
				return agentsetup.Status{
					State:    agentsetup.StateModified,
					Reason:   "skill files were edited",
					NextStep: next,
				}, nil
			}
		}
		return agentsetup.Status{State: state}, nil
	}
	skill := agentsetup.Item{
		Name:  "skill",
		Check: checkSkills,
		Install: func(context.Context) error {
			err := runSkillsInstall(io.Discard, []skills.Harness{harness}, home, force, skillRemote)
			if _, refused := errors.AsType[skillInstallRefusalError](err); refused && !withMCP {
				return errors.New("skill files were edited")
			}
			return err
		},
	}
	hooks := withReplaceAdvice(setupHooks(agent, sessionStartHookOptions()), agent, withMCP)

	if !withMCP {
		return []agentsetup.Item{skill, hooks}, nil
	}
	mcp := withReplaceAdvice(setupMCP(agent), agent, withMCP)
	checkMCP := mcp.Check
	mcp.Check = func(ctx context.Context) (agentsetup.Status, error) {
		status, err := checkMCP(ctx)
		if err != nil || status.State != agentsetup.StateForeign {
			return status, err
		}
		command, err := ownMCPEntry(agentmcp.Agent(agent))
		if err != nil {
			return status, err
		}
		if command != "" {
			status.State = agentsetup.StateOutdated
			status.Reason = "MCP command needs updating"
			status.NextStep = ""
		} else {
			// This app can replace the entry after an explicit --force.
			status.NextStep = fmt.Sprintf("agentsview agent setup --agent %s --force", agent)
		}
		return status, nil
	}
	installMCP := mcp.Install
	mcp.Install = func(ctx context.Context) error {
		if force {
			return forceMCP(ctx, agentmcp.Agent(agent), installMCP)
		}
		command, err := ownMCPEntry(agentmcp.Agent(agent))
		if err != nil {
			return err
		}
		if command != "" {
			// Record the old registration before moving its executable path.
			_, err := agentmcp.Install(agentmcp.Agent(agent), agentmcp.InstallOptions{Name: "agentsview", Server: memoryMCPServerRunning(command)})
			if err != nil {
				return err
			}
		}
		return installMCP(ctx)
	}
	return []agentsetup.Item{skill, hooks, mcp}, nil
}

func withReplaceAdvice(item agentsetup.Item, agent string, withMCP bool) agentsetup.Item {
	check := item.Check
	item.Check = func(ctx context.Context) (agentsetup.Status, error) {
		status, err := check(ctx)
		if err == nil && status.State == agentsetup.StateForeign {
			command := "agentsview agent setup --agent " + agent + " --replace"
			targets := "hooks and MCP entries"
			if !withMCP {
				command += " --mcp=false"
				targets = "hooks"
			}
			status.NextStep += "; or run " + command + " to replace all foreign " + targets + " for this agent"
		}
		return status, err
	}
	return item
}

// sessionStartHookOptions registers the command that refreshes memory and
// records which session launched a new one.
func sessionStartHookOptions() agenthook.InstallOptions {
	return agenthook.InstallOptions{
		Executable: hookCommand(os.Executable, exec.LookPath),
		Arguments:  []string{"memory", "session-start", "--hook"},
		// The arguments alone, so the marker matches whatever path names
		// agentsview, including hooks written with the bare name before.
		Marker: "memory session-start --hook",
		// Rewrites a hook written with the bare name, or another path, to the
		// command above. A hook that already matches stays as it is.
		ReplaceMoved:           true,
		AdoptMatchingArguments: true,
		Hooks: []agenthook.Hook{{
			Event:   agenthook.EventSessionStart,
			Timeout: 10 * time.Second,
		}},
	}
}

// agentsviewCommand names the agentsview that a hook or MCP server runs. The
// bare name works only when PATH finds this same binary. An app manager can
// install agentsview in a folder that isn't on PATH, where a bare name leaves
// the agent unable to start it, so the command names this binary's path
// instead.
func agentsviewCommand(running func() (string, error), lookPath func(string) (string, error)) string {
	self, err := running()
	if err != nil {
		return "agentsview"
	}
	if self, err = filepath.Abs(self); err != nil {
		return "agentsview"
	}
	if found, err := lookPath("agentsview"); err == nil && sameFile(found, self) {
		return "agentsview"
	}
	return self
}

// hookCommand names the agentsview that the session hook runs, always by
// absolute path, since an agent can start with a shorter PATH than setup had,
// where the bare name exits 127. When PATH finds this binary, the command is
// that PATH entry, so a package manager that repoints the link on upgrade
// keeps the hook working.
func hookCommand(running func() (string, error), lookPath func(string) (string, error)) string {
	command := agentsviewCommand(running, lookPath)
	if command != "agentsview" {
		return command
	}
	if found, err := lookPath("agentsview"); err == nil {
		if found, err = filepath.Abs(found); err == nil {
			return found
		}
	}
	return command
}

// sameFile follows symlinks, so a PATH entry linked to this binary counts.
func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

var setupHooks = agentsetup.Hooks

func setupMCP(agent string) agentsetup.Item {
	return agentsetup.MCP(agent, "agentsview", memoryMCPServer())
}

func memoryMCPServer() agentmcp.Server {
	return memoryMCPServerRunning(agentsviewCommand(os.Executable, exec.LookPath))
}

func memoryMCPServerRunning(command string) agentmcp.Server {
	return agentmcp.Server{
		Command: command,
		Args:    []string{"mcp", "--profile", "memory"},
	}
}

// forceMCP takes over a different agentsview entry. An entry that runs the
// memory server is recorded as ours first, so the update keeps the settings the
// user added to it. Any other entry is replaced.
func forceMCP(ctx context.Context, agent agentmcp.Agent, install func(context.Context) error) error {
	if command := memoryMCPCommand(agent); command != "" {
		_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "agentsview", Server: memoryMCPServerRunning(command)})
		if err == nil {
			return install(ctx)
		}
		if !errors.Is(err, agentmcp.ErrForeignServer) {
			return err
		}
	}
	_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "agentsview", Server: memoryMCPServer(), ReplaceForeign: true})
	return err
}

// memoryMCPCommand returns the command of the agentsview MCP entry when it
// runs the memory server, and an empty string otherwise.
func memoryMCPCommand(agent agentmcp.Agent) string {
	path, err := agentmcp.ConfigPath(agent)
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var config struct {
		Servers map[string]struct {
			Command string   `json:"command" toml:"command"`
			Args    []string `json:"args" toml:"args"`
		} `json:"mcpServers" toml:"mcp_servers"`
	}
	if agent == agentmcp.AgentClaude {
		err = json.Unmarshal(data, &config)
	} else {
		err = toml.Unmarshal(data, &config)
	}
	entry := config.Servers["agentsview"]
	if err != nil || !slices.Equal(entry.Args, memoryMCPServerRunning("").Args) {
		return ""
	}
	return entry.Command
}

// ownMCPEntry reports whether the existing agentsview MCP entry is one that
// setup wrote: the memory server run by the bare name, as earlier releases
// wrote it, or by this binary's path. Setup may move such an entry between
// the two without --force.
func ownMCPEntry(agent agentmcp.Agent) (string, error) {
	commands := []string{"agentsview"}
	if self, err := os.Executable(); err == nil {
		if self, err = filepath.Abs(self); err == nil {
			commands = append(commands, self)
		}
	}
	for _, command := range commands {
		plan, err := agentmcp.PlanInstall(agent, agentmcp.InstallOptions{
			Name: "agentsview", Server: memoryMCPServerRunning(command),
		})
		if errors.Is(err, agentmcp.ErrForeignServer) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !plan.Changed {
			return command, nil
		}
	}
	return "", nil
}
