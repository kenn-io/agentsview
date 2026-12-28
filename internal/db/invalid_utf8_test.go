package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestRecallEvidenceDigestTellsBrokenToolNamesApart(t *testing.T) {
	t.Parallel()
	seen := map[string]string{}
	for _, name := range []string{"Ba\xffsh", "Ba\xfesh", "Ba\ufffdsh", "Bash"} {
		digest, err := db.RecallEvidenceAuthorizationDigestForTest(db.RecallEvidenceWindow{SessionID: "s1", Messages: []db.RecallEvidenceWindowMessage{{
			Role: "assistant", ToolCalls: []db.RecallEvidenceWindowToolCall{{ToolName: name}},
		}}})
		require.NoError(t, err)
		assert.Empty(t, seen[digest], "%q has the digest of another name", name)
		seen[digest] = name
	}
}

func TestSourceFreshnessSnapshotSkipsPathThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	path := "/work/a.jsonl"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "s1", Project: "p", Machine: "m", Agent: "claude", FilePath: &path}))
	snap, err := d.LoadSourceFreshnessSnapshot(t.Context(), []parser.AgentType{parser.AgentClaude}, []string{"/work/b\xff.jsonl", path})
	require.NoError(t, err)
	assert.Contains(t, snap.RowsForTest(), db.SessionSourcePath{"claude", path})
}
