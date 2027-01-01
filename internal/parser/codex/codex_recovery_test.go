package codex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexScanForkLineageConcatenatedChildAndParentHeaders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentID := "aaaa0000-0000-4000-8000-000000000001"
	childID := "bbbb0000-0000-4000-8000-000000000002"
	childPath := filepath.Join(dir, "rollout-2026-10-01T10-05-00-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(childPath, []byte(
		`{"timestamp":"2026-10-01T10:05:00Z","type":"session_meta","payload":{"id":"`+childID+`","cwd":"/workspace/project-a","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+parentID+`"}}}}}{"timestamp":"2026-10-01T10:00:00Z","type":"session_meta","payload":{"id":"`+parentID+`","cwd":"/workspace/project-a"}}`+"\n",
	), 0o644))

	lineage := codexScanForkLineage(t.Context(), childPath)
	assert.Equal(t, parentID, lineage.parentID)
}

func TestCodexLegacyRevertPageRecoveredHeaderPreservesContinuation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	threadID := "cccc0000-0000-4000-8000-000000000001"
	rolloutID := "dddd0000-0000-4000-8000-000000000002"
	pagePath := filepath.Join(dir, "rollout-2026-10-01T10-05-00-"+threadID+"_"+rolloutID+".jsonl")
	require.NoError(t, os.WriteFile(pagePath, []byte(
		`{"type":"response_item","payload":"cut{"timestamp":"2026-10-01T10:05:00Z","type":"session_meta","payload":{"id":"`+rolloutID+`","session_id":"`+threadID+`","cwd":"/workspace/project-a"}}`+"\n"+
			`{"timestamp":"2026-10-01T10:05:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Continued prompt"}]}}`+"\n",
	), 0o644))

	p := newCodexTestProvider(t, dir)
	sess, msgs, err := p.parseSessionContext(t.Context(), pagePath, "local", true)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "codex:"+threadID+"_"+rolloutID, sess.ID)
	assert.Equal(t, "codex:"+threadID, sess.ParentSessionID)
	assert.Equal(t, parser.RelContinuation, sess.RelationshipType)
	assert.Equal(t, "/workspace/project-a", sess.Cwd)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Continued prompt", msgs[0].Content)
}
