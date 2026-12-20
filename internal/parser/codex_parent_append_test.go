package parser

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A parent that grows between the fork's inventory and its first count must
// leave the fork queued for retry, and the retry must drop the copied count.
func TestCodexForkParentAppendRetriesCopiedCount(t *testing.T) {
	root := t.TempDir()
	count := codexTokenCountTotalsLine(t, tsEarly, 80, 20, 0, 1080, 20, 0)
	meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
	parentPath := writeRevertRollout(t, root, revertThread, meta, count)
	childMeta := testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarlyS5, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(testjsonl.JoinJSONL(meta, count))}})
	childPath := writeRevertRollout(t, root, revertOther, childMeta)
	factory, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(ProviderConfig{Roots: []string{root}}).(*codexProvider)
	run := func(appendToParent bool) (int, string) {
		sink := NewCodexCollectingSink(0)
		b := newCodexSessionBuilder(AgentCodex, false, p.parentTurnResolver(t.Context(), childPath), sink)
		for _, line := range []string{childMeta, testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS5), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS5)} {
			_, err := b.processLine(t.Context(), line)
			require.NoError(t, err)
		}
		if appendToParent {
			f, err := os.OpenFile(parentPath, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(testjsonl.CodexMsgJSON("user", "later", tsEarlyS5) + "\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}
		_, err := b.processLine(t.Context(), count)
		require.NoError(t, err)
		sink.Finalize()
		output := 0
		for _, msg := range sink.Messages() {
			output += msg.OutputTokens
		}
		return output, b.forkRetryReason()
	}
	_, reason := run(true)
	require.NotEmpty(t, reason, "a parent that changed after inventory must queue the fork for retry")
	output, reason := run(false)
	require.Empty(t, reason)
	require.Zero(t, output, "the retry drops the copied count")
}
