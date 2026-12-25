package main

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCommandsRefuseBlankFilters(t *testing.T) {
	const sessions = "project exclude-project machine agent date date-from date-to active-since"
	const recall = "project cwd git-branch agent type scope status extractor-method source-session-id " +
		"source-episode-id source-run-id supersedes-entry-id superseded-by-entry-id"
	const replicaFilters = "projects exclude-projects"

	for _, tt := range []struct{ command, flags string }{
		{"session list", sessions + " project-key branch since outcome health-grade model label pr"},
		{"session search x", sessions + " project-key branch since in tool operation scope exclude-session"},
		{"export sessions", sessions + " git-branch outcome health-grade"},
		{"secrets scan", "project agent date-from date-to"},
		{"secrets list", "project agent date-from date-to rule"},
		{"insight list", "type project date-from date-to"},
		{"insight generate", "project"},
		{"report usage daily", "since until agent"},
		{"report usage statusline", "agent"},
		{"report activity", "project branch agent machine sessions-bucket-start sessions-bucket-end"},
		{"report stats", "since until agent include-project exclude-project"},
		{"source cursor sync-usage", "since until"},
		{"friction run", "date"},
		{"friction digest", "from to"},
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
		{"sync", "host"},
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

func requireBlankRefused(t *testing.T, command []string, flag string) {
	t.Helper()
	testDataDir(t)
	cmd := newRootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append(slices.Clone(command), "--"+flag, ""))
	require.ErrorContains(t, cmd.Execute(), "invalid --"+flag+": blank value")
}
