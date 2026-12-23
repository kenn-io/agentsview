package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestRecallEvidenceDigestAcceptsBrokenToolName(t *testing.T) {
	t.Parallel()
	window := RecallEvidenceWindow{SessionID: "s1", Messages: []RecallEvidenceWindowMessage{{
		Role: "assistant", ToolCalls: []RecallEvidenceWindowToolCall{{ToolName: "Ba\xffsh"}},
	}}}
	digest, err := recallEvidenceAuthorizationDigest(window)
	require.NoError(t, err)
	assert.Len(t, digest, 64)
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
