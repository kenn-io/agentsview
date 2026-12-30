package syncfixture

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func WriteOrphanCodexFork(t *testing.T, root, child, parent string) string {
	t.Helper()
	const timestamp = "2026-09-01T10:00:00Z"
	path := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", timestamp),
		testjsonl.CodexMsgJSON("assistant", "available child history", timestamp),
	)), 0o600))
	return path
}
