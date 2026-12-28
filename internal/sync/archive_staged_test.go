package sync

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestCodexStagedArchiveProjection(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b05"
	for _, policy := range []config.ArchiveContent{config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			root := syncfixture.WriteCodexParityRoot(t, uuid)
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
				Machine:   "local", ArchiveContent: policy, StagedCodexParseMinBytes: 1,
			})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)
			id := "codex:" + uuid
			msgs, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.NotEmpty(t, msgs)
			for _, msg := range msgs {
				if policy.UsageOnly() {
					assert.Empty(t, msg.Content)
					assert.Empty(t, msg.ToolCalls)
				}
				for _, call := range msg.ToolCalls {
					assert.Empty(t, call.InputJSON)
					assert.Empty(t, call.ResultContent)
					for _, event := range call.ResultEvents {
						assert.Empty(t, event.Content)
					}
				}
			}
			if !policy.UsageOnly() {
				assert.Equal(t, "run the suite", msgs[0].Content)
			}
			sess, err := database.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Zero(t, sess.SecretLeakCount)
			if policy.UsageOnly() {
				assert.Zero(t, sess.ToolFailureSignalCount)
			} else {
				// Keep the explicit error status, discard the content-only failure.
				assert.Equal(t, 1, sess.ToolFailureSignalCount)
			}
			findings, err := database.SessionSecretFindings(t.Context(), id)
			require.NoError(t, err)
			assert.Empty(t, findings)
			// Usage archives keep no Codex cursor. Transcript archives keep the
			// SHA state only at a block boundary, where it buffers no bytes.
			blobs, found, err := database.GetParserCheckpointBlobs(t.Context(), id)
			require.NoError(t, err)
			if policy.UsageOnly() {
				assert.False(t, found)
				return
			}
			require.True(t, found)
			paths, err := filepath.Glob(filepath.Join(root, "*", "*", "*", "*.jsonl"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			requireBlockAlignedState(t, paths[0], blobs.HashState)
		})
	}
}
