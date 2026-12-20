package parser

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkParentRewriteKeepsOwnUsage(t *testing.T) {
	for _, rewrite := range []bool{false, true} {
		name := "unchanged"
		if rewrite {
			name = "rewritten"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			earlier := codexTokenCountTotalsLine(t, tsEarly, 80, 20, 0, 1080, 20, 0)
			own := codexTokenCountTotalsLine(t, tsEarly, 60, 40, 0, 1060, 40, 0)
			require.Equal(t, len(earlier), len(own))
			meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
			parent := testjsonl.JoinJSONL(meta, earlier)
			parentPath := writeRevertRollout(t, root, revertThread, meta, earlier)
			childMeta := testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarlyS5, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)}})
			childPath := writeRevertRollout(t, root, revertOther, childMeta)
			factory, ok := ProviderFactoryByType(AgentCodex)
			require.True(t, ok)
			p := factory.NewProvider(ProviderConfig{Roots: []string{root}}).(*codexProvider)
			sink := NewCodexCollectingSink(0)
			b := newCodexSessionBuilder(AgentCodex, false, p.parentTurnResolver(t.Context(), childPath), sink)
			for _, line := range []string{childMeta, testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS5), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS5)} {
				_, err := b.processLine(t.Context(), line)
				require.NoError(t, err)
			}
			require.Len(t, b.usageHistory.tokenCounts, 1)
			if rewrite {
				// Replace the original count after the real resolver cached its
				// position, preserving the candidate's decoded end offset.
				require.NoError(t, os.WriteFile(parentPath, []byte(testjsonl.JoinJSONL(meta, own)), 0o600))
			}
			_, err := b.processLine(t.Context(), own)
			require.NoError(t, err)
			sink.Finalize()
			output := 0
			for _, msg := range sink.Messages() {
				output += msg.OutputTokens
			}
			require.Equal(t, 40, output, "the fork's count differs from the original parent count")
		})
	}
}
