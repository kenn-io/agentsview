package parser

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// rewriteOnErr runs once, the first time the reader checks the context.
type rewriteOnErr struct {
	context.Context
	armed   bool
	rewrite func()
}

func (c *rewriteOnErr) Err() error {
	if c.armed && c.rewrite != nil {
		rewrite := c.rewrite
		c.rewrite = nil
		rewrite()
	}
	return c.Context.Err()
}

// A parent that changes after the fork's count is matched against the cached
// totals, while its lines are re-read, must not make the fork's own count
// look inherited.
func TestCodexForkParentChangedDuringRereadKeepsOwnUsage(t *testing.T) {
	root := t.TempDir()
	earlier := codexTokenCountTotalsLine(t, tsEarly, 80, 20, 0, 1080, 20, 0)
	own := codexTokenCountTotalsLine(t, tsEarly, 60, 40, 0, 1060, 40, 0)
	require.Equal(t, len(earlier), len(own))
	meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
	parentPath := writeRevertRollout(t, root, revertThread, meta, earlier)
	childMeta := testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarlyS5, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(testjsonl.JoinJSONL(meta, earlier))}})
	childPath := writeRevertRollout(t, root, revertOther, childMeta)
	factory, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(ProviderConfig{Roots: []string{root}}).(*codexProvider)
	ctx := &rewriteOnErr{Context: t.Context(), rewrite: func() {
		require.NoError(t, os.WriteFile(parentPath, []byte(testjsonl.JoinJSONL(meta, own)), 0o600))
	}}
	sink := NewCodexCollectingSink(0)
	b := newCodexSessionBuilder(AgentCodex, false, p.parentTurnResolver(ctx, childPath), sink)
	for _, line := range []string{childMeta, testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS5), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS5)} {
		_, err := b.processLine(ctx, line)
		require.NoError(t, err)
	}
	ctx.armed = true
	_, err := b.processLine(ctx, own)
	require.NoError(t, err)
	sink.Finalize()
	output := 0
	for _, msg := range sink.Messages() {
		output += msg.OutputTokens
	}
	require.Equal(t, 40, output)
	require.NotEmpty(t, b.forkRetryReason())
}
