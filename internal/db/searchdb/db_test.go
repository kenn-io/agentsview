package searchdb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSearchBasic(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)

	coretest.InsertSession(t, d.DB, "s1", "p", func(s *db.Session) {
		s.MessageCount = 2
	})

	m1 := coretest.UserMsg("s1", 0, "Fix the authentication bug")
	m2 := coretest.AsstMsgAt("s1", 1, "Looking at the auth module",
		coretest.TsZeroS1)

	coretest.InsertMessages(t, d.DB, m1, m2)

	page, err := d.Search(t.Context(), db.SearchFilter{
		Query: "authentication",
		Limit: 10,
	})
	coretest.RequireNoError(t, err, "Search")
	require.Len(t, page.Results, 1, "len")
	assert.Equal(t, "s1", page.Results[0].SessionID, "session_id")
}

func TestSearchExcludesSystemMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)

	coretest.InsertSession(t, d.DB, "s1", "p", func(s *db.Session) {
		s.MessageCount = 3
	})

	m1 := coretest.UserMsg("s1", 0, "unique searchterm here")
	m2 := coretest.UserMsg("s1", 1, "system unique searchterm notice")
	m2.IsSystem = true
	m3 := coretest.AsstMsg("s1", 2, "response to user")

	coretest.InsertMessages(t, d.DB, m1, m2, m3)

	page, err := d.Search(t.Context(), db.SearchFilter{
		Query: "searchterm",
		Limit: 10,
	})
	coretest.RequireNoError(t, err, "Search")
	// Only the non-system message should appear
	require.Len(t, page.Results, 1, "got")
	assert.Equal(t, 0, page.Results[0].Ordinal, "ordinal")
}

func TestFTSBackfill(t *testing.T) {
	t.Parallel()
	dCheck := testDB(t)
	coretest.RequireFTS(t, dCheck.DB)
	dCheck.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "backfill.db")

	// 1. Create DB and drop FTS to simulate "old" DB or broken state
	d1, err := db.Open(t.Context(), path)
	coretest.RequireNoError(t, err, "Open 1")
	// Use writer directly to ensure it happens
	w := d1.Writer()
	_, err = w.Exec(t.Context(), "DROP TABLE IF EXISTS messages_fts")
	require.NoError(t, err, "dropping fts")
	// Also drop triggers, otherwise inserts will fail
	for _, tr := range []string{"messages_ai", "messages_ad", "messages_au"} {
		_, err := w.Exec(t.Context(), "DROP TRIGGER IF EXISTS "+tr)
		require.NoError(t, err, "dropping trigger %s", tr)
	}

	// 2. Insert messages while FTS is missing
	coretest.InsertSession(t, d1, "s1", "proj")
	coretest.InsertMessages(t, d1, coretest.UserMsg("s1", 0, "unique_keyword"))

	err = d1.Close()
	require.NoError(t, err, "Close 1")

	// 3. Re-open. This should detect missing FTS, create it, and backfill.
	d2Core, err := db.Open(t.Context(), path)
	d2 := New(d2Core)
	coretest.RequireNoError(t, err, "Open 2")
	defer d2.Close()

	require.True(t, d2.HasFTS(t.Context()), "FTS should be available after re-open")

	// 4. Verify search finds the message
	page, err := d2.Search(t.Context(), db.SearchFilter{
		Query: "unique_keyword",
		Limit: 1,
	})
	coretest.RequireNoError(t, err, "Search")
	require.Len(t, page.Results, 1, "len")
	assert.Equal(t, "s1", page.Results[0].SessionID, "result session_id")
}
