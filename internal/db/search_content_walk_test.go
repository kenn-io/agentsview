package db_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestContentSessionsLazyOrderAndSnapshot(t *testing.T) {
	oldPage := db.ContentSessionPage
	t.Cleanup(func() { db.ContentSessionPage = oldPage })
	for _, narrow := range []bool{false, true} {
		t.Run(fmt.Sprintf("narrow=%t", narrow), func(t *testing.T) {
			d := coretest.Open(t)
			coretest.SeedRecencyOrderSessions(t, d)
			if narrow {
				coretest.NarrowSearchRecencyIndex(t, d)
				snapshot, err := d.BeginMessageSnapshot(t.Context())
				require.NoError(t, err)
				defer snapshot.Close()
				sessions, err := db.NewContentSessions(t.Context(), snapshot.Tx, db.ContentSearchFilter{IncludeOneShot: true})
				require.NoError(t, err)
				assert.True(t, sessions.Done)
				return
			}
			for _, page := range []int{1, 2, 3} {
				db.ContentSessionPage = page
				for _, f := range []db.ContentSearchFilter{
					{IncludeOneShot: true},
					{Project: "p", Agent: "claude", ExcludeSessionIDs: []string{"tie-a"}, IncludeOneShot: true},
					{Project: "missing", IncludeOneShot: true},
				} {
					want := listScopeIDs(t, d, f)
					snapshot, err := d.BeginMessageSnapshot(t.Context())
					require.NoError(t, err)
					sessions, err := db.NewContentSessions(t.Context(), snapshot.Tx, f)
					require.NoError(t, err)
					got := make([]string, 0)
					for i := 0; ; i++ {
						item, ok, err := sessions.At(t.Context(), i)
						require.NoError(t, err)
						if !ok {
							break
						}
						got = append(got, item.ID)
					}
					assert.Equal(t, want, got)
					require.NoError(t, snapshot.Close())
				}
			}
		})
	}
	t.Run("snapshot", func(t *testing.T) {
		db.ContentSessionPage = 1
		d := coretest.Open(t)
		coretest.SeedRecencyOrderSessions(t, d)
		snapshot, err := d.BeginMessageSnapshot(t.Context())
		require.NoError(t, err)
		defer snapshot.Close()
		sessions, err := db.NewContentSessions(t.Context(), snapshot.Tx, db.ContentSearchFilter{IncludeOneShot: true})
		require.NoError(t, err)
		_, ok, err := sessions.At(t.Context(), 0)
		require.NoError(t, err)
		require.True(t, ok)
		day := "2024-03-01T10:00:00Z"
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "new", Project: "p", Agent: "claude", StartedAt: &day, MessageCount: 2, UserMessageCount: 2}))
		for i := 0; ; i++ {
			_, ok, err := sessions.At(t.Context(), i)
			require.NoError(t, err)
			if !ok {
				break
			}
		}
		assert.Len(t, sessions.Items, 6)
	})
}

func TestSubstringSessionNarrowerBranches(t *testing.T) {
	materialized := db.MaterializedSubstringFilterForTest("SELECT session_id FROM messages", 0)
	for _, tc := range []struct {
		name string
		f    db.ContentSearchFilter
		c    db.SubstringCandidateFilters
		want bool
	}{
		{"empty", db.ContentSearchFilter{Sources: []string{"messages"}}, db.SubstringCandidateFilters{Message: db.SubstringFilter{Empty: true}}, true},
		{"materialized", db.ContentSearchFilter{Sources: []string{"messages"}}, db.SubstringCandidateFilters{Message: materialized}, true},
		{"scan", db.ContentSearchFilter{Sources: []string{"messages"}}, db.SubstringCandidateFilters{}, false},
		{"live match", db.ContentSearchFilter{Sources: []string{"messages"}}, db.SubstringCandidateFilters{Message: db.SubstringFilter{SQL: " AND +m.id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH ?)", Args: []any{"needle"}}}, false},
		{"missing tool index", db.ContentSearchFilter{Sources: []string{"messages", "tool_input"}}, db.SubstringCandidateFilters{Message: materialized}, false},
		{"too many rows", db.ContentSearchFilter{Sources: []string{"messages"}}, db.SubstringCandidateFilters{Message: db.MaterializedSubstringFilterForTest("SELECT session_id FROM messages", db.SubstringMaterializeLimit+1)}, false},
		{"combined rows", db.ContentSearchFilter{Sources: []string{"messages", "thinking"}}, db.SubstringCandidateFilters{Message: db.MaterializedSubstringFilterForTest("SELECT session_id FROM messages", db.SubstringMaterializeLimit), Thinking: db.MaterializedSubstringFilterForTest("SELECT session_id FROM messages", 1)}, false},
		{"standalone output needs message candidates", db.ContentSearchFilter{Sources: []string{"tool_result"}}, db.SubstringCandidateFilters{ToolResult: materialized, ToolEvent: materialized}, false},
		{"failed events only", db.ContentSearchFilter{Sources: []string{"tool_result"}, FailedOnly: true}, db.SubstringCandidateFilters{ToolEvent: materialized}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.c.SessionNarrower(tc.f, [][]string{{"needle"}}, nil) != nil)
		})
	}
}

func TestNarrowSessionScopeAndOrder(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	for _, tc := range []struct{ id, project, ended string }{
		{"a", "wanted", "2026-01-02T00:00:00Z"},
		{"b", "wanted", "2026-01-02T00:00:00Z"},
		{"c", "wanted", ""},
		{"d", "other", "2026-01-03T00:00:00Z"},
	} {
		coretest.InsertSession(t, d, tc.id, tc.project, func(s *db.Session) {
			if tc.ended != "" {
				s.StartedAt = &tc.ended
				s.EndedAt = &tc.ended
			}
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, tc.id, []db.Message{{SessionID: tc.id, Role: "user", Content: "needle"}}))
	}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	f := db.ContentSearchFilter{Project: "wanted", Sources: []string{"messages"}, IncludeOneShot: true, IncludeAutomated: true}
	sessions, err := db.NewContentSessions(ctx, snapshot.Tx, f)
	require.NoError(t, err)
	c := db.SubstringCandidateFilters{Sessions: sessions, Message: db.MaterializedSubstringFilterForTest("SELECT session_id FROM messages", 0)}
	narrow := c.SessionNarrower(f, [][]string{nil}, nil)
	got, narrowed, err := narrow(ctx, snapshot.Tx, []string{"a"})
	require.True(t, narrowed)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "b", got[0].ID)
	assert.Equal(t, "c", got[1].ID)
	got, narrowed, err = narrow(ctx, snapshot.Tx, []string{"a", "b", "c", "d"})
	require.True(t, narrowed)
	require.NoError(t, err)
	assert.Empty(t, got)
	f.SessionID = "b"
	c.Sessions, err = db.NewContentSessions(ctx, snapshot.Tx, f)
	require.NoError(t, err)
	assert.True(t, c.Sessions.Done)
	got, narrowed, err = c.SessionNarrower(f, [][]string{nil}, nil)(ctx, snapshot.Tx, nil)
	require.True(t, narrowed)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "b", got[0].ID)
}

func listScopeIDs(t *testing.T, d *db.DB, f db.ContentSearchFilter) []string {
	t.Helper()
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer func() { _ = snapshot.Close() }()
	where, args := db.ContentScopeWhere(f)
	sessions, _, err := db.ListScopeSessions(t.Context(), snapshot.Tx, where, args, f.SessionID, 0)
	require.NoError(t, err)
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}
