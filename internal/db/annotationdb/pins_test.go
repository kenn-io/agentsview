package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// pinFirstMessage pins the first message of a session and returns
// the message ID. Fails the test if no messages exist.
func pinFirstMessage(t *testing.T, d *Annotation, sessionID string) int64 {
	t.Helper()

	ctx := t.Context()
	msgs, err := d.GetMessages(ctx, sessionID, 0, 1, true)
	require.NoError(t, err, "GetMessages")
	require.NotEmpty(t, msgs, "no messages in session %s", sessionID)
	id, err := d.PinMessage(ctx, sessionID, msgs[0].ID, nil)
	require.NoError(t, err, "PinMessage")
	require.NotZero(t, id, "PinMessage returned 0 for session %s msg %d", sessionID, msgs[0].ID)
	return msgs[0].ID
}

func TestListPinnedSessionIDsForScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "alpha")
	coretest.InsertSession(t, d.DB, "s2", "beta")
	coretest.InsertSession(t, d.DB, "s3", "alpha")
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsg("s1", 0, "hello from alpha"),
		coretest.UserMsg("s1", 1, "second alpha message"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s2", 0, "hello from beta"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s3", 0, "unpinned alpha"))
	// Two pins in s1 must still yield one distinct session id.
	pinFirstMessage(t, d, "s1")
	msgs, err := d.GetMessages(ctx, "s1", 0, 2, true)
	require.NoError(t, err, "GetMessages")
	require.Len(t, msgs, 2)
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage second pin")
	pinFirstMessage(t, d, "s2")

	all, err := d.ListPinnedSessionIDsForScope(ctx, nil, nil)
	require.NoError(t, err, "unfiltered scope")
	assert.Equal(t, []string{"s1", "s2"}, all)

	alphaOnly, err := d.ListPinnedSessionIDsForScope(ctx, []string{"alpha"}, nil)
	require.NoError(t, err, "include alpha")
	assert.Equal(t, []string{"s1"}, alphaOnly)

	excludeAlpha, err := d.ListPinnedSessionIDsForScope(ctx, nil, []string{"alpha"})
	require.NoError(t, err, "exclude alpha")
	assert.Equal(t, []string{"s2"}, excludeAlpha)
}

func TestListPinnedMessages_NoFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "alpha")
	coretest.InsertSession(t, d.DB, "s2", "beta")
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s1", 0, "hello from alpha"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s2", 0, "hello from beta"))
	pinFirstMessage(t, d, "s1")
	pinFirstMessage(t, d, "s2")

	pins, err := d.ListPinnedMessages(ctx, "", "")
	require.NoError(t, err, "ListPinnedMessages no filter")
	require.Len(t, pins, 2)
}

func TestListPinnedMessages_ProjectFilter(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "alpha")
	coretest.InsertSession(t, d.DB, "s2", "alpha")
	coretest.InsertSession(t, d.DB, "s3", "beta")
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s1", 0, "alpha msg 1"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s2", 0, "alpha msg 2"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s3", 0, "beta msg"))
	pinFirstMessage(t, d, "s1")
	pinFirstMessage(t, d, "s2")
	pinFirstMessage(t, d, "s3")

	pins, err := d.ListPinnedMessages(ctx, "", "alpha,beta")
	require.NoError(t, err)
	assert.Len(t, pins, 3)

	tests := []struct {
		project   string
		wantCount int
	}{
		{"alpha", 2},
		{"beta", 1},
		{"unknown", 0},
		{"", 3},
	}
	for _, tc := range tests {
		t.Run("project="+tc.project, func(t *testing.T) {
			pins, err := d.ListPinnedMessages(ctx, "", tc.project)
			require.NoError(t, err, "ListPinnedMessages")
			assert.Len(t, pins, tc.wantCount)
			// Verify project metadata on returned pins matches filter.
			for _, p := range pins {
				if tc.project != "" && p.SessionProject != nil {
					assert.Equal(t, tc.project, *p.SessionProject,
						"pin session_project")
				}
			}
		})
	}
}

func TestListPinnedMessages_ProjectFilterExcludesTrashed(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "live", "alpha")
	coretest.InsertSession(t, d.DB, "trashed", "alpha")
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("live", 0, "live msg"))
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("trashed", 0, "trashed msg"))
	pinFirstMessage(t, d, "live")
	pinFirstMessage(t, d, "trashed")

	// Soft-delete the trashed session.
	_, err := d.Writer().Exec(ctx,
		"UPDATE sessions SET deleted_at = ? WHERE id = ?",
		coretest.TsZeroS1, "trashed",
	)
	require.NoError(t, err, "soft-delete session")

	pins, err := d.ListPinnedMessages(ctx, "", "alpha")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "trashed session excluded")
	assert.Equal(t, "live", pins[0].SessionID,
		"expected pin from live session")
}

func TestListPinnedMessages_SessionFilterIgnoresProject(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "alpha")
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s1", 0, "msg"))
	pinFirstMessage(t, d, "s1")

	// project param is ignored when sessionID is set.
	pins, err := d.ListPinnedMessages(ctx, "s1", "beta")
	require.NoError(t, err, "ListPinnedMessages by session")
	require.Len(t, pins, 1)
}

// TestListPinnedMessages_SessionNameFallback verifies that a session
// with only session_name set (no user rename / display_name) returns
// the session_name value in SessionDisplayName rather than NULL.
func TestListPinnedMessages_SessionNameFallback(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	agentName := "My Agent Session"
	coretest.InsertSession(t, d.DB, "s1", "alpha", func(s *db.Session) {
		s.SessionName = &agentName
		// DisplayName intentionally left nil (no user rename).
	})
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s1", 0, "hello from agent"))
	pinFirstMessage(t, d, "s1")

	pins, err := d.ListPinnedMessages(ctx, "", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1)

	require.NotNil(t, pins[0].SessionDisplayName,
		"SessionDisplayName should fall back to session_name, got nil")
	assert.Equal(t, agentName, *pins[0].SessionDisplayName,
		"SessionDisplayName should equal session_name when display_name is NULL")
}
