package analyticsdb

import (
	"context"
	"testing"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func TestUsageOnlyPreservesModelMix(t *testing.T) {
	for _, path := range []string{"write", "orphan copy", "trash copy"} {
		t.Run(path, func(t *testing.T) {
			source := testDB(t)
			if path == "write" {
				source.SetArchiveContent(config.ArchiveContentUsage)
			}
			startedAt := hoursAgo(1)
			require.NoError(t, source.UpsertSession(t.Context(), db.Session{
				ID: "usage-model", Project: "project", Agent: "claude", Machine: "local",
				StartedAt: &startedAt, MessageCount: 1, UserMessageCount: 1,
			}))
			require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{
				SessionID: "usage-model", Role: "assistant", Model: "model-a",
				Content:       "A response that is not retained.",
				ContextTokens: 100, HasContextTokens: true,
				OutputTokens: 25, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":100,"output_tokens":25}`),
			}}))
			destination := source
			if path != "write" {
				destination = testDB(t)
				destination.SetArchiveContent(config.ArchiveContentUsage)
				copyData := func(ctx context.Context, sourcePath string) ([]string, error) {
					return rebuilddb.New(destination.DB).CopyOrphanedDataFromExcluding(ctx, sourcePath, nil)
				}
				if path == "trash copy" {
					require.NoError(t, source.SoftDeleteSession(t.Context(), "usage-model"))
					copyData = rebuilddb.New(destination.DB).CopyTrashedDataFrom
				}
				copied, err := copyData(t.Context(), source.Path())
				require.NoError(t, err)
				require.Len(t, copied, 1)
				if path == "trash copy" {
					_, err = destination.RestoreSession(t.Context(), "usage-model")
					require.NoError(t, err)
				}
			}
			stats, err := destination.GetSessionStats(t.Context(), StatsFilter{Since: "28d"})
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{"model-a": 25}, stats.ModelMix.ByTokens)
			messages, err := destination.GetAllMessages(t.Context(), "usage-model")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, 100, messages[0].ContextTokens)
			assert.True(t, messages[0].HasContextTokens)
			assert.True(t, messages[0].HasOutputTokens)
			assert.Empty(t, messages[0].Content)
		})
	}
}
