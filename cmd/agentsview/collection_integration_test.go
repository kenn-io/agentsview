package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
)

func TestNoSyncDaemonReadWarnings(t *testing.T) {
	_, dataDir := runtimetest.IsolateServeTestHome(t)
	clitest.SeedSessionArchiveRows(t, dataDir, clitest.SessionSeed{ID: "codex:example", Project: "project"})
	startRestartFixture(t, dataDir, "foreground", "--no-sync", "--require-auth=false")
	waitForRestartRuntime(t, dataDir)
	warning := "this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results."
	var out, stderr bytes.Buffer
	require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"session", "search", "example", "--json"}, &out, &stderr))
	assert.Contains(t, stderr.String(), warning)
}
