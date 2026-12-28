package listingdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// listSortedIDs returns the session IDs in the order ListSessions returns them.
func listSortedIDs(t *testing.T, d *Listing, f db.SessionFilter) []string {
	t.Helper()
	page, err := d.ListSessions(t.Context(), f)
	require.NoError(t, err, "ListSessions")
	ids := make([]string, len(page.Sessions))
	for i, s := range page.Sessions {
		ids[i] = s.ID
	}
	return ids
}

// TestListSessions_SortDefaultDirection verifies OrderBy with a nil Descending
// uses the sort key's canonical default: recent is descending (most recent
// first, the historical behavior), every other key is ascending.
func TestListSessions_SortDefaultDirection(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "a", "p", func(s *db.Session) {
		s.EndedAt = coretest.Ptr("2024-01-01T00:00:00Z")
		s.MessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "b", "p", func(s *db.Session) {
		s.EndedAt = coretest.Ptr("2024-02-01T00:00:00Z")
		s.MessageCount = 9
	})

	// recent default: newest first.
	assert.Equal(t, []string{"b", "a"},
		listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) { f.OrderBy = "recent" })))
	// empty OrderBy behaves like recent.
	assert.Equal(t, []string{"b", "a"},
		listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {})))
	// messages default: ascending (fewest first).
	assert.Equal(t, []string{"a", "b"},
		listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) { f.OrderBy = "messages" })))
}

// TestListSessions_SortPaginationWalk paginates through a non-default sort and
// asserts the full ordered set is returned exactly once.
func TestListSessions_SortPaginationWalk(t *testing.T) {
	d := testDB(t)
	const n = 7
	for i := 1; i <= n; i++ {
		coretest.InsertSession(t, d.DB, fmt.Sprintf("p%02d", i), "p", func(s *db.Session) {
			s.MessageCount = i * 3
		})
	}

	for _, desc := range []bool{false, true} {
		t.Run(fmt.Sprintf("desc=%v", desc), func(t *testing.T) {
			var got []string
			seen := map[string]bool{}
			cursor := ""
			for pages := 0; ; pages++ {
				require.LessOrEqual(t, pages, n+1, "pagination did not terminate")
				page, err := d.ListSessions(t.Context(), db.SessionFilter{
					Limit:      2,
					OrderBy:    "messages",
					Descending: coretest.Ptr(desc),
					Cursor:     cursor,
				})
				require.NoError(t, err, "ListSessions page")
				for _, s := range page.Sessions {
					require.False(t, seen[s.ID], "duplicate %s", s.ID)
					seen[s.ID] = true
					got = append(got, s.ID)
				}
				if page.NextCursor == "" {
					break
				}
				cursor = page.NextCursor
			}

			want := make([]string, n)
			for i := 1; i <= n; i++ {
				want[i-1] = fmt.Sprintf("p%02d", i)
			}
			if desc {
				want = coretest.Reversed(want)
			}
			assert.Equal(t, want, got, "walked order")
		})
	}
}

// TestListSessions_SortNullsLast verifies nullable sorts (health) place NULL
// rows last in both directions and that keyset pagination crosses the NULL
// boundary without dropping or duplicating rows.
func TestListSessions_SortNullsLast(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "h10", "p")
	coretest.UpdateSignals(t, d.DB, "h10", db.SessionSignalUpdate{HealthScore: coretest.Ptr(10)})
	coretest.InsertSession(t, d.DB, "h90", "p")
	coretest.UpdateSignals(t, d.DB, "h90", db.SessionSignalUpdate{HealthScore: coretest.Ptr(90)})
	coretest.InsertSession(t, d.DB, "hnull-a", "p") // health_score NULL
	coretest.InsertSession(t, d.DB, "hnull-b", "p") // health_score NULL

	// Ascending: non-null ascending, NULLs last (id ascending among NULLs).
	assert.Equal(t, []string{"h10", "h90", "hnull-a", "hnull-b"},
		listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
			f.OrderBy = "health"
			f.Descending = coretest.Ptr(false)
		})))
	// Descending: non-null descending, NULLs still last (id descending among NULLs).
	assert.Equal(t, []string{"h90", "h10", "hnull-b", "hnull-a"},
		listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
			f.OrderBy = "health"
			f.Descending = coretest.Ptr(true)
		})))

	// Paginate one row at a time to exercise the sentinel keyset across the
	// null boundary.
	var got []string
	cursor := ""
	for {
		page, err := d.ListSessions(t.Context(), db.SessionFilter{
			Limit: 1, OrderBy: "health", Descending: coretest.Ptr(false), Cursor: cursor,
		})
		require.NoError(t, err)
		for _, s := range page.Sessions {
			got = append(got, s.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Equal(t, []string{"h10", "h90", "hnull-a", "hnull-b"}, got, "paginated null walk")
}

// TestListSessions_CursorSortMismatch rejects a cursor reused under a different
// sort or direction, while accepting it under the same ordering.
func TestListSessions_CursorSortMismatch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for i := 1; i <= 4; i++ {
		coretest.InsertSession(t, d.DB, fmt.Sprintf("x%d", i), "p", func(s *db.Session) {
			s.MessageCount = i
		})
	}

	page, err := d.ListSessions(t.Context(), db.SessionFilter{
		Limit: 2, OrderBy: "messages", Descending: coretest.Ptr(false),
	})
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor, "expected a next cursor")
	cursor := page.NextCursor

	// Same sort + direction: accepted.
	_, err = d.ListSessions(t.Context(), db.SessionFilter{
		Limit: 2, OrderBy: "messages", Descending: coretest.Ptr(false), Cursor: cursor,
	})
	require.NoError(t, err, "same sort should accept cursor")

	// Different sort key: rejected.
	_, err = d.ListSessions(t.Context(), db.SessionFilter{
		Limit: 2, OrderBy: "failures", Descending: coretest.Ptr(false), Cursor: cursor,
	})
	require.ErrorIs(t, err, ErrInvalidCursor, "cross-sort cursor")

	// Same sort, flipped direction: rejected.
	_, err = d.ListSessions(t.Context(), db.SessionFilter{
		Limit: 2, OrderBy: "messages", Descending: coretest.Ptr(true), Cursor: cursor,
	})
	require.ErrorIs(t, err, ErrInvalidCursor, "flipped-direction cursor")
}

