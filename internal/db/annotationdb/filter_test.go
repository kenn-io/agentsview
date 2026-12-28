package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

func TestListSessionsHasSecret(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "leaky", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	// secret_leak_count is owned solely by the findings path; UpsertSession
	// (used by insertSession) does NOT persist it, so set it via the findings
	// API rather than the Session mutator.
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "leaky", nil, 3, "v"),
		"ReplaceSessionSecretFindings")
	coretest.InsertSession(t, d.DB, "clean", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	page, err := listingdb.New(d.DB).ListSessions(t.Context(), db.SessionFilter{HasSecret: true})
	require.NoError(t, err, "ListSessions")
	require.Len(t, page.Sessions, 1, "HasSecret filter")
	require.Equal(t, "leaky", page.Sessions[0].ID, "HasSecret filter")

	coretest.InsertSession(t, d.DB, "stale", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "stale", nil, 2, "old-rules"),
		"ReplaceSessionSecretFindings stale")
	current, err := listingdb.New(d.DB).ListSessions(t.Context(), db.SessionFilter{
		HasSecret:            true,
		SecretsRulesVersions: []string{"v"},
	})
	require.NoError(t, err, "ListSessions current rules")
	require.Len(t, current.Sessions, 1, "versioned HasSecret filter")
	require.Equal(t, "leaky", current.Sessions[0].ID, "versioned HasSecret filter")
}
