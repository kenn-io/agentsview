package conversationdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
)

func TestConversationRepositoriesReplayKeepsSummaryRevision(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.ToolSession(t, d, "chat", db.ToolCall{ToolName: "Read", ToolUseID: "call", RepositoryTouches: []export.ProjectReference{
		{DisplayLabel: "app", Identity: &export.ProjectIdentity{Key: "app", Kind: export.ProjectKindGitRemote}},
	}})
	summaries, _, checkpoint := conversationdb.ToolSummaryChanges(t, conversationdb.New(d), conversationdb.ConversationExportOptions{ToolSummaries: true})
	old := summaries["chat"]
	var streamed exportdb.ConversationSessionChange
	err := exportdb.New(analyticsdb.New(usagedb.New(d))).ExportConversationSession(t.Context(), exportdb.ConversationSessionOptions{SessionID: "chat", ToolSummaries: true, Repositories: true}, func(record any) error {
		if change, ok := record.(exportdb.ConversationSessionChange); ok && change.Type == "tool_summary" {
			streamed = change
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, old.Revision, streamed.Revision)
	require.Len(t, streamed.Repositories, 1)
	assert.Equal(t, "app", streamed.Repositories[0].DisplayLabel)
	summaries, _, _ = conversationdb.ToolSummaryChanges(t, conversationdb.New(d), conversationdb.ConversationExportOptions{ToolSummaries: true, Repositories: true, Checkpoint: checkpoint})
	replayed := summaries["chat"]
	assert.Equal(t, old.Revision, replayed.Revision)
	require.Len(t, replayed.Repositories, 1)
	assert.Equal(t, "app", replayed.Repositories[0].DisplayLabel)
}
