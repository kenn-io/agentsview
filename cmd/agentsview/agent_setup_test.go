package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/agentsview/internal/skills"
)

func TestAgentSetupReplacesExistingMCP(t *testing.T) {
	for _, tc := range []struct {
		agent, config, content string
	}{
		{
			agent:   "claude",
			config:  ".claude.json",
			content: `{"mcpServers":{"agentsview":{"command":"custom-command","args":["serve"]}}}`,
		},
		{
			agent:   "codex",
			config:  ".codex/config.toml",
			content: "[mcp_servers.agentsview]\ncommand = 'custom-command'\nargs = ['serve']\n",
		},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, tc.agent, "")
			t.Setenv("AGENTSVIEW_DATA_DIR", home)
			path := filepath.Join(home, tc.config)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))

			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", tc.agent)
			require.Error(t, err, out)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.content, string(got))

			out, err = executeCommand(
				newRootCommand(), "agent", "setup", "--agent", tc.agent, "--force")
			require.NoError(t, err, out)
			self, err := os.Executable()
			require.NoError(t, err)
			self, err = filepath.Abs(self)
			require.NoError(t, err)
			want := mcpEntry{Command: self, Args: []string{"mcp"}}
			if tc.agent == "codex" {
				want.Env = map[string]string{"AGENTSVIEW_DATA_DIR": home}
			}
			require.Equal(t, want, readMCPEntry(t, tc.agent, path))
		})
	}
}

type mcpEntry struct {
	Command string            `json:"command" toml:"command"`
	Args    []string          `json:"args" toml:"args"`
	Env     map[string]string `json:"env" toml:"env"`
}

// bare is the entry setup writes now when PATH finds agentsview, and legacy is
// the memory-profile entry earlier releases wrote.
var mcpConfigs = []struct{ agent, config, bare, legacy, foreign string }{
	{
		agent:   "claude",
		config:  ".claude.json",
		bare:    `{"mcpServers":{"agentsview":{"type":"stdio","command":"agentsview","args":["mcp"]}}}`,
		legacy:  `{"mcpServers":{"agentsview":{"type":"stdio","command":"agentsview","args":["mcp","--profile","memory"]}}}`,
		foreign: `{"mcpServers":{"agentsview":{"type":"stdio","command":"custom-command","args":["mcp"]}}}`,
	},
	{
		agent:   "codex",
		config:  ".codex/config.toml",
		bare:    "[mcp_servers.agentsview]\ncommand = 'agentsview'\nargs = ['mcp']\n",
		legacy:  "[mcp_servers.agentsview]\ncommand = 'agentsview'\nargs = ['mcp', '--profile', 'memory']\n",
		foreign: "[mcp_servers.agentsview]\ncommand = 'custom-command'\nargs = ['mcp']\n",
	},
}

func readMCPEntry(t *testing.T, agent, path string) mcpEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var config struct {
		Servers map[string]mcpEntry `json:"mcpServers" toml:"mcp_servers"`
	}
	if agent == "claude" {
		require.NoError(t, json.Unmarshal(data, &config), string(data))
	} else {
		require.NoError(t, toml.Unmarshal(data, &config), string(data))
	}
	require.Contains(t, config.Servers, "agentsview", string(data))
	return config.Servers["agentsview"]
}

