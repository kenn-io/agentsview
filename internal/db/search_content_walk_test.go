package db

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContentSessionsLazyOrderAndSnapshot(t *testing.T) {
	oldPage := ContentSessionPage
	t.Cleanup(func() { ContentSessionPage = oldPage })
	for _, narrow := range []bool{false, true} {
		t.Run(fmt.Sprintf("narrow=%t", narrow), func(t *testing.T) {
			d := testDB(t)
			seedRecencyOrderSessions(t, d)
			if narrow {
				narrowSearchRecencyIndex(t, d)
				snapshot, err := d.BeginMessageSnapshot(t.Context())
				require.NoError(t, err)
				defer snapshot.Close()
				sessions, err := NewContentSessions(t.Context(), snapshot.Tx, ContentSearchFilter{IncludeOneShot: true})
				require.NoError(t, err)
				assert.True(t, sessions.Done)
				return
			}
			for _, page := range []int{1, 2, 3} {
				ContentSessionPage = page
				for _, f := range []ContentSearchFilter{
					{IncludeOneShot: true},
					{Project: "p", Agent: "claude", ExcludeSessionIDs: []string{"tie-a"}, IncludeOneShot: true},
					{Project: "missing", IncludeOneShot: true},
				} {
					want := listScopeIDs(t, d, f)
					snapshot, err := d.BeginMessageSnapshot(t.Context())
					require.NoError(t, err)
					sessions, err := NewContentSessions(t.Context(), snapshot.Tx, f)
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
		ContentSessionPage = 1
		d := testDB(t)
		seedRecencyOrderSessions(t, d)
		snapshot, err := d.BeginMessageSnapshot(t.Context())
		require.NoError(t, err)
		defer snapshot.Close()
		sessions, err := NewContentSessions(t.Context(), snapshot.Tx, ContentSearchFilter{IncludeOneShot: true})
		require.NoError(t, err)
		_, ok, err := sessions.At(t.Context(), 0)
		require.NoError(t, err)
		require.True(t, ok)
		day := "2024-03-01T10:00:00Z"
		require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "new", Project: "p", Agent: "claude", StartedAt: &day, MessageCount: 2, UserMessageCount: 2}))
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
	materialized := SubstringFilter{sessions: "SELECT session_id FROM messages"}
	for _, tc := range []struct {
		name string
		f    ContentSearchFilter
		c    SubstringCandidateFilters
		want bool
	}{
		{"empty", ContentSearchFilter{Sources: []string{"messages"}}, SubstringCandidateFilters{Message: SubstringFilter{Empty: true}}, true},
		{"materialized", ContentSearchFilter{Sources: []string{"messages"}}, SubstringCandidateFilters{Message: materialized}, true},
		{"scan", ContentSearchFilter{Sources: []string{"messages"}}, SubstringCandidateFilters{}, false},
		{"live match", ContentSearchFilter{Sources: []string{"messages"}}, SubstringCandidateFilters{Message: SubstringFilter{SQL: " AND +m.id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH ?)", Args: []any{"needle"}}}, false},
		{"missing tool index", ContentSearchFilter{Sources: []string{"messages", "tool_input"}}, SubstringCandidateFilters{Message: materialized}, false},
		{"too many rows", ContentSearchFilter{Sources: []string{"messages"}}, SubstringCandidateFilters{Message: SubstringFilter{sessions: "SELECT session_id FROM messages", rows: SubstringMaterializeLimit + 1}}, false},
		{"combined rows", ContentSearchFilter{Sources: []string{"messages", "thinking"}}, SubstringCandidateFilters{Message: SubstringFilter{sessions: "SELECT session_id FROM messages", rows: SubstringMaterializeLimit}, Thinking: SubstringFilter{sessions: "SELECT session_id FROM messages", rows: 1}}, false},
		{"standalone output needs message candidates", ContentSearchFilter{Sources: []string{"tool_result"}}, SubstringCandidateFilters{ToolResult: materialized, ToolEvent: materialized}, false},
		{"failed events only", ContentSearchFilter{Sources: []string{"tool_result"}, FailedOnly: true}, SubstringCandidateFilters{ToolEvent: materialized}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.c.SessionNarrower(tc.f, [][]string{{"needle"}}, nil) != nil)
		})
	}
}

func TestNarrowSessionScopeAndOrder(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct{ id, project, ended string }{
		{"a", "wanted", "2026-01-02T00:00:00Z"},
		{"b", "wanted", "2026-01-02T00:00:00Z"},
		{"c", "wanted", ""},
		{"d", "other", "2026-01-03T00:00:00Z"},
	} {
		insertSession(t, d, tc.id, tc.project, func(s *Session) {
			if tc.ended != "" {
				s.StartedAt = &tc.ended
				s.EndedAt = &tc.ended
			}
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, tc.id, []Message{{SessionID: tc.id, Role: "user", Content: "needle"}}))
	}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	f := ContentSearchFilter{Project: "wanted", Sources: []string{"messages"}, IncludeOneShot: true, IncludeAutomated: true}
	sessions, err := NewContentSessions(ctx, snapshot.Tx, f)
	require.NoError(t, err)
	c := SubstringCandidateFilters{Sessions: sessions, Message: SubstringFilter{sessions: "SELECT session_id FROM messages"}}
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
	c.Sessions, err = NewContentSessions(ctx, snapshot.Tx, f)
	require.NoError(t, err)
	assert.True(t, c.Sessions.Done)
	got, narrowed, err = c.SessionNarrower(f, [][]string{nil}, nil)(ctx, snapshot.Tx, nil)
	require.True(t, narrowed)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "b", got[0].ID)
}
