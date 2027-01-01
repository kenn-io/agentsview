package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
)

// SeedSessionActivity creates flagged launchers with workers in different activity windows.
func SeedSessionActivity(t *testing.T, d *archivedb.DB) {
	t.Helper()
	now := time.Now().UTC()
	seed := func(id, parent string, age time.Duration) {
		stamp := now.Add(-age).Format(time.RFC3339)
		SeedSessionWithMessages(t, d, id, "activity", []db.Message{{SessionID: id, Role: "user", Content: "Check the build", Timestamp: stamp}}, func(s *db.Session) {
			s.StartedAt, s.EndedAt = &stamp, &stamp
			s.UserMessageCount = 1
			if parent != "" {
				s.ParentSessionID = Ptr(parent)
				s.RelationshipType = "subagent"
			} else {
				s.TerminationStatus = Ptr("truncated")
			}
		})
	}
	seed("busy", "", 20*time.Minute)
	seed("worker", "busy", time.Minute)
	seed("nested", "", 2*time.Hour)
	seed("middle", "nested", 2*time.Hour)
	seed("grandchild", "middle", time.Minute)
	seed("idle", "", 2*time.Hour)
	seed("paused", "idle", 20*time.Minute)
	seed("expired", "", 25*time.Hour)
	seed("resumed", "", 25*time.Hour)
	seed("recent-worker", "resumed", 2*time.Hour)
	seed("old", "", 2*time.Hour)
	seed("trashed", "old", time.Minute)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
}

// AssertSessionActivity checks the root membership of each list independently.
func AssertSessionActivity(t *testing.T, store archivedb.Store) {
	t.Helper()
	for _, tc := range []struct {
		status string
		want   []string
	}{
		{"active", []string{"busy", "nested"}},
		{"stale", []string{"idle"}},
		{"unclean", []string{"old", "resumed"}},
	} {
		t.Run(tc.status, func(t *testing.T) {
			f := db.SessionFilter{Project: "activity", Termination: tc.status}
			for _, flat := range []bool{false, true} {
				f.Flat, f.IncludeChildren = flat, flat
				page, err := store.ListSessions(t.Context(), f)
				require.NoError(t, err)
				var ids []string
				for _, s := range page.Sessions {
					if s.ParentSessionID == nil {
						ids = append(ids, s.ID)
					}
				}
				assert.ElementsMatch(t, tc.want, ids, "flat=%v", flat)
			}
			f.Flat = false
			f.SidebarTree = true
			sidebar, err := store.GetSidebarSessionIndex(t.Context(), f)
			require.NoError(t, err)
			var ids []string
			for _, s := range sidebar.Sessions {
				if s.ParentSessionID == nil {
					ids = append(ids, s.ID)
				}
			}
			assert.ElementsMatch(t, tc.want, ids, "sidebar")
		})
	}
}
