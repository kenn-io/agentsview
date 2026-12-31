package agenttools

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/service"
)

func TestDoctorMemoryForeignHookDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ownedCount int
	}{
		{name: "foreign only"},
		{name: "mixed ownership", ownedCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			clitest.SetDoctorMemoryEnvironment(t, home, &SetupHooks)
			SetupHooks = agentsetup.Hooks
			clitest.FakeAgent(t, "claude", "")
			path, before := writeForeignMemoryHookFixture(t, home, tc.ownedCount > 0)

			client := inspectDoctorAgentSetup(t.Context(), doctorMemoryClientStatus{})
			require.Equal(t, service.MemoryPartial, client.Status)
			i := slices.IndexFunc(client.Rows, func(row agentsetup.Row) bool {
				return row.Agent == "claude" && row.Piece == "hooks"
			})
			require.NotEqual(t, -1, i)
			row := client.Rows[i]
			require.Equal(t, agentsetup.StateForeign, row.State)
			assert.Equal(t, tc.ownedCount, row.HookCount)
			assert.Empty(t, row.ConfigPath)
			assert.Empty(t, row.NextStep)

			report := doctorMemoryReport{Client: client}
			encoded, err := json.Marshal(report)
			require.NoError(t, err)
			var human, plugin bytes.Buffer
			require.NoError(t, writeDoctorMemoryReport(&human, report))
			reportMemoryPluginConflicts(t.Context(), &plugin, clitest.WriteDoctorMemoryPlugin(t))
			for _, output := range []string{string(encoded), human.String(), plugin.String()} {
				assert.Contains(t, output, "user configuration")
				assert.Contains(t, output, "not owned by AgentsView")
				assert.Contains(t, output, "manager and execution are unverified")
				assert.NotContains(t, output, "fixture-command-argument")
				assert.NotContains(t, output, "fixture-matcher")
				assert.NotContains(t, output, "fixture-manager")
				assert.NotContains(t, output, "settings.json")
				assert.NotContains(t, output, home)
				assert.NotContains(t, output, "Remove these hooks")
				assert.NotContains(t, output, "remove it")
				assert.NotContains(t, output, "--replace")
			}

			if tc.ownedCount > 0 {
				assert.Contains(t, plugin.String(), "remove only the AgentsView-owned hook to avoid duplicate refreshes")
			} else {
				assert.NotContains(t, plugin.String(), "duplicate refreshes")
				assert.NotContains(t, plugin.String(), "remove")
			}

			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			_, err = os.Stat(filepath.Join(filepath.Dir(path), ".settings.json.agenthook"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func writeForeignMemoryHookFixture(t *testing.T, home string, owned bool) (string, []byte) {
	t.Helper()
	path := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	config := struct {
		Hooks map[string][]json.RawMessage `json:"hooks"`
	}{Hooks: make(map[string][]json.RawMessage)}
	if owned {
		opts := sessionStartHookOptions()
		opts.ConfigPath = path
		plan, err := agenthook.PlanInstall(agenthook.AgentClaude, opts)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(plan.Data, &config))
	}
	const foreign = `{"matcher":"fixture-matcher","hooks":[{"type":"command","_managedBy":"fixture-manager","command":"wrapper memory session-start --hook --fixture fixture-command-argument"}]}`
	config.Hooks["SessionStart"] = append(config.Hooks["SessionStart"], json.RawMessage(foreign))
	body, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	return path, body
}
