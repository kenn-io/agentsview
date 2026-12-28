package recalldb

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestUsageArchiveRefusesDerivedText(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)

	_, err := database.InsertInsight(t.Context(), db.Insight{
		Type: "daily", DateFrom: "2026-08-31", DateTo: "2026-08-31",
		Agent: "claude", Content: "summary quoting transcript text",
	})
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)

	entry := RecallEntry{
		ID: "entry-1", Type: "fact", Scope: "project", Status: "accepted",
		Title: "build tool", Body: "the build tool is missing",
		Project: "project", Agent: "claude", SourceSessionID: "session",
	}
	_, err = database.InsertRecallEntry(t.Context(), entry)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	_, err = database.InsertExtractedRecallEntries(
		t.Context(), []RecallEntry{entry},
	)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	_, err = database.ImportAcceptedRecallEntriesJSONL(
		t.Context(), strings.NewReader(""),
	)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)

	_, err = database.CommitExtractedUnit(
		t.Context(), ExtractUnitCommit{},
	)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	_, err = database.IngestEvalTrajectory(
		t.Context(), EvalTrajectoryIngest{},
	)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	_, err = database.RecordRecallQueryEvent(
		t.Context(), RecallQueryEvent{Query: "private query"},
	)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, coretest.OpenUnmanaged(t, sourcePath, "source").Close())
	require.ErrorIs(t, database.CopyInsightsFrom(t.Context(), sourcePath),
		db.ErrArchiveContentExcluded)
	require.ErrorIs(t, database.CopyRecallEntriesFrom(t.Context(), sourcePath),
		db.ErrArchiveContentExcluded)

	insights, err := database.ListInsights(t.Context(), db.InsightFilter{})
	require.NoError(t, err)
	assert.Empty(t, insights)

	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "pinned", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt, MessageCount: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "pinned", Ordinal: 0, Role: "assistant", Model: "model-a",
	}}))
	pinnable, err := database.GetAllMessages(t.Context(), "pinned")
	require.NoError(t, err)
	require.Len(t, pinnable, 1)
	note := "the token was sk-live-123"
	_, err = database.PinMessage(t.Context(), "pinned", pinnable[0].ID, &note)
	require.NoError(t, err)
	pins, err := database.ListPinnedMessages(t.Context(), "pinned", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Nil(t, pins[0].Note, "a usage archive keeps the pin but not its text")

	transcripts := testDB(t)
	transcripts.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err = transcripts.InsertInsight(t.Context(), db.Insight{
		Type: "daily", DateFrom: "2026-08-31", DateTo: "2026-08-31",
		Agent: "claude", Content: "summary",
	})
	require.NoError(t, err, "the transcripts policy keeps insights")
}
