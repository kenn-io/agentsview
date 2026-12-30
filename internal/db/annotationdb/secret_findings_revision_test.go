package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestReplaceSessionSecretFindingsAtRevisionSkipsChangedTranscript(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "proj", func(s *db.Session) { s.MessageCount = 1 })
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s", 0, "hello"))
	before, err := d.GetSessionFull(ctx, "s")
	require.NoError(t, err)

	// A newer scan's findings are saved first.
	require.NoError(t, d.ReplaceSessionSecretFindings(ctx, "s",
		[]db.SecretFinding{{RuleName: "new", Confidence: "definite", LocationKind: "message"}}, 1, "v2"))
	// Re-uploading the transcript moves its revision.
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s", 1, "changed"))
	after, err := d.GetSessionFull(ctx, "s")
	require.NoError(t, err)
	require.NotEqual(t, before.TranscriptRevision, after.TranscriptRevision)

	saved, err := d.ReplaceSessionSecretFindingsAtRevision(ctx, "s", nil, 0, "v1", before.TranscriptRevision)
	require.NoError(t, err)
	assert.False(t, saved)
	findings, err := d.SessionSecretFindings(ctx, "s")
	require.NoError(t, err)
	assert.Len(t, findings, 1, "newer findings stay")
	var version string
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		"SELECT secrets_rules_version FROM sessions WHERE id = 's'").Scan(&version))
	assert.NotEqual(t, "v1", version, "the stale scan does not mark the session scanned")

	saved, err = d.ReplaceSessionSecretFindingsAtRevision(ctx, "s", nil, 0, "v1", after.TranscriptRevision)
	require.NoError(t, err)
	assert.True(t, saved)
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		"SELECT secrets_rules_version FROM sessions WHERE id = 's'").Scan(&version))
	assert.Equal(t, "v1", version)
}
