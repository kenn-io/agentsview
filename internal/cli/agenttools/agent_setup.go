package agenttools

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/skills"
)

func NewAgentCommand() *cobra.Command {
	group := &cobra.Command{Use: "agent", Short: "Set up coding agents", Long: "Connect Claude Code and Codex to conversation memory by installing skills, a SessionStart hook, and the agentsview MCP server.", GroupID: cli.GroupMeta}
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
		if err := cli.RejectBlankFilters(cmd, "agent"); err != nil {
			return err
		}
		if mcp {
			return run(cmd, args)
		}
		if printOnly, _ := cmd.Flags().GetBool("print"); printOnly {
			return errors.New("--print requires MCP setup; remove --mcp=false")
		}
		agents, _ := cmd.Flags().GetStringSlice("agent")
		check, _ := cmd.Flags().GetBool("check")
		replace, _ := cmd.Flags().GetBool("replace")
		setup := agentsetup.NewCommand(agentsetup.Options{
			Agents: agents, CheckOnly: check, ReplaceForeign: replace, SetupCommand: "agentsview agent setup --mcp=false",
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
	format := cli.FormatFlag("human")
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
	hooks := withReplaceAdvice(SetupHooks(agent, sessionStartHookOptions()), agent, withMCP)

	if !withMCP {
		return []agentsetup.Item{skill, hooks}, nil
	}
	server := agentsviewMCPServer()
	if agent == "codex" {
		if server.Env, server.EnvVars, err = codexMCPEnv(); err != nil {
			return nil, err
		}
	}
	mcp := agentsetup.MCP(agent, "agentsview", server)
	checkMCP := mcp.Check
	mcp.Check = func(ctx context.Context) (agentsetup.Status, error) {
		status, err := checkMCP(ctx)
		if err != nil || status.State != agentsetup.StateForeign {
			return status, err
		}
		own, err := ownMCPEntry(agentmcp.Agent(agent))
		if err != nil {
			return status, err
		}
		if own.Command != "" {
			status.State = agentsetup.StateOutdated
			status.Reason = "MCP entry needs updating"
			status.NextStep = ""
		} else {
			// This app can replace the entry after an explicit --force.
			status.NextStep = fmt.Sprintf("agentsview agent setup --agent %s --force", agent)
		}
		return status, nil
	}
	mcp = withReplaceAdvice(mcp, agent, withMCP)
	installMCP := mcp.Install
	mcp.Install = func(ctx context.Context) error {
		if force {
			return forceMCP(ctx, agentmcp.Agent(agent), server, installMCP)
		}
		own, err := ownMCPEntry(agentmcp.Agent(agent))
		if err != nil {
			return err
		}
		if own.Command != "" {
			// Record the old registration before moving its executable path
			// or its arguments.
			_, err := agentmcp.Install(agentmcp.Agent(agent), agentmcp.InstallOptions{Name: "agentsview", Server: own})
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
		Executable: HookCommand(os.Executable, exec.LookPath),
		Arguments:  []string{"memory", "session-start", "--hook"},
		// The arguments alone, so the marker matches whatever path names
		// agentsview, including hooks written with the bare name before.
		Marker: "memory session-start --hook",
		// Rewrites a hook written with the bare name, or another path, to the
		// command above. A hook that already matches stays as it is.
		ReplaceMoved:           true,
		AdoptMatchingArguments: true,
		Hooks: []agenthook.Hook{{
			Event:         agenthook.EventSessionStart,
			Timeout:       10 * time.Second,
			StatusMessage: "AgentsView memory",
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

// HookCommand names the agentsview that the session hook runs, always by
// absolute path, since an agent can start with a shorter PATH than setup had,
// where the bare name exits 127. When PATH finds this binary, the command is
// that PATH entry, so a package manager that repoints the link on upgrade
// keeps the hook working.
func HookCommand(running func() (string, error), lookPath func(string) (string, error)) string {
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

var SetupHooks = agentsetup.Hooks

// setupMCPArgs lists the arguments of every MCP entry setup has written. The
// first is what setup writes now: the full tool set, since Claude Code and
// Codex load tool definitions on demand. The second is the memory profile that
// earlier releases wrote. Setup treats an entry with either as its own and
// moves it to the first.
var setupMCPArgs = [][]string{{"mcp"}, {"mcp", "--profile", "memory"}}

func agentsviewMCPServer() agentmcp.Server {
	return agentsviewMCPServerRunning(agentsviewCommand(os.Executable, exec.LookPath))
}

// Codex can start with a different server or database than setup did.
// Include connection and embedding settings even when they're unset at setup.
var codexConnectionVars = []string{
	"AGENTSVIEW_MEMORY_SERVER", "AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE",
	"AGENTSVIEW_REMOTE_URL", "AGENTSVIEW_REMOTE_TOKEN_FILE", "AGENTSVIEW_SERVER_TOKEN",
	"AGENTSVIEW_MEMORY_PG", "AGENTSVIEW_PG_URL", "AGENTSVIEW_PG_SCHEMA", "AGENTSVIEW_PG_ALLOW_INSECURE",
	"AGENTSVIEW_MODE", "AGENTSVIEW_AUTH_TOKEN", "AGENTSVIEW_AUTH_TOKEN_FILE",
	"AGENTSVIEW_SIGNING_URL", "AGENTSVIEW_SIGNING_KEY_ID", "AGENTSVIEW_SIGNING_KEY_FILE",
	"AGENTSVIEW_EMBEDDINGS_ENDPOINT", "AGENTSVIEW_EMBEDDINGS_API_KEY",
	"AGENTSVIEW_EMBEDDINGS_API_KEY_FILE", "AGENTSVIEW_EMBEDDINGS_BATCH_SIZE",
	"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE", "PGTARGETSESSIONATTRS",
	"PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY", "PGSSLROOTCERT", "PGSSLPASSWORD",
	"PGSSLCERTMODE", "PGSSLSNI", "PGSSLNEGOTIATION", "PGCHANNELBINDING", "PGREQUIREAUTH",
	"PGAPPNAME", "PGCONNECT_TIMEOUT", "PGTZ", "PGOPTIONS", "PGMINPROTOCOLVERSION", "PGMAXPROTOCOLVERSION",
}

var codexPGEnvName = regexp.MustCompile(`^PG_[A-Za-z0-9_]*$`)

// codexMCPEnv returns what the Codex entry needs to read the archive this shell
// reads, since Codex starts MCP servers with a short list of variables. It
// saves the data folder by path and connection settings by name only.
func codexMCPEnv() (map[string]string, []string, error) {
	names := slices.Clone(codexConnectionVars)
	for _, item := range os.Environ() {
		name, value, _ := strings.Cut(item, "=")
		if value != "" && codexPGEnvName.MatchString(name) {
			names = append(names, name)
		}
	}
	if os.Getenv("AGENTSVIEW_DATA_DIR") == "" && os.Getenv("AGENT_VIEWER_DATA_DIR") == "" {
		return nil, names, nil
	}
	dir, err := config.ResolveDataDir()
	if err == nil {
		dir, err = filepath.Abs(dir)
	}
	return map[string]string{"AGENTSVIEW_DATA_DIR": dir}, names, err
}

func agentsviewMCPServerRunning(command string) agentmcp.Server {
	return agentmcp.Server{Command: command, Args: slices.Clone(setupMCPArgs[0])}
}

// forceMCP takes over a different agentsview entry. An entry with arguments
// setup wrote is recorded as ours first, so the update keeps the settings the
// user added to it. Any other entry is replaced.
func forceMCP(ctx context.Context, agent agentmcp.Agent, server agentmcp.Server, install func(context.Context) error) error {
	if own := setupMCPEntry(agent); own.Command != "" {
		_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "agentsview", Server: own})
		if err == nil {
			return install(ctx)
		}
		if !errors.Is(err, agentmcp.ErrForeignServer) {
			return err
		}
	}
	_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "agentsview", Server: server, ReplaceForeign: true})
	return err
}

// setupMCPEntry returns the agentsview MCP entry when its arguments are ones
// setup wrote, whatever command runs it, and the zero Server otherwise.
func setupMCPEntry(agent agentmcp.Agent) agentmcp.Server {
	path, err := agentmcp.ConfigPath(agent)
	if err != nil {
		return agentmcp.Server{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return agentmcp.Server{}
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
	if err != nil || !slices.ContainsFunc(setupMCPArgs, func(args []string) bool { return slices.Equal(entry.Args, args) }) {
		return agentmcp.Server{}
	}
	return agentmcp.Server{Command: entry.Command, Args: entry.Args}
}

// ownMCPEntry returns the existing agentsview MCP entry when setup wrote it:
// arguments setup writes now or wrote before, run by the bare name, as earlier
// releases wrote it, or by this binary's path. Setup may move such an entry to
// the current registration without --force. It returns the zero Server
// otherwise.
func ownMCPEntry(agent agentmcp.Agent) (agentmcp.Server, error) {
	commands := []string{"agentsview"}
	if self, err := os.Executable(); err == nil {
		if self, err = filepath.Abs(self); err == nil {
			commands = append(commands, self)
		}
	}
	for _, command := range commands {
		for _, args := range setupMCPArgs {
			server := agentmcp.Server{Command: command, Args: slices.Clone(args)}
			plan, err := agentmcp.PlanInstall(agent, agentmcp.InstallOptions{
				Name: "agentsview", Server: server,
			})
			if errors.Is(err, agentmcp.ErrForeignServer) {
				continue
			}
			if err != nil {
				return agentmcp.Server{}, err
			}
			if !plan.Changed {
				return server, nil
			}
		}
	}
	return agentmcp.Server{}, nil
}
