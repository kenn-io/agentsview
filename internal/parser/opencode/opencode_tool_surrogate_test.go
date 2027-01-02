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
	tc := extractOpenCodeToolCall(t.Context(), data, "")
	assert.Equal(t, "read", tc.ToolName)
	assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "got %q", tc.InputJSON)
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
