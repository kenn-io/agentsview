package poolside

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestPoolsideRejectsDamagedToolCallIDs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "trajectory-test_1111.ndjson")
	raw := `{"id":"e1","step_id":"s1","timestamp":"2026-01-01T00:00:00Z","type":"session.input","session_input":{"id":"in1","prompt":"Hi"}}` + "\n" +
		`{"id":"e2","step_id":"s1","timestamp":"2026-01-01T00:00:01Z","type":"assistant_message.start"}` + "\n" +
		`{"id":"e3","step_id":"s1","timestamp":"2026-01-01T00:00:02Z","type":"tool_call.parsed","tool_call_parsed":{"id":"call-\ud83d","name":"read","args":{}}}` + "\n" +
		`{"id":"e4","step_id":"s1","timestamp":"2026-01-01T00:00:03Z","type":"tool_call.result","tool_call_result":{"id":"call-\ud83e","tool_name":"read","observation":"wrong"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, _, _, err := parsePoolsideSession(t.Context(), path, "proj", "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
