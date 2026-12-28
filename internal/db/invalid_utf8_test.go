package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestRecallEvidenceDigestTellsBrokenToolNamesApart(t *testing.T) {
	t.Parallel()
	seen := map[string]string{}
	for _, name := range []string{"Ba\xffsh", "Ba\xfesh", "Ba\ufffdsh", "Bash"} {
		digest, err := recallEvidenceAuthorizationDigest(RecallEvidenceWindow{SessionID: "s1", Messages: []RecallEvidenceWindowMessage{{
			Role: "assistant", ToolCalls: []RecallEvidenceWindowToolCall{{ToolName: name}},
		}}})
		require.NoError(t, err)
		assert.Empty(t, seen[digest], "%q has the digest of another name", name)
		seen[digest] = name
	}
}

func TestSourceFreshnessSnapshotSkipsPathThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := "/work/a.jsonl"
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "s1", Project: "p", Machine: "m", Agent: "claude", FilePath: &path}))
	snap, err := d.LoadSourceFreshnessSnapshot(t.Context(), []parser.AgentType{parser.AgentClaude}, []string{"/work/b\xff.jsonl", path})
	require.NoError(t, err)
	assert.Contains(t, snap.rows, SessionSourcePath{"claude", path})
}
