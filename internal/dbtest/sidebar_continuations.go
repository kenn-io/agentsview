package dbtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

func SeedSidebarContinuations(t *testing.T, d *archivedb.DB) {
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
	seed("first", "chain", "", "2026-01-01", 2)
	seed("middle", "chain", "first", "2026-01-02", 1)
	seed("last", "chain", "middle", "2026-01-03", 2)
	seed("binned", "binned", "", "2026-01-01", 2)
	seed("hidden", "binned", "binned", "2026-01-02", 1)
	seed("kept", "binned", "hidden", "2026-01-03", 2)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "binned"))
	seed("old", "purged", "purged-parent", "2026-01-01", 2)
	seed("recent", "purged", "old", "2026-01-02", 2)
}

func AssertSidebarContinuations(t *testing.T, store interface {
	GetSidebarSessionIndex(context.Context, db.SessionFilter) (listingdb.SidebarSessionIndex, error)
},
) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		filter db.SessionFilter
		ids    []string
	}{
		{"trash", db.SessionFilter{Project: "trash"}, []string{"survivor"}},
		{"one prompt", db.SessionFilter{Project: "resumed", ExcludeOneShot: true}, []string{"newer"}},
		{"date", db.SessionFilter{Project: "resumed", DateFrom: "2026-01-02"}, []string{"newer"}},
		{"middle", db.SessionFilter{Project: "chain", ExcludeOneShot: true}, []string{"first", "middle", "last"}},
		{"below trash", db.SessionFilter{Project: "binned", ExcludeOneShot: true}, []string{"kept"}},
		{"below purged", db.SessionFilter{Project: "purged", DateFrom: "2026-01-02"}, []string{"recent"}},
		{"label", db.SessionFilter{Project: "resumed", Labels: []string{"role=worker"}}, []string{"older", "newer"}},
		{"status", db.SessionFilter{Project: "resumed", Termination: "clean"}, []string{"newer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, limit := range []int{0, 10} {
				f := tc.filter
				f.Limit = limit
				page, err := store.GetSidebarSessionIndex(t.Context(), f)
				require.NoError(t, err)
				require.Equal(t, 1, page.Total, "limit %d", limit)
				var ids []string
				for _, row := range page.Sessions {
					ids = append(ids, row.ID)
				}
				require.ElementsMatch(t, tc.ids, ids, "limit %d", limit)
			}
		})
	}
}
