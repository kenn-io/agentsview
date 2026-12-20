package parser

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A parent that can't be read when the fork's count is matched must queue the
// fork for retry instead of leaving the copied count as the fork's usage.
func TestCodexForkParentReadErrorQueuesRetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of mode")
	}
	root := t.TempDir()
	count := codexTokenCountTotalsLine(t, tsEarly, 80, 20, 0, 1080, 20, 0)
	meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
	parentPath := writeRevertRollout(t, root, revertThread, meta, count)
	childMeta := testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarlyS5, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(testjsonl.JoinJSONL(meta, count))}})
	childPath := writeRevertRollout(t, root, revertOther, childMeta)
	factory, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(ProviderConfig{Roots: []string{root}}).(*codexProvider)
	b := newCodexSessionBuilder(AgentCodex, false, p.parentTurnResolver(t.Context(), childPath), NewCodexCollectingSink(0))
	for _, line := range []string{childMeta, testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS5), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS5)} {
		_, err := b.processLine(t.Context(), line)
		require.NoError(t, err)
	}
	require.NoError(t, os.Chmod(parentPath, 0))
	t.Cleanup(func() { _ = os.Chmod(parentPath, 0o600) })
	_, err := b.processLine(t.Context(), count)
	require.NoError(t, err)
	require.NotEmpty(t, b.forkRetryReason())
}
