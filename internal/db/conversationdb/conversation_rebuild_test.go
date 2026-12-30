package conversationdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
)

func TestConversationExportToolSummaryAfterRebuildListsEverySession(t *testing.T) {
	t.Parallel()
	source := coretest.Open(t)
	coretest.ToolSession(t, source, "one", db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "a"})
	_, _, _ = conversationdb.ToolSummaryChanges(t, conversationdb.New(source), conversationdb.ConversationExportOptions{ToolSummaries: true})

	// The rebuilt archive stores more sessions than the one it replaces, then
	// takes over that archive's metadata.
	rebuilt := coretest.Open(t)
	require.NoError(t, projectdb.New(rebuilt).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	for _, id := range []string{"one", "two", "three"} {
		coretest.ToolSession(t, rebuilt, id, db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "a"})
	}
	require.NoError(t, rebuilddb.New(rebuilt).CopySessionMetadataFrom(t.Context(), source.Path()))

	summaries, _, _ := conversationdb.ToolSummaryChanges(t, conversationdb.New(rebuilt), conversationdb.ConversationExportOptions{ToolSummaries: true})
	assert.Len(t, summaries, 3)
}

func TestConversationExportToolSummaryOfCopiedSession(t *testing.T) {
	t.Parallel()
	source := coretest.Open(t)
	coretest.ToolSession(t, source, "copied", db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "a"})
	_, err := conversationdb.New(source).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)

	// A rebuilt archive is exporting from the start and copies sessions whose
	// source files are gone.
	destination := coretest.Open(t)
	require.NoError(t, projectdb.New(destination).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	_, err = rebuilddb.New(destination).CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)

	summaries, _, _ := conversationdb.ToolSummaryChanges(t, conversationdb.New(destination), conversationdb.ConversationExportOptions{ToolSummaries: true})
	require.Contains(t, summaries, "copied")
	require.NotNil(t, summaries["copied"].ToolSummary)
	assert.Equal(t, []db.ConversationToolCategory{{Category: "Bash", Calls: 1}}, summaries["copied"].ToolSummary.Categories)
}

func TestCompactPrunesConversationTombstones(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	conversationdb.SeedConversationTombstones(t, conversationdb.New(d))
	_, removed := coretest.ConversationTombstoneCounts(t, d)
	require.Positive(t, removed)

	_, err := rebuilddb.New(d).Compact(t.Context(), rebuilddb.CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err)

	live, removed := coretest.ConversationTombstoneCounts(t, d)
	assert.Equal(t, 2, live)
	assert.Zero(t, removed)
}

func TestConversationChurnScanExcludedFromRebuild(t *testing.T) {
	t.Parallel()
	source := coretest.Open(t)
	conversationdb.SeedConversationTombstones(t, conversationdb.New(source))
	_, err := conversationdb.New(source).PruneChurnedConversationTombstones(t.Context())
	require.NoError(t, err)
	rebuilt := coretest.Open(t)
	require.NoError(t, rebuilddb.New(rebuilt).CopySessionMetadataFrom(t.Context(), source.Path()))
	var count int
	require.NoError(t, rebuilt.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key = ?`, conversationdb.ConversationChurnScanKey).Scan(&count))
	assert.Zero(t, count)
}
