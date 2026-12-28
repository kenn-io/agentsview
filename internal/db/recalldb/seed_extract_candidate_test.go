package recalldb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func seedExtractCandidate(
	t *testing.T, d *db.DB, id string, endedAgo time.Duration, mutate func(*db.Session),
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
	require.NoError(t, annotationdb.New(d).ReplaceSessionSecretFindings(t.Context(), id, nil, 0, "rules-v1"))
	_, err := d.Writer().ExecContext(t.Context(),
		"UPDATE sessions SET local_modified_at = datetime('now', '-1 second') WHERE id = ?", id)
	require.NoError(t, err)
}
