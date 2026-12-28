package main

import (
	"context"
	"testing"

	"go.kenn.io/agentsview/internal/cli/agenttools"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"
)

func setDoctorMemoryTestEnvironment(t *testing.T, home string) {
	t.Helper()
	clitest.SetTestHome(t, home)
	t.Setenv("PATH", t.TempDir())
	for _, name := range []string{
		"AGENTSVIEW_MEMORY_SERVER",
		"AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE",
		"AGENTSVIEW_MEMORY_PG",
		"AGENTSVIEW_SKILLS_SERVER",
		"AGENTSVIEW_SKILLS_SERVER_TOKEN_FILE",
		"PLUGIN_ROOT",
		"CLAUDE_PLUGIN_ROOT",
		"CLAUDE_CONFIG_DIR",
		"CODEX_HOME",
	} {
		t.Setenv(name, "")
	}
	// Codex reports a new hook untrusted until the user reviews it, so tests
	// of other setup rows stand in a ready hook. Hook tests restore kit's.
	original := agenttools.SetupHooks
	t.Cleanup(func() { agenttools.SetupHooks = original })
	agenttools.SetupHooks = func(string, agenthook.InstallOptions) agentsetup.Item {
		return agentsetup.Item{
			Name: "hooks",
			Check: func(context.Context) (agentsetup.Status, error) {
				return agentsetup.Status{State: agentsetup.StateOK}, nil
			},
			Install: func(context.Context) error { return nil },
		}
	}
}