func requireMCPCheckOK(t *testing.T, agent string) {
	t.Helper()
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", agent, "--check", "--json")
	var report struct {
		Rows []struct {
			Piece  string `json:"piece"`
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	found := false
	for _, row := range report.Rows {
		if row.Piece == "mcp agentsview" {
			found = true
			require.Equal(t, "ok", row.State, row.Reason)
		}
	}
	require.True(t, found, out)
	require.NoError(t, err, out)
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// putSelfOnPath makes PATH find the running binary as agentsview.
func putSelfOnPath(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	link := filepath.Join(os.Getenv("PATH"), "agentsview"+exeSuffix())
	if err := os.Symlink(self, link); err != nil {
		if err := os.Link(self, link); err != nil {
			t.Skipf("cannot link the test binary onto PATH: %v", err)
		}
	}
}

func TestAgentSetupRegistersMCPWithReachableCommand(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	self, err = filepath.Abs(self)
	require.NoError(t, err)
	fullArgs := []string{"mcp"}
	for _, config := range mcpConfigs {
		for _, tc := range []struct {
			name     string
			existing string
			onPath   bool
			want     string
		}{
			{name: "new entry off PATH", want: self},
			{name: "new entry on PATH", onPath: true, want: "agentsview"},
			{name: "bare entry off PATH", existing: config.bare, want: self},
			{name: "bare entry on PATH", existing: config.bare, onPath: true, want: "agentsview"},
			{name: "legacy memory entry off PATH", existing: config.legacy, want: self},
			{name: "legacy memory entry on PATH", existing: config.legacy, onPath: true, want: "agentsview"},
		} {
			t.Run(config.agent+" "+tc.name, func(t *testing.T) {
				home := t.TempDir()
				setDoctorMemoryTestEnvironment(t, home)
				fakeAgent(t, config.agent, "")
				if tc.onPath {
					putSelfOnPath(t)
				}
				path := filepath.Join(home, config.config)
				if tc.existing != "" {
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
					require.NoError(t, os.WriteFile(path, []byte(tc.existing), 0o600))
				}

				out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", config.agent)
				require.NoError(t, err, out)
				got := readMCPEntry(t, config.agent, path)
				require.Equal(t, mcpEntry{Command: tc.want, Args: fullArgs}, got)
				if tc.existing == config.bare && tc.onPath && config.agent == "claude" {
					data, err := os.ReadFile(path)
					require.NoError(t, err)
					require.Equal(t, tc.existing, string(data), "setup rewrote an entry PATH already reaches")
				}
				requireMCPCheckOK(t, config.agent)
			})
		}
	}
}

func TestAgentSetupMovesItsOwnPathEntryToBareName(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	self, err = filepath.Abs(self)
	require.NoError(t, err)
	for _, config := range mcpConfigs {
		t.Run(config.agent, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, config.agent, "")
			path := filepath.Join(home, config.config)
			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", config.agent)
			require.NoError(t, err, out)
			require.Equal(t, self, readMCPEntry(t, config.agent, path).Command)

			// The user later puts this binary on PATH.
			putSelfOnPath(t)
			out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", config.agent)
			require.NoError(t, err, out)
			require.Equal(t, "agentsview", readMCPEntry(t, config.agent, path).Command)
			requireMCPCheckOK(t, config.agent)
		})
	}
}

func TestAgentSetupMovesRecordedMCPFromOldPath(t *testing.T) {
	for _, config := range mcpConfigs {
		t.Run(config.agent, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, config.agent, "")
			path := filepath.Join(home, config.config)
			old := filepath.Join(home, "old-install", "agentsview"+exeSuffix())
			// An earlier release recorded its memory-profile entry at an old path.
			_, err := agentmcp.Install(agentmcp.Agent(config.agent), agentmcp.InstallOptions{Name: "agentsview", Server: agentmcp.Server{Command: old, Args: []string{"mcp", "--profile", "memory"}}})
			require.NoError(t, err)

			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", config.agent)
			require.NoError(t, err, out)
			self, err := os.Executable()
			require.NoError(t, err)
			require.Equal(t, mcpEntry{Command: self, Args: []string{"mcp"}}, readMCPEntry(t, config.agent, path))
			requireMCPCheckOK(t, config.agent)
		})
	}
}

