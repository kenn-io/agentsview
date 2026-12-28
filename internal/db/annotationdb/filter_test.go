package annotationdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSidebarSessionIndexStarredIncludesStarredDescendantRoot(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "unstarred-newer", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-20T00:00:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	rootID := "root"
	coretest.InsertSession(t, d.DB, rootID, "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-01T00:00:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "starred-child", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-10T00:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = &rootID
		s.RelationshipType = "subagent"
	})
	ok, err := d.StarSession(t.Context(), "starred-child")
	require.NoError(t, err, "StarSession")
	require.True(t, ok, "starred-child should exist")

	index, err := listingdb.New(d.DB).GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		Starred: true,
		Limit:   1,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	require.Empty(t, index.NextCursor)
	require.Equal(t, 1, index.Total, "total starred root groups")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "starred-child"})
}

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
