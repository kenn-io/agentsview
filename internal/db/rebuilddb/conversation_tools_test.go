package rebuilddb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestConversationExportToolSummaryAfterRebuildListsEverySession(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	coretest.ToolSession(t, source.DB, "one", db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "a"})
	_, _, _ = toolSummaryChanges(t, source.DB, conversationdb.ConversationExportOptions{ToolSummaries: true})

	// The rebuilt archive stores more sessions than the one it replaces, then
	// takes over that archive's metadata.
	rebuilt := testDB(t)
	require.NoError(t, projectdb.New(rebuilt.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	for _, id := range []string{"one", "two", "three"} {
		coretest.ToolSession(t, rebuilt.DB, id, db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "a"})
	}
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))

	summaries, _, _ := toolSummaryChanges(t, rebuilt.DB, conversationdb.ConversationExportOptions{ToolSummaries: true})
	assert.Len(t, summaries, 3)
}

func TestConversationExportToolSummaryOfCopiedSession(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	coretest.ToolSession(t, source.DB, "copied", db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "a"})
	_, err := conversationdb.New(source.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)

	// A rebuilt archive is exporting from the start and copies sessions whose
	// source files are gone.
	destination := testDB(t)
	require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)

	summaries, _, _ := toolSummaryChanges(t, destination.DB, conversationdb.ConversationExportOptions{ToolSummaries: true})
	require.Contains(t, summaries, "copied")
	require.NotNil(t, summaries["copied"].ToolSummary)
	assert.Equal(t, []db.ConversationToolCategory{{Category: "Bash", Calls: 1}}, summaries["copied"].ToolSummary.Categories)
}