func TestAgentSetupRefusesForeignMCPUntilReplaced(t *testing.T) {
	for _, config := range mcpConfigs {
		for _, tc := range []struct {
			recorded bool
			force    bool
		}{{}, {force: true}, {recorded: true, force: true}} {
			t.Run(fmt.Sprintf("%s recorded=%t force=%t", config.agent, tc.recorded, tc.force), func(t *testing.T) {
				home := t.TempDir()
				setDoctorMemoryTestEnvironment(t, home)
				fakeAgent(t, config.agent, "")
				path := filepath.Join(home, config.config)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				if tc.recorded {
					_, err := agentmcp.Install(agentmcp.Agent(config.agent), agentmcp.InstallOptions{Name: "agentsview", Server: agentsviewMCPServerRunning("previous-command")})
					require.NoError(t, err)
				}
				require.NoError(t, os.WriteFile(path, []byte(config.foreign), 0o600))

				out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", config.agent, "--json")
				require.Error(t, err, out)
				var report struct {
					Rows []struct {
						Piece    string `json:"piece"`
						NextStep string `json:"next_step"`
					} `json:"rows"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &report))
				var next string
				for _, row := range report.Rows {
					if row.Piece == "mcp agentsview" {
						next = row.NextStep
					}
				}
				_, command, _ := strings.Cut(next, "or run ")
				command, _, _ = strings.Cut(command, " to replace")
				args := strings.Fields(command)
				require.Greater(t, len(args), 1, out)
				require.Equal(t, "agentsview", args[0])
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, config.foreign, string(data))
				if tc.force {
					args = []string{"agent", "setup", "--agent", config.agent, "--force"}
				} else {
					args = args[1:]
				}
				out, err = executeCommand(newRootCommand(), args...)
				require.NoError(t, err, out)
				requireMCPCheckOK(t, config.agent)
			})
		}
	}
}

func TestAgentSetupFormatJSON(t *testing.T) {
	setDoctorMemoryTestEnvironment(t, t.TempDir())
	fakeAgent(t, "claude", "")
	out, _ := executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude", "--check", "--format", "json")
	var report struct {
		Rows []json.RawMessage `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	require.NotEmpty(t, report.Rows)
}

func TestAgentSetupMCPDataDir(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	fakeAgent(t, "codex", "")
	t.Chdir(home)
	path := filepath.Join(home, ".codex", "config.toml")
	setup := func(flags ...string) string {
		t.Helper()
		out, err := executeCommand(newRootCommand(), append([]string{"agent", "setup", "--agent", "codex"}, flags...)...)
		require.NoError(t, err, out)
		return out
	}
	setup()
	require.Empty(t, readMCPEntry(t, "codex", path).Env)

	t.Setenv("AGENT_VIEWER_DATA_DIR", "~/archive")
	server, err := agentsviewMCPServer("codex")
	require.NoError(t, err)
	for _, name := range server.EnvVars {
		restoreUnsetEnv(t, name)
	}
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex", "--check", "--json")
	require.Error(t, err, out)
	require.Contains(t, out, "outdated")
	archive := filepath.Join(home, "archive")
	require.Contains(t, setup("--print"), "AGENTSVIEW_DATA_DIR="+archive)
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "example-secret")
	printed := setup("--print")
	require.Contains(t, printed, "# codex mcp add cannot forward AGENTSVIEW_SERVER_TOKEN")
	require.Contains(t, printed, "agentsview agent setup --agent codex")
	require.NotContains(t, printed, "example-secret")
	require.Empty(t, readMCPEntry(t, "codex", path).Env)
	setup()
	require.Equal(t, map[string]string{"AGENTSVIEW_DATA_DIR": archive}, readMCPEntry(t, "codex", path).Env)
	requireMCPCheckOK(t, "codex")

	t.Setenv("AGENTSVIEW_DATA_DIR", "moved")
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex", "--check", "--json")
	require.Error(t, err, out)
	require.Contains(t, out, "outdated")
	setup()
	moved, err := filepath.Abs("moved")
	require.NoError(t, err)
	want := map[string]string{"AGENTSVIEW_DATA_DIR": moved}
	require.Equal(t, want, readMCPEntry(t, "codex", path).Env)
	t.Setenv("AGENTSVIEW_DATA_DIR", "")
	t.Setenv("AGENT_VIEWER_DATA_DIR", "")
	setup()
	require.Equal(t, want, readMCPEntry(t, "codex", path).Env)
}

func TestAgentSetupForwardsPGURLVariables(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		want         []string
	}{
		{
			name:   "legacy",
			config: "[pg]\nurl = 'postgres://${PG_USER}:${PG_PASSWORD}@db.example.com/archive'\n",
			want:   []string{"PG_USER", "PG_PASSWORD"},
		},
		{
			name: "named",
			config: "default_pg = 'work'\n[pg.work]\nurl = 'postgres://${WORK_USER}:${PGPASSWORD}@db.example.com/work'\n" +
				"[pg.home]\nurl = '$HOME_PG_URL'\n",
			want: []string{"WORK_USER", "HOME_PG_URL"},
		},
		{name: "unloadable", config: "[pg\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, "codex", "")
			t.Setenv("AGENTSVIEW_DATA_DIR", home)
			for _, name := range tc.want {
				if name != "PGPASSWORD" {
					t.Setenv(name, "example-secret")
				}
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0o600))

			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex")
			require.NoError(t, err, out)
			got, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
			require.NoError(t, err)
			require.NotContains(t, string(got), "example-secret")
			var saved struct {
				Servers map[string]struct {
					EnvVars []string `toml:"env_vars"`
				} `toml:"mcp_servers"`
			}
			require.NoError(t, toml.Unmarshal(got, &saved))
			names := saved.Servers["agentsview"].EnvVars
			require.Subset(t, names, tc.want)
			require.Contains(t, names, "PGPASSWORD")
			unique := slices.Clone(names)
			slices.Sort(unique)
			require.Len(t, slices.Compact(unique), len(names))
		})
	}
}

func TestAgentSetupPreservesCodexOptions(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	fakeAgent(t, "codex", "")
	putSelfOnPath(t)
	path := filepath.Join(home, ".codex", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	config := "[mcp_servers.agentsview]\ncommand = 'agentsview'\nargs = ['mcp']\nenabled_tools = ['get_memory_status']\nenv_vars = ['CUSTOM_VAR']\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "example-secret")
	t.Setenv("AGENTSVIEW_AUTH_TOKEN", "example-secret-auth")
	t.Setenv("PGPASSWORD", "example-secret-password")
	t.Setenv("AGENTSVIEW_PG_URL", "$WORK_PG_URL")
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex")
	require.NoError(t, err, out)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(got), "example-secret")
	var saved struct {
		Servers map[string]struct {
			EnvVars []string `toml:"env_vars"`
			Tools   []string `toml:"enabled_tools"`
		} `toml:"mcp_servers"`
	}
	require.NoError(t, toml.Unmarshal(got, &saved))
	entry := saved.Servers["agentsview"]
	require.Equal(t, []string{"get_memory_status"}, entry.Tools)
	require.ElementsMatch(t, []string{
		"CUSTOM_VAR", "AGENTSVIEW_MEMORY_SERVER", "AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE",
		"AGENTSVIEW_REMOTE_URL", "AGENTSVIEW_REMOTE_TOKEN_FILE", "AGENTSVIEW_SERVER_TOKEN",
		"AGENTSVIEW_MEMORY_PG", "AGENTSVIEW_PG_URL", "WORK_PG_URL", "AGENTSVIEW_PG_SCHEMA",
		"AGENTSVIEW_MODE", "AGENTSVIEW_AUTH_TOKEN", "AGENTSVIEW_AUTH_TOKEN_FILE",
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE", "PGTARGETSESSIONATTRS",
		"PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY", "PGSSLROOTCERT", "PGSSLPASSWORD",
	}, entry.EnvVars)
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex")
	require.NoError(t, err, out)
	again, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, got, again)
}

