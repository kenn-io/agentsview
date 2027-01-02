package evener

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestEvenerRejectsDamagedDelegateTranscriptRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sess1.transcript.jsonl")
	raw := `{"kind":"header","format_version":2,"session_id":"sess1","created_at":"2026-01-01T00:00:00Z","working_dir":"/tmp/proj"}` + "\n" +
		`{"kind":"entry","seq":0,"turn":{"kind":"ASSISTANT","timestamp":"2026-01-01T00:00:01Z","message":{"content":[{"kind":"tool_call","tool_call":{"id":"call-1","name":"delegate","arguments":{}}}]}}}` + "\n" +
		`{"kind":"entry","seq":1,"turn":{"kind":"TOOL_RESULTS","timestamp":"2026-01-01T00:00:02Z","message":{"content":[{"kind":"tool_result","tool_result":{"tool_call_id":"call-1","content":"done","tool_state":{"type":"delegate","transcript_ref":"local:child-\ud83d","delegate_id":"d1"}}}]}}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, _, err := parseEvenerSession(t.Context(), path, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}

func TestEvenerRejectsDamagedStableTurnID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sess2.transcript.jsonl")
	raw := `{"kind":"header","format_version":2,"session_id":"sess2","created_at":"2026-01-01T00:00:00Z","working_dir":"/tmp/proj"}` + "\n" +
		`{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","timestamp":"2026-01-01T00:00:01Z","stable_turn_id":"turn-\ud83d","message":{"content":[{"kind":"text","text":"Hi"}]}}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, _, err := parseEvenerSession(t.Context(), path, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}

func TestEvenerParsesTurnWithCollidingDamagedSiblingKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sess3.transcript.jsonl")
	raw := `{"kind":"header","format_version":2,"session_id":"sess3","created_at":"2026-01-01T00:00:00Z","working_dir":"/tmp/proj"}` + "\n" +
		`{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","timestamp":"2026-01-01T00:00:01Z","extra":{"\ud83d":1,"\ud83e":2},"message":{"content":[{"kind":"text","text":"Hi"}]}}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	sess, msgs, err := parseEvenerSession(t.Context(), path, "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Hi", msgs[0].Content)
}
