package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoSyncDaemonReadWarnings(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	seedSessionArchiveRows(t, dataDir, sessionSeed{id: "codex:example", project: "project"})
	startRestartFixture(t, dataDir, "foreground", "--no-sync", "--require-auth=false")
	waitForRestartRuntime(t, dataDir)
	warning := "this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results."
	var out, stderr bytes.Buffer
	require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"session", "search", "example", "--json"}, &out, &stderr))
	assert.Contains(t, stderr.String(), warning)
}