func TestAgentSetupMovesLegacyMCPAndPreservesOptions(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	fakeAgent(t, "codex", "")
	path := filepath.Join(home, ".codex", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	config := "[mcp_servers.agentsview]\ncommand = 'agentsview'\nargs = ['mcp', '--profile', 'memory']\nenabled_tools = ['get_memory_status']\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex", "--check", "--json")
	require.Error(t, err, out)
	require.Contains(t, out, "outdated")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, config, string(data))
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex")
	require.NoError(t, err, out)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "enabled_tools")
	require.Equal(t, []string{"mcp"}, readMCPEntry(t, "codex", path).Args)
	requireMCPCheckOK(t, "codex")
}

func TestAgentSetupForcePreservesOptionsAtOldAbsolutePath(t *testing.T) {
	for _, config := range mcpConfigs {
		t.Run(config.agent, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, config.agent, "")
			path := filepath.Join(home, config.config)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			old := filepath.Join(home, "old-install", "agentsview"+exeSuffix())
			content := fmt.Sprintf("[mcp_servers.agentsview]\ncommand = %q\nargs = ['mcp', '--profile', 'memory']\nenabled_tools = ['get_memory_status']\nstartup_timeout_sec = 45\n", old)
			if config.agent == "claude" {
				data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"agentsview": map[string]any{"type": "stdio", "command": old, "args": []string{"mcp", "--profile", "memory"}, "env": map[string]string{"CUSTOM": "example"}}}})
				require.NoError(t, err)
				content = string(data)
			}
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", config.agent, "--force")
			require.NoError(t, err, out)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var result struct {
				Servers map[string]struct {
					Command           string            `json:"command" toml:"command"`
					Args              []string          `json:"args" toml:"args"`
					Env               map[string]string `json:"env" toml:"env"`
					EnabledTools      []string          `json:"enabled_tools" toml:"enabled_tools"`
					StartupTimeoutSec int               `json:"startup_timeout_sec" toml:"startup_timeout_sec"`
				} `json:"mcpServers" toml:"mcp_servers"`
			}
			if config.agent == "claude" {
				require.NoError(t, json.Unmarshal(data, &result))
			} else {
				require.NoError(t, toml.Unmarshal(data, &result))
			}
			entry := result.Servers["agentsview"]
			self, err := os.Executable()
			require.NoError(t, err)
			require.Equal(t, self, entry.Command)
			require.Equal(t, []string{"mcp"}, entry.Args)
			if config.agent == "claude" {
				require.Equal(t, map[string]string{"CUSTOM": "example"}, entry.Env)
			} else {
				require.Equal(t, []string{"get_memory_status"}, entry.EnabledTools)
				require.Equal(t, 45, entry.StartupTimeoutSec)
			}
		})
	}
}

func TestAgentSetupUpdatesOrProtectsSkillChanges(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stale           bool
		modified        bool
		unreadableCodex bool
	}{
		{name: "stale", stale: true},
		{name: "modified", modified: true},
		{name: "unreadable codex artifact", unreadableCodex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, "claude", "")
			out, err := executeCommand(
				newRootCommand(), "skills", "install", "--harness", "claude")
			require.NoError(t, err, out)
			path := filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
			if tc.stale {
				require.NoError(t, os.WriteFile(path, []byte(staleClaudeContent()), 0o600))
			}
			if tc.modified {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				got = append(got, []byte("\ncustom edit\n")...)
				require.NoError(t, os.WriteFile(path, got, 0o600))
			}
			if tc.unreadableCodex {
				codexSkill := filepath.Join(skills.TargetDir(skills.HarnessAgents, home), skillFileName)
				require.NoError(t, os.MkdirAll(filepath.Dir(codexSkill), 0o700))
				require.NoError(t, os.Mkdir(codexSkill, 0o700))
			}

			out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude")
			if tc.modified {
				require.Error(t, err, out)
				got, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				require.Contains(t, string(got), "custom edit")
				out, err = executeCommand(
					newRootCommand(), "agent", "setup", "--agent", "claude", "--force")
			}
			require.NoError(t, err, out)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, freshClaudeSkill(t).Content, string(got))
		})
	}
}

