package artifactdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestLoadSessionPushDataExactLiveSession(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"parent", "trashed"} {
		_, write := coretest.SessionPushFixture(id)
		write.Session.FirstMessage = coretest.Ptr("first snapshot")
		write.Session.SessionName = coretest.Ptr("agent title")
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
		require.NoError(t, err)
	}
	require.NoError(t, d.RenameSession(ctx, "parent", coretest.Ptr("local title")))
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"))
	for _, id := range []string{"missing", "pare", "trashed"} {
		session, data, err := d.LoadSessionPushData(ctx, id, SmallArtifactExportLoadLimits())
		require.NoError(t, err)
		assert.Nil(t, session)
		assert.Empty(t, data.Messages)
	}
	session, data, err := d.LoadSessionPushData(ctx, "parent", SmallArtifactExportLoadLimits())
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "parent", session.ID)
	assert.Equal(t, coretest.Ptr("local title"), session.DisplayName, "keep agent and local names separate for export")
	assert.Equal(t, coretest.Ptr("agent title"), session.SessionName)
	require.Len(t, data.Messages, 1)
	assert.Equal(t, "parent", data.Messages[0].SessionID)
	require.Len(t, data.UsageEvents, 1)
	assert.Equal(t, "parent", data.UsageEvents[0].SessionID)
	limits := SmallArtifactExportLoadLimits()
	limits.MessageBytes = 1
	_, _, err = d.LoadSessionPushData(ctx, "parent", limits)
	require.ErrorIs(t, err, ErrArtifactExportLimit)
}

// A push carries the links the parser recorded, as an export does. The
// receiver derives prompt links from the pushed messages itself.
func TestLoadSessionPushDataCarriesStructuredPRLinks(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	recorded, ok := parser.NewPRLink("https://github.com/o/r/pull/1", "o/r", 1)
	require.True(t, ok)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude", PRLinks: []db.PRLink{recorded},
	}))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "session", []db.Message{
		{SessionID: "session", Ordinal: 1, Role: "user", Content: "review https://github.com/o/r/pull/8"},
	}))

	session, _, err := d.LoadSessionPushData(t.Context(), "session", SmallArtifactExportLoadLimits())

	require.NoError(t, err)
	require.NotNil(t, session)
	require.Len(t, session.PRLinks, 1)
	assert.Equal(t, "https://github.com/o/r/pull/1", session.PRLinks[0].URL)
}
