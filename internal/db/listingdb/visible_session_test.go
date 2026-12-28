package listingdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestHasVisibleSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session *db.Session
		parent  bool
		want    bool
	}{
		{name: "empty session", session: &db.Session{}},
		{name: "orphan subagent", session: &db.Session{MessageCount: 1, RelationshipType: "subagent", ParentSessionID: new("missing")}, want: true},
		{name: "orphan fork", session: &db.Session{MessageCount: 1, RelationshipType: "fork", ParentSessionID: new("missing")}, want: true},
		{name: "child of empty root", session: &db.Session{MessageCount: 1, RelationshipType: "subagent", ParentSessionID: new("parent")}, parent: true},
		{name: "automated", session: &db.Session{MessageCount: 1, IsAutomated: true}},
		{name: "trash", session: &db.Session{MessageCount: 1, DeletedAt: new("2026-01-01T00:00:00Z")}},
		{name: "root", session: &db.Session{MessageCount: 1}, want: true},
		{name: "continuation", session: &db.Session{MessageCount: 1, RelationshipType: "continuation"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			if tc.parent {
				coretest.InsertSession(t, d.DB, "parent", "project-a", func(s *db.Session) { s.MessageCount = 0 })
			}
			if tc.session != nil {
				coretest.InsertSession(t, d.DB, "session-one", "project-a", func(s *db.Session) {
					s.MessageCount = tc.session.MessageCount
					s.RelationshipType = tc.session.RelationshipType
					s.ParentSessionID = tc.session.ParentSessionID
					s.IsAutomated = tc.session.IsAutomated
				})
				if tc.session.DeletedAt != nil {
					require.NoError(t, d.SoftDeleteSession(t.Context(), "session-one"))
				}
			}
			got, err := d.HasVisibleSession(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{ExcludeAutomated: true})
			require.NoError(t, err)
			assert.Equal(t, tc.want, len(index.Sessions) > 0)
		})
	}
}