func TestAgentSetupSkillRepairPreservesOtherAgent(t *testing.T) {
	for _, withMCP := range []bool{true, false} {
		t.Run(fmt.Sprintf("mcp=%t", withMCP), func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			fakeAgent(t, "claude", "")
			fakeAgent(t, "codex", "")
			codexConfig := filepath.Join(home, ".codex", "config.toml")
			original := "[mcp_servers.agentsview]\ncommand = 'custom-codex'\nargs = ['serve']\n"
			require.NoError(t, os.MkdirAll(filepath.Dir(codexConfig), 0o700))
			require.NoError(t, os.WriteFile(codexConfig, []byte(original), 0o600))
			out, err := executeCommand(newRootCommand(), "skills", "install", "--harness", "claude")
			require.NoError(t, err, out)
			skill := filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
			data, err := os.ReadFile(skill)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(skill, append(data, []byte("\ncustom edit\n")...), 0o600))

			args := []string{"agent", "setup", "--agent", "claude", "--check", "--json"}
			if !withMCP {
				args = append(args, "--mcp=false")
			}
			out, err = executeCommand(newRootCommand(), args...)
			require.Error(t, err)
			var report struct {
				Rows []struct {
					Piece    string `json:"piece"`
					NextStep string `json:"next_step"`
				} `json:"rows"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &report), out)
			require.NotEmpty(t, report.Rows)
			require.Equal(t, "skill", report.Rows[0].Piece)
			repair := strings.Fields(report.Rows[0].NextStep)
			require.NotEmpty(t, repair)
			require.Equal(t, "agentsview", repair[0])
			if !withMCP {
				require.Contains(t, repair, "--mcp=false")
			}
			out, err = executeCommand(newRootCommand(), repair[1:]...)
			require.NoError(t, err, out)
			data, err = os.ReadFile(skill)
			require.NoError(t, err)
			require.Equal(t, freshClaudeSkill(t).Content, string(data))
			data, err = os.ReadFile(codexConfig)
			require.NoError(t, err)
			require.Equal(t, original, string(data))
		})
	}
}

func TestAgentSetupUsesSkillRemoteEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, server, tokenFile, want string
	}{
		{
			name:   "hosted server",
			server: "https://hosted.example",
			want:   "--server https://hosted.example",
		},
		{
			name:      "token file without server",
			tokenFile: "token",
			want:      "AGENTSVIEW_SKILLS_SERVER_TOKEN_FILE requires AGENTSVIEW_SKILLS_SERVER",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			t.Setenv("AGENTSVIEW_SKILLS_SERVER", tc.server)
			t.Setenv("AGENTSVIEW_SKILLS_SERVER_TOKEN_FILE", tc.tokenFile)
			fakeAgent(t, "claude", "")

			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude")
			if tc.tokenFile != "" {
				require.Error(t, err, out)
				require.Contains(t, err.Error(), tc.want)
				return
			}
			require.NoError(t, err, out)
			path := filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Contains(t, string(got), tc.want)
		})
	}
}

func TestSkillsInstallMCPPointer(t *testing.T) {
	for _, tc := range []struct {
		name, config          string
		project, client, hint bool
	}{
		{"missing client entry", "", true, true, true},
		{"malformed config", "invalid", false, true, false},
		{"undetected client", `{"mcpServers":{"agentsview":{"command":"agentsview","args":["mcp"]}}}`, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			if tc.client {
				fakeAgent(t, "claude", "")
			}
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, ".claude.json"), []byte(tc.config), 0o600))
			}
			args := []string{"skills", "install", "--harness", "claude"}
			if tc.project {
				t.Chdir(t.TempDir())
				args = append(args, "--project")
			}
			out, err := executeCommand(newRootCommand(), args...)
			require.NoError(t, err, out)
			if tc.hint {
				require.Contains(t, out, "agentsview agent setup")
			} else {
				require.NotContains(t, out, "agentsview agent setup")
			}
		})
	}
}

func TestAgentSetupWithoutMCP(t *testing.T) {
	for _, tc := range []struct{ agent, config, content string }{
		{"claude", ".claude.json", `{"mcpServers":{"agentsview":{"command":"custom","args":["serve"],"env":{"DATA":"fixture"},"disabled":true}}}`},
		{"codex", ".codex/config.toml", "[mcp_servers.agentsview]\ncommand = 'custom'\nargs = ['serve']\nenabled = false\n"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			path := filepath.Join(home, tc.config)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", tc.agent, "--mcp=false")
			require.NoError(t, err, out)
			out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", tc.agent, "--mcp=false", "--check", "--json")
			require.NoError(t, err, out)
			var report struct {
				Rows []struct {
					Piece string `json:"piece"`
					State string `json:"state"`
				} `json:"rows"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &report))
			skill := slices.IndexFunc(report.Rows, func(row struct {
				Piece string `json:"piece"`
				State string `json:"state"`
			},
			) bool {
				return row.Piece == "skill"
			})
			require.NotEqual(t, -1, skill)
			require.Equal(t, "ok", report.Rows[skill].State)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.content, string(got))
		})
	}
}

