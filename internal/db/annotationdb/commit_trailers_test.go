package annotationdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestTrailerCommitLinksSessionResolution(t *testing.T) {
	for _, tt := range []struct {
		name, agent, owner string
		trailers           []string
	}{
		{"freebuff", "freebuff", "freebuff:project-a:123", []string{"freebuff:project-a:123"}},
		{"codebuff", "codebuff", "codebuff:project-a:123", []string{"codebuff:project-a:123"}},
		{"native colon", "codex", "codex:session:page", []string{"codex:session:page"}},
		{"claude native colon", "claude", "session:page", []string{"claude:session:page"}},
		{"duplicate owner identities", "codex", "codex:abc", []string{"claude:codex:abc", "codex:abc"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, tt.owner, "project-a", func(s *db.Session) { s.Agent = tt.agent })
			sha := strings.Repeat("a", 40)
			_, err := d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{
				SHA: sha, Sessions: tt.trailers, CommittedAt: coretest.TsZero,
			}})
			require.NoError(t, err)
			found, err := d.CommitSessionLinks(t.Context(), []string{sha}, "")
			require.NoError(t, err)
			require.Len(t, found.Commits, 1)
			require.Len(t, found.Commits[0].Links, 1)
			assert.Equal(t, tt.owner, found.Commits[0].Links[0].SessionID)
			assert.False(t, found.Commits[0].Links[0].Missing)
			list, err := d.SessionCommitLinks(t.Context(), tt.owner)
			require.NoError(t, err)
			require.Len(t, list.Commits, 1)
			assert.Equal(t, sha, list.Commits[0].SHA)
			assert.Equal(t, "trailer", list.Commits[0].Source)
		})
	}
}

func TestTrailerCommitLinksMissingOwner(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	owner := "codex:session"
	coretest.InsertSession(t, d.DB, owner, "project-a", func(s *db.Session) { s.Agent = "codex" })
	sha := strings.Repeat("a", 40)
	_, err := d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{SHA: sha, Sessions: []string{"codex:session"}, CommittedAt: coretest.TsZero}})
	require.NoError(t, err)
	check := func(missing bool) {
		t.Helper()
		found, err := d.CommitSessionLinks(t.Context(), []string{sha}, "")
		require.NoError(t, err)
		require.Len(t, found.Commits[0].Links, 1)
		assert.Equal(t, owner, found.Commits[0].Links[0].SessionID)
		assert.Equal(t, missing, found.Commits[0].Links[0].Missing)
		list, err := d.SessionCommitLinks(t.Context(), owner)
		require.NoError(t, err)
		require.Len(t, list.Commits, 1)
		assert.Equal(t, sha, list.Commits[0].SHA)
		assert.Equal(t, missing, list.Commits[0].Missing)
		if missing {
			assert.Nil(t, list.Commits[0].Turn)
		}
	}
	check(false)
	require.NoError(t, d.SoftDeleteSession(t.Context(), owner))
	check(true)
	_, err = d.RestoreSession(t.Context(), owner)
	require.NoError(t, err)
	check(false)
	require.NoError(t, d.DeleteSession(t.Context(), owner))
	check(true)
}

func TestTrailerCommitLinksPrompt(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session-a", "project-a")
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "session-a", Ordinal: 0, Role: "user", Content: "Before", Timestamp: "2026-10-30T10:00:00Z"},
		db.Message{SessionID: "session-a", Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit"}}, Timestamp: "2026-10-30T10:01:00Z"},
		db.Message{SessionID: "session-a", Ordinal: 2, Role: "user", Content: "At author time", Timestamp: "2026-10-30T10:10:00Z"},
		db.Message{SessionID: "session-a", Ordinal: 3, Role: "user", Content: "System", IsSystem: true, Timestamp: "2026-10-30T10:10:00Z"},
		db.Message{SessionID: "session-a", Ordinal: 4, Role: "user", Content: "Tool result", SourceSubtype: "tool_result", Timestamp: "2026-10-30T10:10:00Z"},
		db.Message{SessionID: "session-a", Ordinal: 5, Role: "user", Content: "Next task", Timestamp: "2026-10-30T10:12:00Z"},
	)
	sha := strings.Repeat("a", 40)
	_, err := d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{SHA: sha, CommittedAt: "2026-10-30T10:10:00Z", Sessions: []string{"claude:session-a"}}})
	require.NoError(t, err)
	list, err := d.SessionCommitLinks(t.Context(), "session-a")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	require.NotNil(t, list.Commits[0].Turn)
	assert.True(t, list.Commits[0].Turn.Heuristic)
	assert.Equal(t, "At author time", list.Commits[0].Turn.Text)
}

func TestTrailerCommitLinksOrdering(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session-a", "project-a")
	prompt := coretest.UserMsg("session-a", 0, "Save the edit")
	prompt.Timestamp = "2026-10-30T10:00:00Z"
	later := coretest.UserMsg("session-a", 1, "Follow up")
	later.Timestamp = "2026-10-30T10:30:00Z"
	coretest.InsertMessages(t, d.DB, prompt, later)
	firstSHA := strings.Repeat("a", 40)
	secondSHA := strings.Repeat("b", 40)
	_, err := d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{
		{SHA: firstSHA, CommittedAt: "2026-10-30T10:01:00Z", Sessions: []string{"claude:session-a"}},
		{SHA: secondSHA, CommittedAt: "2026-10-30T10:34:00Z", Sessions: []string{"claude:session-a"}},
	})
	require.NoError(t, err)

	list, err := d.SessionCommitLinks(t.Context(), "session-a")
	require.NoError(t, err)
	require.Len(t, list.Commits, 2)
	assert.Equal(t, firstSHA, list.Commits[0].SHA)
	assert.Equal(t, 0, list.Commits[0].MessageOrdinal)
	assert.Equal(t, secondSHA, list.Commits[1].SHA)
	assert.Equal(t, "trailer", list.Commits[1].Source)
	assert.Equal(t, 1, list.Commits[1].MessageOrdinal)
}
