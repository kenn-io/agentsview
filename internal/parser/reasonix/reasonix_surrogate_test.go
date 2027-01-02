package reasonix

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestReasonixSanitizesLoneSurrogateToolArguments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	raw := `{"createdAt":1700000000000,"role":"user","content":"Run"}` + "\n" +
		`{"createdAt":1700000001000,"role":"assistant","content":"","tool_calls":[{"id":"call-1","name":"shell","arguments":"{\"cmd\":\"echo \\ud83d\"}"}]}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, msgs, _, err := parseReasonixSession(t.Context(), path, "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	got := msgs[1].ToolCalls[0].InputJSON
	assert.True(t, jsontext.Value(got).IsValid(), "InputJSON must be strictly valid JSON: %s", got)
	assert.Contains(t, got, "\ufffd")
}

func TestReasonixRejectsDamagedToolCallIDs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	raw := `{"createdAt":1700000000000,"role":"user","content":"Run"}` + "\n" +
		`{"createdAt":1700000001000,"role":"assistant","content":"","tool_calls":[{"id":"call-\ud83d","name":"shell","arguments":"{}"}]}` + "\n" +
		`{"createdAt":1700000002000,"role":"tool","tool_call_id":"call-\ud83e","content":"wrong"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, _, _, err := parseReasonixSession(t.Context(), path, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