func TestAgentSetupWithoutMCPWriteErrorAfterRefusal(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires unprivileged Unix file permissions")
	}
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude", "--mcp=false")
	require.NoError(t, err, out)
	dir := skills.TargetDir(skills.HarnessClaude, home)
	skill := filepath.Join(dir, skillFileName)
	data, err := os.ReadFile(skill)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(skill, append(data, []byte("\ncustom edit\n")...), 0o600))
	license := filepath.Join(dir, "LICENSE")
	data, err = os.ReadFile(license)
	require.NoError(t, err)
	protected := filepath.Join(home, "protected-license")
	require.NoError(t, os.WriteFile(protected, data, 0o400))
	require.NoError(t, os.Remove(license))
	require.NoError(t, os.Symlink(protected, license))
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude", "--mcp=false", "--json")
	require.Error(t, err)
	var report struct {
		Rows []struct {
			Piece    string `json:"piece"`
			Reason   string `json:"reason"`
			NextStep string `json:"next_step"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	skillRow := slices.IndexFunc(report.Rows, func(row struct {
		Piece    string `json:"piece"`
		Reason   string `json:"reason"`
		NextStep string `json:"next_step"`
	},
	) bool {
		return row.Piece == "skill"
	})
	require.NotEqual(t, -1, skillRow)
	require.Contains(t, report.Rows[skillRow].Reason, "skills: write "+license)
	require.NotContains(t, report.Rows[skillRow].NextStep, "--force")
}

func TestAgentSetupWithoutMCPFormatJSON(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	path := filepath.Join(home, ".claude.json")
	original := `{"mcpServers":{"agentsview":{"command":"custom"}}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude", "--mcp=false", "--check", "--format", "json")
	require.Error(t, err)
	var report struct {
		Rows []struct {
			Agent    string `json:"agent"`
			Piece    string `json:"piece"`
			NextStep string `json:"next_step"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	skill := slices.IndexFunc(report.Rows, func(row struct {
		Agent    string `json:"agent"`
		Piece    string `json:"piece"`
		NextStep string `json:"next_step"`
	},
	) bool {
		return row.Piece == "skill"
	})
	require.NotEqual(t, -1, skill)
	require.Equal(t, "claude", report.Rows[skill].Agent)
	require.Equal(t, "agentsview agent setup --mcp=false --agent claude", report.Rows[skill].NextStep)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(data))
}

func TestSkillsInstallRefusalMessage(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	path := filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("custom skill"), 0o600))
	_, err := executeCommand(newRootCommand(), "skills", "install", "--harness", "claude")
	require.EqualError(t, err, "skills install: 1 target(s) refused; rerun with --force to overwrite")
}

func TestAgentSetupWithoutMCPRejectsPrint(t *testing.T) {
	t.Parallel()
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--print")
	require.EqualError(t, err, "--print requires MCP setup; remove --mcp=false")
	require.Empty(t, out)
}

func TestAgentSetupWithoutMCPTwoAgentsPartialFailure(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	claudeConfig := filepath.Join(home, ".claude.json")
	codexConfig := filepath.Join(home, ".codex", "config.toml")
	claudeEntry := `{"mcpServers":{"agentsview":{"command":"custom-claude"}}}`
	codexEntry := "[mcp_servers.agentsview]\ncommand = 'custom-codex'\n"
	require.NoError(t, os.MkdirAll(filepath.Dir(codexConfig), 0o700))
	require.NoError(t, os.WriteFile(claudeConfig, []byte(claudeEntry), 0o600))
	require.NoError(t, os.WriteFile(codexConfig, []byte(codexEntry), 0o600))
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude", "--mcp=false")
	require.NoError(t, err, out)
	skill := filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
	data, err := os.ReadFile(skill)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(skill, append(data, []byte("\ncustom edit\n")...), 0o600))
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--agent", "claude", "--agent", "codex", "--mcp=false", "--json")
	require.Error(t, err)
	var report struct {
		Rows []struct {
			Agent    string `json:"agent"`
			Piece    string `json:"piece"`
			State    string `json:"state"`
			Reason   string `json:"reason"`
			NextStep string `json:"next_step"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	claude, codex := -1, -1
	for i, row := range report.Rows {
		if row.Piece == "skill" && row.Agent == "claude" {
			claude = i
		}
		if row.Piece == "skill" && row.Agent == "codex" {
			codex = i
		}
	}
	require.NotEqual(t, -1, claude)
	require.NotEqual(t, -1, codex)
	require.Equal(t, "claude", report.Rows[claude].Agent)
	require.Equal(t, "failed", report.Rows[claude].State)
	require.Equal(t, "skill files were edited", report.Rows[claude].Reason)
	require.Equal(t, "agentsview agent setup --mcp=false --agent claude --force", report.Rows[claude].NextStep)
	args := strings.Fields(report.Rows[claude].NextStep)
	require.Equal(t, "agentsview", args[0])
	out, err = executeCommand(newRootCommand(), args[1:]...)
	require.NoError(t, err, out)
	require.Equal(t, "codex", report.Rows[codex].Agent)
	require.Equal(t, "ok", report.Rows[codex].State)
	_, err = os.Stat(filepath.Join(skills.TargetDir(skills.HarnessAgents, home), skillFileName))
	require.NoError(t, err)
	data, err = os.ReadFile(claudeConfig)
	require.NoError(t, err)
	require.Equal(t, claudeEntry, string(data))
	data, err = os.ReadFile(codexConfig)
	require.NoError(t, err)
	require.Equal(t, codexEntry, string(data))
}

func TestAgentSetupInstallsSessionStartHook(t *testing.T) {
	for _, tc := range []struct {
		agent, config, existing string
		mcp                     bool
	}{
		{"claude", ".claude/settings.json", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"user-hook"}]}]}}`, true},
		{"claude", ".claude/settings.json", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"user-hook"}]}]}}`, false},
		{"codex", ".codex/hooks.json", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"user-hook"}]}]}}`, true},
		{"codex", ".codex/hooks.json", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"user-hook"}]}]}}`, false},
	} {
		t.Run(fmt.Sprintf("%s mcp=%t", tc.agent, tc.mcp), func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			setupHooks = agentsetup.Hooks
			fakeAgent(t, tc.agent, "")
			require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("PATH"), "agentsview"+exeSuffix()), []byte("#!/bin/sh\n"), 0o755))
			path := filepath.Join(home, tc.config)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.existing), 0o600))

			args := []string{"agent", "setup", "--agent", tc.agent, "--json"}
			if !tc.mcp {
				args = append(args, "--mcp=false")
			}
			out, err := executeCommand(newRootCommand(), args...)
			if tc.agent == "codex" {
				// The fake Codex cannot report whether hooks are enabled.
				require.ErrorContains(t, err, "agent setup is not ready")
			} else {
				require.NoError(t, err, out)
			}

			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var config struct {
				Hooks map[string][]struct {
					Hooks []map[string]any `json:"hooks"`
				} `json:"hooks"`
			}
			require.NoError(t, json.Unmarshal(data, &config), string(data))
			var commands []string
			for _, group := range config.Hooks["SessionStart"] {
				for _, hook := range group.Hooks {
					command, _ := hook["command"].(string)
					if hookArgs, ok := hook["args"].([]any); ok {
						args := make([]string, len(hookArgs))
						for i, arg := range hookArgs {
							args[i] = fmt.Sprint(arg)
						}
						command += " " + strings.Join(args, " ")
					}
					if tc.agent == "codex" && command != "user-hook" {
						require.Equal(t, "AgentsView memory", hook["statusMessage"])
					}
					commands = append(commands, command)
				}
			}
			require.Contains(t, commands, "user-hook")
			require.Len(t, commands, 2, string(data))
			// PATH finds a different agentsview, so the hook names the
			// binary that ran setup.
			self, err := os.Executable()
			require.NoError(t, err)
			hookArguments := []string{"memory", "session-start", "--hook"}
			// Kit quotes the path in whichever form the agent runs on this OS;
			// Claude Code's Windows exec form stores it apart from the
			// arguments, joined above.
			forms, err := agenthook.BuildCommand(self, hookArguments...)
			require.NoError(t, err)
			want := []string{forms.Native, forms.POSIX, forms.Windows, forms.PowerShell, self + " " + strings.Join(hookArguments, " ")}
			require.Condition(t, func() bool {
				return slices.ContainsFunc(commands, func(command string) bool { return slices.Contains(want, command) })
			}, "no hook runs %q: %q", self, commands)
		})
	}
}

