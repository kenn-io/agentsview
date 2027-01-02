package opencode

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestExtractOpenCodeToolCallSanitizesLoneSurrogateInput(t *testing.T) {
	t.Parallel()

	data := `{"callID":"call-1","tool":"read","state":{"status":"completed","input":{"path":"a\ud83db"}}}`
	tc, err := extractOpenCodeToolCall(t.Context(), data, "")
	require.NoError(t, err)
	assert.Equal(t, "read", tc.ToolName)
	assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "got %q", tc.InputJSON)
}

func TestExtractOpenCodeToolCallRejectsDamagedIDs(t *testing.T) {
	t.Parallel()

	_, err := extractOpenCodeToolCall(t.Context(), `{"callID":"call-\ud83d","tool":"read","state":{"status":"completed","input":{}}}`, "")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)

	_, err = extractOpenCodeToolCall(t.Context(), `{"callID":"call-1","tool":"task","state":{"status":"completed","metadata":{"sessionId":"ses-\ud83d"}}}`, "")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)

	_, err = openCodeSubagentID([]byte(`{"sessionID":"ses-\ud83d"}`), "sessionID")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}

func TestLoadOpenCodeStorageSnapshotRejectsDamagedSessionID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionDir := filepath.Join(root, "storage", "session", "proj")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	sessionPath := filepath.Join(sessionDir, "ses_damaged.json")
	require.NoError(t, os.WriteFile(sessionPath, []byte(`{"id":"ses_\ud83d","directory":"/tmp/proj","title":"Broken"}`), 0o644))

	_, err := loadOpenCodeStorageSnapshot(t.Context(), sessionPath, false)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
