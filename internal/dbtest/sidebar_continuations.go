package dbtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func SeedSidebarContinuations(t *testing.T, d *db.DB) {
	t.Helper()
	seed := func(id, project, parent, date string, users int) {
		SeedSession(t, d, id, project, func(s *db.Session) {
			s.StartedAt = Ptr(date + "T00:00:00Z")
			s.EndedAt = s.StartedAt
			s.UserMessageCount = users
			s.MessageCount = 4
			if parent != "" {
				s.ParentSessionID = Ptr(parent)
				s.RelationshipType = "continuation"
			}
			if users == 2 {
				s.TerminationStatus = Ptr("clean")
			}
		})
	}
	seed("older", "resumed", "", "2026-01-01", 1)
	seed("newer", "resumed", "older", "2026-01-02", 2)
	_, err := d.SetSessionLabels(t.Context(), "newer", []string{"role=worker"})
	require.NoError(t, err)
	seed("trashed", "trash", "", "2026-01-01", 2)
	seed("survivor", "trash", "trashed", "2026-01-02", 2)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
	seed("loop-a", "loop", "loop-b", "2026-01-01", 1)
	seed("loop-b", "loop", "loop-a", "2026-01-01", 1)
	seed("outside", "loop", "loop-b", "2026-01-02", 2)
	seed("first", "chain", "", "2026-01-01", 2)
	seed("middle", "chain", "first", "2026-01-02", 1)
	seed("last", "chain", "middle", "2026-01-03", 2)
}

func AssertSidebarContinuations(t *testing.T, store interface {
	GetSidebarSessionIndex(context.Context, db.SessionFilter) (db.SidebarSessionIndex, error)
}) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		filter db.SessionFilter
		ids    []string
	}{
		{"loop", db.SessionFilter{Project: "loop", ExcludeOneShot: true}, nil},
		{"trash", db.SessionFilter{Project: "trash"}, []string{"survivor"}},
		{"one prompt", db.SessionFilter{Project: "resumed", ExcludeOneShot: true}, []string{"newer"}},
		{"date", db.SessionFilter{Project: "resumed", DateFrom: "2026-01-02"}, []string{"newer"}},
		{"middle", db.SessionFilter{Project: "chain", ExcludeOneShot: true}, []string{"first", "middle", "last"}},
		{"filtered ancestors", db.SessionFilter{Project: "chain", DateFrom: "2026-01-03"}, nil},
		{"label", db.SessionFilter{Project: "resumed", Labels: []string{"role=worker"}}, []string{"older", "newer"}},
		{"status", db.SessionFilter{Project: "resumed", Termination: "clean"}, []string{"newer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, limit := range []int{0, 10} {
				f := tc.filter
				f.Limit = limit
				page, err := store.GetSidebarSessionIndex(t.Context(), f)
				require.NoError(t, err)
				require.Equal(t, min(1, len(tc.ids)), page.Total, "limit %d", limit)
				var ids []string
				for _, row := range page.Sessions {
					ids = append(ids, row.ID)
				}
				require.ElementsMatch(t, tc.ids, ids, "limit %d", limit)
			}
		})
	}
}