func TestAgentsviewCommandNamesThisBinaryWhenPathFindsAnother(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self := filepath.Join(dir, "apps", "agentsview")
	other := filepath.Join(dir, "elsewhere", "agentsview")
	for _, path := range []string{self, other} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(path), 0o755))
	}
	running := func() (string, error) { return self, nil }

	// An app manager installed agentsview in a folder that isn't on PATH.
	notFound := func(string) (string, error) { return "", exec.ErrNotFound }
	require.Equal(t, self, agentsviewCommand(running, notFound), "with nothing on PATH")
	// PATH finds a different agentsview, which the agent must not run.
	found := func(string) (string, error) { return other, nil }
	require.Equal(t, self, agentsviewCommand(running, found), "with another agentsview on PATH")
	// PATH finds this binary, so the bare name keeps working across updates.
	same := func(string) (string, error) { return self, nil }
	require.Equal(t, "agentsview", agentsviewCommand(running, same), "with this binary on PATH")
}

func TestHookCommandReturnsPathLinkNotBareName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self := filepath.Join(dir, "apps", "agentsview")
	link := filepath.Join(dir, "bin", "agentsview")
	require.NoError(t, os.MkdirAll(filepath.Dir(self), 0o755))
	require.NoError(t, os.WriteFile(self, []byte(self), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	if err := os.Symlink(self, link); err != nil {
		t.Skipf("cannot link: %v", err)
	}
	running := func() (string, error) { return self, nil }
	found := func(string) (string, error) { return link, nil }
	require.Equal(t, link, hookCommand(running, found))
}

func TestAgentSetupRewritesBareSessionStartHook(t *testing.T) {
	for _, tc := range []struct{ agent, config string }{
		{"claude", ".claude/settings.json"},
		{"codex", ".codex/hooks.json"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			home := t.TempDir()
			setDoctorMemoryTestEnvironment(t, home)
			setupHooks = agentsetup.Hooks
			fakeAgent(t, tc.agent, "")
			putSelfOnPath(t)
			link := filepath.Join(os.Getenv("PATH"), "agentsview"+exeSuffix())
			path := filepath.Join(home, tc.config)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))

			// Earlier releases registered the hook with the bare name.
			setup := func() []byte {
				_, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", tc.agent, "--mcp=false", "--json")
				if tc.agent == "codex" {
					require.ErrorContains(t, err, "agent setup is not ready")
				} else {
					require.NoError(t, err)
				}
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				return data
			}
			legacy := sessionStartHookOptions()
			legacy.Executable = "agentsview"
			legacy.Hooks[0].StatusMessage = ""
			_, err := agenthook.Install(agenthook.Agent(tc.agent), legacy)
			require.NoError(t, err)
			data := setup()

			var decoded any
			require.NoError(t, json.Unmarshal(data, &decoded))
			require.Contains(t, hookCommands(decoded), link)
			require.NotContains(t, string(data), `"agentsview memory session-start`)
			require.Equal(t, 1, strings.Count(string(data), `"timeout"`), string(data))

			// Rerunning setup leaves the file alone.
			require.Equal(t, string(data), string(setup()))
		})
	}
}

