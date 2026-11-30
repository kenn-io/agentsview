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
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/agentsview/internal/skills"
)

func TestAgentSetupReplacesExistingMCP(t *testing.T) {
	type serverConfig struct {
		Command string   `json:"command" toml:"command"`
		Args    []string `json:"args" toml:"args"`
	}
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
			got, err = os.ReadFile(path)
			require.NoError(t, err)
			var config struct {
				Servers map[string]serverConfig `json:"mcpServers" toml:"mcp_servers"`
			}
			if tc.agent == "claude" {
				require.NoError(t, json.Unmarshal(got, &config))
			} else {
				require.NoError(t, toml.Unmarshal(got, &config))
			}
			require.Equal(t, "agentsview", config.Servers["agentsview"].Command)
			require.Equal(t, []string{"mcp", "--profile", "memory"}, config.Servers["agentsview"].Args)
		})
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

func TestAgentSetupPreservesCodexOptions(t *testing.T) {
	home := t.TempDir()
	setDoctorMemoryTestEnvironment(t, home)
	fakeAgent(t, "codex", "")
	path := filepath.Join(home, ".codex", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	config := "[mcp_servers.agentsview]\ncommand = 'agentsview'\nargs = ['mcp', '--profile', 'memory']\nenabled_tools = ['get_memory_status']\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	out, err := executeCommand(newRootCommand(), "agent", "setup", "--agent", "codex")
	require.NoError(t, err, out)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, config, string(got))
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
			name := "agentsview"
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("PATH"), name), []byte("#!/bin/sh\n"), 0o755))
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
			// Shell-form hooks quote the path; Claude Code's Windows exec form
			// stores it apart from the arguments, joined above.
			shellForm, err := agenthook.BuildCommand(self, hookArguments...)
			require.NoError(t, err)
			execForm := self + " " + strings.Join(hookArguments, " ")
			require.Condition(t, func() bool {
				return slices.Contains(commands, shellForm.Native) || slices.Contains(commands, execForm)
			}, "no hook runs %q: %q", self, commands)
		})
	}
}

func TestHookExecutableNamesThisBinaryWhenPathFindsAnother(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "apps", "agentsview")
	other := filepath.Join(dir, "elsewhere", "agentsview")
	for _, path := range []string{self, other} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	running := func() (string, error) { return self, nil }

	// Kenn installs apps outside PATH on Windows: nothing on PATH.
	notFound := func(string) (string, error) { return "", exec.ErrNotFound }
	if got := hookExecutable(running, notFound); got != self {
		t.Fatalf("with nothing on PATH, hook runs %q, want %q", got, self)
	}
	// PATH finds a different agentsview, which the hook must not run.
	found := func(string) (string, error) { return other, nil }
	if got := hookExecutable(running, found); got != self {
		t.Fatalf("with another agentsview on PATH, hook runs %q, want %q", got, self)
	}
	// PATH finds this binary, so the bare name keeps working across updates.
	same := func(string) (string, error) { return self, nil }
	if got := hookExecutable(running, same); got != "agentsview" {
		t.Fatalf("with this binary on PATH, hook runs %q, want the bare name", got)
	}
}
