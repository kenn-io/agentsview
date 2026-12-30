package usagedb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionPushRejectsDirectTranscriptMutation(t *testing.T) {
	for _, mode := range []string{"batch", "append", "replace", "replace content", "incremental", "usage", "plan", "total", "staged"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			receipt, write := coretest.SessionPushFixture("reserved")
			_, err := d.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			if strings.HasPrefix(mode, "staged") {
				require.NoError(t, d.UpsertParserCheckpoint(t.Context(), db.ParserCheckpoint{SessionID: "reserved", Agent: "claude", FilePath: "fixture", Offset: 10}, db.ParserCheckpointBlobs{Cursor: []byte("cursor"), HashState: []byte("hash")}))
			}
			before, err := d.GetSessionFull(t.Context(), "reserved")
			require.NoError(t, err)
			checkpoint, hasCheckpoint, err := d.GetParserCheckpoint(t.Context(), "reserved")
			require.NoError(t, err)
			blobs, hasBlobs, err := d.GetParserCheckpointBlobs(t.Context(), "reserved")
			require.NoError(t, err)
			switch mode {
			case "batch":
				_, replacement := coretest.SessionPushFixture("reserved")
				replacement.Messages[0].Content = "ordinary source replacement"
				_, err = d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{replacement})
			case "append":
				err = d.InsertMessages(t.Context(), []db.Message{{SessionID: "reserved", Ordinal: 1, Role: "assistant", Content: "new content"}})
			case "replace":
				err = d.ReplaceSessionMessages(t.Context(), "reserved", []db.Message{{SessionID: "reserved", Ordinal: 0, Role: "user", Content: "replacement"}})
			case "replace content":
				err = d.ReplaceSessionContent(t.Context(), "reserved", []db.Message{{SessionID: "reserved", Ordinal: 0, Role: "user", Content: "replacement"}}, db.SessionSignalUpdate{}, nil)
			case "incremental":
				err = d.UpdateSessionIncremental(t.Context(), "reserved", db.IncrementalSessionUpdate{MsgCount: 99})
			case "usage":
				err = d.ReplaceSessionUsageEvents(t.Context(), "reserved", []db.UsageEvent{{SessionID: "reserved", Source: "session", Model: "model", InputTokens: 999}})
			case "plan":
				err = d.ReplaceSessionPlanUsage(t.Context(), "reserved", &db.SessionPlanUsage{HasPlanUsage: true, DataStatus: "available"})
			case "total":
				err = d.ReplaceSessionUsageTotal(t.Context(), "reserved", &db.SessionUsageTotal{Source: "claude_cost_state", Models: []db.SessionUsageTotalModel{{Model: "model", InputTokens: 999}}})
			case "staged":
				messages := []db.Message{{SessionID: "reserved", Ordinal: 0, Role: "user", Content: "replacement"}}
				err = d.ReplaceSessionContentStaged(t.Context(), "reserved", messages, coretest.NewScratchStagedResults(t), nil, nil)
			}
			require.ErrorIs(t, err, db.ErrSessionPushConflict)
			messages, err := d.GetAllMessages(t.Context(), "reserved")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "first snapshot", messages[0].Content)
			coretest.RequireSessionPushReceipt(t, d.DB, "reserved")
			after, err := d.GetSessionFull(t.Context(), "reserved")
			require.NoError(t, err)
			assert.Equal(t, before, after)
			afterCheckpoint, afterHasCheckpoint, err := d.GetParserCheckpoint(t.Context(), "reserved")
			require.NoError(t, err)
			assert.Equal(t, hasCheckpoint, afterHasCheckpoint)
			assert.Equal(t, checkpoint, afterCheckpoint)
			afterBlobs, afterHasBlobs, err := d.GetParserCheckpointBlobs(t.Context(), "reserved")
			require.NoError(t, err)
			assert.Equal(t, hasBlobs, afterHasBlobs)
			assert.Equal(t, blobs, afterBlobs)
		})
	}
}