// hookCommands joins every "command" string in decoded hook JSON, so
// assertions compare real paths instead of JSON-escaped ones.
func hookCommands(v any) string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if c, ok := e.(string); ok && k == "command" {
					out = append(out, c)
				}
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	return strings.Join(out, "\n")
}

// Use the installed binary's name when exercising legacy hook adoption.
func setupNamedHookExecutable(t *testing.T, home string) {
	t.Helper()
	executable := filepath.Join(home, "agentsview"+exeSuffix())
	require.NoError(t, os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o700))
	setupHooks = func(agent string, opts agenthook.InstallOptions) agentsetup.Item {
		opts.Executable = executable
		return agentsetup.Hooks(agent, opts)
	}
}

func writeUnrecordedHook(t *testing.T, home, command string) (path string, data []byte) {
	t.Helper()
	setDoctorMemoryTestEnvironment(t, home)
	setupNamedHookExecutable(t, home)
	fakeAgent(t, "claude", "")
	path = filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 10}}}}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path, data
}

func TestAgentSetupAdoptsUnrecordedHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-form hook fixture")
	}
	home := t.TempDir()
	path, data := writeUnrecordedHook(t, home, "/tmp/other/agentsview memory session-start --hook")
	out, _ := executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--agent", "claude", "--check", "--json")
	require.Contains(t, out, `"outdated"`)
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, unchanged)
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--agent", "claude", "--json")
	require.NoError(t, err, out)
	updated, err := os.ReadFile(path)
	require.NoError(t, err)
	var decoded any
	require.NoError(t, json.Unmarshal(updated, &decoded))
	commands := hookCommands(decoded)
	require.Contains(t, commands, filepath.Join(home, "agentsview"+exeSuffix()))
	require.NotContains(t, commands, "/tmp/other")
	require.Equal(t, 1, strings.Count(string(updated), `"timeout"`), string(updated))
}

func TestAgentSetupRefusesForeignHookUntilReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-form hook fixture")
	}
	home := t.TempDir()
	path, data := writeUnrecordedHook(t, home, "/tmp/other memory session-start --hook")
	out, _ := executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--agent", "claude", "--check", "--json")
	require.Contains(t, out, `"foreign"`)
	require.Contains(t, out, "agentsview agent setup --agent claude --replace --mcp=false")
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--agent", "claude", "--json")
	require.Error(t, err, out)
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, unchanged)
}

func TestAgentSetupReplaceForeignHookKeepsEditedSkill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-form hook fixture")
	}
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	setupNamedHookExecutable(t, home)
	fakeAgent(t, "claude", "")
	path := filepath.Join(home, ".claude", "settings.json")
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--agent", "claude", "--json")
	require.NoError(t, err, out)
	skill := filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
	originalSkill, err := os.ReadFile(skill)
	require.NoError(t, err)
	editedSkill := slices.Concat(originalSkill, []byte("\ncustom edit\n"))
	require.NoError(t, os.WriteFile(skill, editedSkill, 0o600))
	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(path), ".settings.json.agenthook")))
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{
		map[string]any{"type": "command", "command": "agentsview memory session-start --hook", "timeout": 10},
		map[string]any{"type": "command", "command": "/tmp/other memory session-start --hook", "timeout": 10},
	}}}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	out, err = executeCommand(newRootCommand(), "agent", "setup", "--mcp=false", "--agent", "claude", "--replace", "--json")
	require.Error(t, err, out)
	require.Contains(t, out, "skill files were edited")
	require.NotContains(t, out, `"foreign"`)
	updated, err := os.ReadFile(path)
	require.NoError(t, err)
	var decoded any
	require.NoError(t, json.Unmarshal(updated, &decoded))
	commands := hookCommands(decoded)
	require.NotContains(t, commands, "/tmp/other")
	require.Contains(t, commands, filepath.Join(home, "agentsview"+exeSuffix()))
	gotSkill, err := os.ReadFile(skill)
	require.NoError(t, err)
	require.Equal(t, editedSkill, gotSkill)
}
