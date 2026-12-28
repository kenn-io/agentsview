package projectdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestUsageOnlyUpsertsPreserveAutomationWithoutPreview(t *testing.T) {
	for _, writeKind := range []string{"direct", "identity", "batch", "prepared"} {
		t.Run(writeKind, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				policy    config.ArchiveContent
				preview   *string
				userCount int
				want      bool
			}{
				{name: "missing-preview", policy: config.ArchiveContentUsage, userCount: 1, want: true},
				{name: "second-user-turn", policy: config.ArchiveContentUsage, userCount: 2},
				{name: "interactive-preview", policy: config.ArchiveContentUsage, preview: new("explain this function"), userCount: 1},
				{name: "full-policy", policy: config.ArchiveContentFull, userCount: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					database := testDB(t)
					database.SetArchiveContent(tc.policy)
					session := db.Session{
						ID: "automated", Project: "project", Agent: "claude", Machine: "local",
						FirstMessage: new("You are a code reviewer. Review the code changes shown below."), UserMessageCount: 1,
					}
					require.NoError(t, database.UpsertSession(t.Context(), session))
					stored, err := database.GetSessionFull(t.Context(), session.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					require.True(t, stored.IsAutomated)
					session.FirstMessage = tc.preview
					session.UserMessageCount = tc.userCount
					switch writeKind {
					case "direct":
						err = database.UpsertSession(t.Context(), session)
					case "identity":
						err = database.UpsertSessionWithProjectIdentity(t.Context(), session,
							export.ProjectIdentityObservation{SessionID: session.ID, Project: "project", Machine: "local"}, "project")
					case "batch":
						_, err = database.WriteSessionBatch([]db.SessionBatchWrite{{Session: session}})
					case "prepared":
						session, _ = db.ProjectSessionForStoragePolicy(session, nil, tc.policy)
						err = database.UpsertSession(t.Context(), session)
					}
					require.NoError(t, err)
					stored, err = database.GetSessionFull(t.Context(), session.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					assert.Equal(t, tc.want, stored.IsAutomated)
				})
			}
		})
	}
}