// TestListSessions_LegacyCursorRecent confirms a cursor minted in the old shape
// (only EndedAt/ID/Total, no Sort/Desc/Value) still paginates the recent order.
// This exercises the cur.Sort == "" backward-compatibility path directly, rather
// than a cursor produced by the current implementation.
func TestListSessions_LegacyCursorRecent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for i := 1; i <= 4; i++ {
		coretest.InsertSession(t, d.DB, fmt.Sprintf("rc%d", i), "p", func(s *db.Session) {
			s.EndedAt = coretest.Ptr(fmt.Sprintf("2024-0%d-01T00:00:00Z", i))
		})
	}
	page1, err := d.ListSessions(t.Context(), db.SessionFilter{Limit: 2})
	require.NoError(t, err)
	require.Equal(t, []string{"rc4", "rc3"}, idsOf(page1.Sessions))

	// Mint a legacy-shaped cursor by hand: no Sort/Desc/Value fields, just the
	// activity timestamp + id + total a pre-sort build would have produced.
	legacy, err := d.EncodeCursor(db.SessionCursor{
		EndedAt: "2024-03-01T00:00:00Z",
		ID:      "rc3",
		Total:   page1.Total,
	})
	require.NoError(t, err)
	cur, err := d.DecodeCursor(legacy)
	require.NoError(t, err)
	require.Empty(t, cur.Sort, "legacy cursor must carry no sort key")

	page2, err := d.ListSessions(t.Context(), db.SessionFilter{
		Limit: 2, Cursor: legacy,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"rc2", "rc1"}, idsOf(page2.Sessions))
}

func idsOf(sessions []db.Session) []string {
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

func TestListSessions_SortPaginationWalkInstants(t *testing.T) {
	d := testDB(t)
	for id, ts := range map[string]string{
		"whole": "2026-01-01T12:00:00Z",
		"a":     "2026-01-01T12:00:00.1231Z",
		"b":     "2026-01-01T12:00:00.1231Z",
		"last":  "2026-01-01T12:00:00.1234Z",
	} {
		coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) { s.StartedAt = &ts; s.EndedAt = &ts })
	}
	coretest.InsertSession(t, d.DB, "message", "p", func(s *db.Session) { s.StartedAt = coretest.Ptr("2026-01-01T11:00:00Z") })
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "message", Role: "user", Content: "first", Timestamp: "2026-01-01T12:00:00.123Z"},
		db.Message{SessionID: "message", Ordinal: 1, Role: "assistant", Content: "second", Timestamp: "2026-01-01T12:00:00.1232Z"})
	for key, want := range map[string][]string{
		"recent":  {"whole", "a", "b", "message", "last"},
		"started": {"message", "whole", "a", "b", "last"},
	} {
		for _, desc := range []bool{false, true} {
			if desc {
				want = coretest.Reversed(want)
			}
			f := db.SessionFilter{Limit: 1, OrderBy: key, Descending: &desc}
			for _, id := range want {
				page, err := d.ListSessions(t.Context(), f)
				require.NoError(t, err)
				require.Equal(t, []string{id}, idsOf(page.Sessions), "%s desc=%v", key, desc)
				f.Cursor = page.NextCursor
			}
			require.Empty(t, f.Cursor)
		}
	}
}

func TestEncodeCursorRejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	cursor, err := testDB(t).EncodeCursor(db.SessionCursor{ID: "s1", Value: "\xff"})
	require.Error(t, err)
	assert.Empty(t, cursor)
}
