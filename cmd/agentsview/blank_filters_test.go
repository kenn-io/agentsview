package main

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestCommandsRefuseBlankFilters(t *testing.T) {
	const sessions = "project exclude-project machine agent date date-from date-to active-since"
	const recall = "project cwd git-branch agent type scope status extractor-method source-session-id " +
		"source-episode-id source-run-id supersedes-entry-id superseded-by-entry-id"
	const replicaFilters = "projects exclude-projects"

	for _, tt := range []struct{ command, flags string }{
		{"session list", sessions + " project-key branch since outcome health-grade model label pr"},
		{"session search x", sessions + " project-key branch since in tool operation scope exclude-session"},
		{"export sessions", sessions + " git-branch outcome health-grade start-folder"},
		{"secrets scan", "project agent date-from date-to"},
		{"secrets list", "project agent date-from date-to rule"},
		{"insight list", "type project date-from date-to"},
		{"insight generate", "project session-id"},
		{"embeddings activate 1", "store"},
		{"embeddings retire 1", "store"},
		{"replica pg vectors drop 1", "target"},
		{"replica pg vectors list", "target"},
		{"embeddings build", "store"},
		{"embeddings list", "store"},
		{"report usage daily", "since until agent"},
		{"report usage statusline", "agent"},
		{"report activity", "project branch agent machine sessions-bucket-start sessions-bucket-end date from to preset"},
		{"report stats", "since until agent include-project exclude-project"},
		{"source cursor sync-usage", "since until"},
		{"friction run", "date"},
		{"friction digest", "date from to"},
		{"friction findings", "date kind session"},
		{"friction patterns", "kind since"},
		{"friction groups", "session"},
		{"mcp calls", "since until"},
		{"why x", "origin"},
		{"file history x", "since"},
		{"session retries", "turn error since until"},
		{"session messages x", "role"},
		{"session compactions --active-since=2026-01-01T00:00:00Z", "exclude-label"},
		{"replica pg raw-parity --legacy=x", "provider"},
		{"replica pg push", replicaFilters},
		{"replica pg status", replicaFilters},
		{"replica clickhouse push", replicaFilters},
		{"replica clickhouse status", replicaFilters},
		{"db repair-projects", "project"},
		{"recall extract run", "session"},
		{"recall list", recall + " query updated-since created-since"},
		{"recall stats", recall + " query"},
		{"recall query x", recall},
		{"recall brief x", recall},
		{"push x", "agent"},
		{"sync", "host target"},
		{"session compactions s1", "active-since"},
	} {
		for flag := range strings.FieldsSeq(tt.flags) {
			t.Run(tt.command+" --"+flag, func(t *testing.T) {
				requireBlankRefused(t, strings.Fields(tt.command), flag)
			})
		}
	}

	// These two are only valid together, so both are on the command line.
	for _, flag := range []string{"machine", "device"} {
		t.Run("replica pg raw-parity --"+flag, func(t *testing.T) {
			other := map[string]string{"machine": "--device=x", "device": "--machine=x"}[flag]
			requireBlankRefused(t, []string{"replica", "pg", "raw-parity", "--legacy=x", other}, flag)
		})
	}
}

func TestCommandsRefuseListsOfOnlySeparators(t *testing.T) {
	for _, tt := range []struct{ command, flag, value string }{
		{"replica pg push", "projects", ","},
		{"replica pg push", "projects", ",\n"},
		{"replica pg status", "exclude-projects", ",\r\n,"},
		{"replica pg status", "exclude-projects", " , "},
		{"session list", "outcome", ",,"},
		{"session list", "project", ","},
		{"export sessions", "exclude-project", ","},
		{"session search x", "in", ","},
		{"session messages x", "role", ","},
		{"report usage daily", "agent", ","},
		{"report usage statusline", "agent", ","},
		{"report activity", "machine", ","},
		{"report stats", "agent", ","},
	} {
		t.Run(tt.command+" --"+tt.flag, func(t *testing.T) {
			testDataDir(t)
			_, err := executeCommand(newRootCommand(),
				append(strings.Fields(tt.command), "--"+tt.flag, tt.value)...)
			require.ErrorContains(t, err, "invalid --"+tt.flag+": blank value")
		})
	}
}

func TestCommandsAcceptCommaAsLiteralText(t *testing.T) {
	for _, tt := range []struct{ command, flag string }{
		{"prune --dry-run", "first-message"},
		{"session retries", "error"},
		{"recall list", "query"},
	} {
		t.Run(tt.command+" --"+tt.flag, func(t *testing.T) {
			dataDir := testDataDir(t)
			// recall reads through a daemon; the other two open the archive.
			if strings.HasPrefix(tt.command, "recall") {
				setRecallTestEnv(t, dataDir)
			}
			dbtest.OpenTestDBAt(t, sessionsDBPath(dataDir))
			out, err := executeCommand(newRootCommand(),
				append(strings.Fields(tt.command), "--"+tt.flag, ",")...)
			require.NoError(t, err, out)
		})
	}
}

func TestAgentSetupRefusesBlankAgent(t *testing.T) {
	for _, command := range []string{"agent setup", "agent setup --mcp=false"} {
		t.Run(command, func(t *testing.T) {
			setDoctorMemoryTestEnvironment(t, t.TempDir())
			requireBlankRefused(t, strings.Fields(command), "agent")
		})
	}
}

func TestAgentSetupRefusesBlankRepeatedAgent(t *testing.T) {
	for _, args := range [][]string{
		{"--agent", "claude", "--agent", ""},
		{"--agent", "", "--agent", "claude"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			setDoctorMemoryTestEnvironment(t, t.TempDir())
			_, err := executeCommand(newRootCommand(),
				append([]string{"agent", "setup", "--print"}, args...)...)
			require.ErrorContains(t, err, "invalid --agent: blank value")
		})
	}
}

func requireBlankRefused(t *testing.T, command []string, flag string) {
	t.Helper()
	testDataDir(t)
	cmd := newRootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append(slices.Clone(command), "--"+flag, ""))
	require.ErrorContains(t, cmd.Execute(), "invalid --"+flag+": blank value")
}
