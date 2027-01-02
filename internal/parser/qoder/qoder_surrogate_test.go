package qoder

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestQoderRejectsDamagedParentSessionID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jsonlPath := filepath.Join(dir, "sess1.jsonl")
	metaPath := filepath.Join(dir, "sess1-session.json")
	require.NoError(t, os.WriteFile(metaPath, []byte(`{"parent_session_id":"parent-\ud83d"}`), 0o644))

	_, err := readQoderSessionMeta(jsonlPath)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
