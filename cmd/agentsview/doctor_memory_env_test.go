package main

import (
	"context"
	"os"
	"strings"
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
	// Start with no shell settings for setup to add to the Codex entry.
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(name, "AGENTSVIEW_") || strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	for _, name := range []string{
		"AGENT_VIEWER_DATA_DIR",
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
