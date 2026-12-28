package exportdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestConversationRepositoriesReplayKeepsSummaryRevision(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.ToolSession(t, d.DB, "chat", db.ToolCall{ToolName: "Read", ToolUseID: "call", RepositoryTouches: []export.ProjectReference{
		{DisplayLabel: "app", Identity: &export.ProjectIdentity{Key: "app", Kind: export.ProjectKindGitRemote}},
	}})
	summaries, _, checkpoint := toolSummaryChanges(t, d.DB, conversationdb.ConversationExportOptions{ToolSummaries: true})
	old := summaries["chat"]
	var streamed ConversationSessionChange
	err := d.ExportConversationSession(t.Context(), ConversationSessionOptions{SessionID: "chat", ToolSummaries: true, Repositories: true}, func(record any) error {
		if change, ok := record.(ConversationSessionChange); ok && change.Type == "tool_summary" {
			streamed = change
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, old.Revision, streamed.Revision)
	require.Len(t, streamed.Repositories, 1)
	assert.Equal(t, "app", streamed.Repositories[0].DisplayLabel)
	summaries, _, _ = toolSummaryChanges(t, d.DB, conversationdb.ConversationExportOptions{ToolSummaries: true, Repositories: true, Checkpoint: checkpoint})
	replayed := summaries["chat"]
	assert.Equal(t, old.Revision, replayed.Revision)
	require.Len(t, replayed.Repositories, 1)
	assert.Equal(t, "app", replayed.Repositories[0].DisplayLabel)
}
