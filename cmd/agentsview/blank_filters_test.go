package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/agenttools"
	"go.kenn.io/agentsview/internal/cli/clitest"
)

func TestCommandsRefuseBlankFilters(t *testing.T) {
	const replicaFilters = "projects exclude-projects"

	for _, tt := range []struct{ command, flags string }{
		{"secrets scan", "project agent date-from date-to"},
		{"insight generate", "project session-id"},
		{"source cursor sync-usage", "since until"},
		{"friction run", "date"},
		{"replica pg push", replicaFilters},
		{"replica clickhouse push", replicaFilters},
		{"db repair-projects", "project"},
		{"recall extract run", "session"},
		{"push x", "agent"},
		{"sync", "host"},
	} {
		for flag := range strings.FieldsSeq(tt.flags) {
			t.Run(tt.command+" --"+flag, func(t *testing.T) {
				requireBlankRefused(t, strings.Fields(tt.command), flag)
			})
		}
	}
}

func TestCommandsRefuseListsOfOnlySeparators(t *testing.T) {
	for _, value := range []string{",", ",\n"} {
		t.Run(value, func(t *testing.T) {
			clitest.DataDir(t)
			_, err := clitest.ExecuteCommand(newRootCommand(),
				"replica", "pg", "push", "--projects", value)
			require.ErrorContains(t, err, "invalid --projects: blank value")
		})
	}
}

func TestAgentSetupRefusesBlankAgent(t *testing.T) {
	for _, command := range []string{"agent setup", "agent setup --mcp=false"} {
		t.Run(command, func(t *testing.T) {
			clitest.SetDoctorMemoryEnvironment(t, t.TempDir(), &agenttools.SetupHooks)
			requireBlankRefused(t, strings.Fields(command), "agent")
		})
	}
}

func requireBlankRefused(t *testing.T, command []string, flag string) {
	t.Helper()
	clitest.DataDir(t)
	_, err := clitest.ExecuteCommand(newRootCommand(),
		append(slices.Clone(command), "--"+flag, "")...)
	require.ErrorContains(t, err, "invalid --"+flag+": blank value")
}
