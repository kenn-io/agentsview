package annotationdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func seedExtractCandidate(
	t *testing.T, d *Annotation, id string, endedAgo time.Duration, mutate func(*db.Session),
) {
	t.Helper()

	ended := time.Now().Add(-endedAgo).UTC().Format("2006-01-02T15:04:05.000Z")
	s := db.Session{
		ID:           id,
		Project:      "proj",
		Machine:      coretest.DefaultMachine,
		Agent:        coretest.DefaultAgent,
		EndedAt:      &ended,
		MessageCount: 3,
	}
	if mutate != nil {
		mutate(&s)
	}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	// Mark the session cleanly scanned under the test rules version;
	// eligibility requires a current scan, not just a zero leak count.
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), id, nil, 0, "rules-v1"))
	_, err := d.Writer().ExecContext(t.Context(),
		"UPDATE sessions SET local_modified_at = datetime('now', '-1 second') WHERE id = ?", id)
	require.NoError(t, err)
}

func TestReplaceSessionContentEndsScanStamped(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seedExtractCandidate(t, d, "sess-1", 2*time.Hour, nil)
	msgs := []db.Message{{SessionID: "sess-1", Ordinal: 0, Role: "user", Content: "hi"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))

	// The full-replace path persists messages, signals, and findings in one
	// transaction; the mid-transaction invalidation must not leak out.
	require.NoError(t, d.ReplaceSessionContent(ctx, "sess-1",
		[]db.Message{
			{SessionID: "sess-1", Ordinal: 0, Role: "user", Content: "hello"},
		},
		db.SessionSignalUpdate{SecretsRulesVersion: "rules-v2"},
		nil,
	))
	session, err := d.GetSession(ctx, "sess-1")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "rules-v2", session.SecretsRulesVersion,
		"an atomic content replace carries its own scan stamp")
}
