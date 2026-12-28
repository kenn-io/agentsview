package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
)

// toolSummaryChanges walks to the checkpoint in pages of limit and returns the
// tool summary changes by session, failing on a session listed twice.
func toolSummaryChanges(t *testing.T, d *db.DB, opts conversationdb.ConversationExportOptions) (map[string]db.ConversationChange, []db.ConversationChange, string) {
	t.Helper()
	summaries := map[string]db.ConversationChange{}
	var others []db.ConversationChange
	for {
		page, err := conversationdb.New(d).ExportConversationChanges(t.Context(), opts)
		require.NoError(t, err)
		if opts.Limit > 0 {
			require.LessOrEqual(t, len(page.Changes), opts.Limit, "summaries count toward the page limit")
		}
		for _, change := range page.Changes {
			if change.Type != "tool_summary" {
				others = append(others, change)
				continue
			}
			require.NotContains(t, summaries, change.SessionID, "one walk lists a session's summary once")
			summaries[change.SessionID] = change
		}
		if page.Checkpoint != "" {
			return summaries, others, page.Checkpoint
		}
		require.NotEmpty(t, page.NextCursor)
		opts.Checkpoint, opts.Cursor = "", page.NextCursor
	}
}
