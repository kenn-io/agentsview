package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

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
		setup := agentsetup.NewCommand(agentsetup.Options{
			Agents: agents, CheckOnly: check, SetupCommand: "agentsview agent setup --mcp=false",
			Items: func(agent string) ([]agentsetup.Item, error) { return setupItems(agent, force, false) },
		})
		if err := setup.Flags().Set("json", cmd.Flag("json").Value.String()); err != nil {
			return err
		}
		setup.SetOut(cmd.OutOrStdout())
		setup.SetContext(cmd.Context())
		err := setup.RunE(setup, args)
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
	hooks := setupHooks(agent, sessionStartHookOptions())

	if !withMCP {
		return []agentsetup.Item{skill, hooks}, nil
	}
	mcp := setupMCP(agent)
	installMCP := mcp.Install
	mcp.Install = func(ctx context.Context) error {
		if !force {
			status, err := mcp.Check(ctx)
			if err != nil {
				return err
			}
			plan, err := agentmcp.PlanInstall(agentmcp.Agent(agent), agentmcp.InstallOptions{Name: "agentsview", Server: memoryMCPServer()})
			if err != nil {
				return err
			}
			if status.State != agentsetup.StateMissing && plan.Changed {
				return errors.New(
					"existing agentsview MCP entry differs; rerun with --force")
			}
		}
		return installMCP(ctx)
	}
	return []agentsetup.Item{skill, hooks, mcp}, nil
}

// sessionStartHookOptions registers the command that refreshes memory and
// records which session launched a new one.
func sessionStartHookOptions() agenthook.InstallOptions {
	return agenthook.InstallOptions{
		Executable: sessionStartHookExecutable(),
		Arguments:  []string{"memory", "session-start", "--hook"},
		// The marker leaves out the executable, which may be a path such
		// as C:\Apps\agentsview.exe that "agentsview memory" does not match.
		Marker: "memory session-start --hook",
		Hooks: []agenthook.Hook{{
			Event:   agenthook.EventSessionStart,
			Timeout: 10 * time.Second,
		}},
	}
}

var setupHooks = agentsetup.Hooks

// runningExecutable is os.Executable; tests replace it because the test
// binary is not agentsview.
var runningExecutable = os.Executable

// sessionStartHookExecutable names the agentsview the hook runs. When PATH
// finds this binary, the hook keeps the bare command, so hooks already
// installed stay unchanged. Otherwise the hook names this binary's absolute
// path: an agent cannot run a bare agentsview that is not on its PATH, such
// as one an app manager installed outside PATH on Windows.
func sessionStartHookExecutable() string {
	running, err := runningExecutable()
	if err != nil {
		return "agentsview"
	}
	found, err := exec.LookPath("agentsview")
	if err == nil && sameExecutable(found, running) {
		return "agentsview"
	}
	return running
}

func sameExecutable(a, b string) bool {
	infoA, err := os.Stat(a)
	if err != nil {
		return false
	}
	infoB, err := os.Stat(b)
	return err == nil && os.SameFile(infoA, infoB)
}

func setupMCP(agent string) agentsetup.Item {
	return agentsetup.MCP(agent, "agentsview", memoryMCPServer())
}

func memoryMCPServer() agentmcp.Server {
	return agentmcp.Server{
		Command: "agentsview",
		Args:    []string{"mcp", "--profile", "memory"},
	}
}
