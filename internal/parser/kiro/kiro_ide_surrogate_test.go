package kiro

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestKiroIDERejectsDamagedActionID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	wsPath := "/workspace/project"
	wsHash := fmt.Sprintf("%x", sha256.Sum256([]byte(wsPath)))[:32]
	wsDir := filepath.Join(root, "workspace-sessions", "d29ya3NwYWNl")
	execDir := filepath.Join(root, wsHash, kiroIDEExecSubdir)
	require.NoError(t, os.MkdirAll(wsDir, 0o755))
	require.NoError(t, os.MkdirAll(execDir, 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(wsDir, "sessions.json"),
		[]byte(`[{"sessionId":"sess-1","workspaceDirectory":"`+wsPath+`"}]`),
		0o644,
	))

	execPath := filepath.Join(execDir, "exec-1")
	require.NoError(t, os.WriteFile(execPath, []byte(`{"executionId":"exec-1","actions":[`+
		`{"actionId":"a-\ud83d","actionType":"readCode","input":{"file":"a.go"}},`+
		`{"actionId":"a-\ud83e","actionType":"readCode","input":{"file":"b.go"}}`+
		`]}`), 0o644))

	sessPath := filepath.Join(wsDir, "sess-1.json")
	require.NoError(t, os.WriteFile(sessPath, []byte(`{"sessionId":"sess-1","workspaceDirectory":"`+wsPath+`","history":[`+
		`{"message":{"role":"user","content":"Check files"}},`+
		`{"message":{"role":"assistant","content":""},"executionId":"exec-1"}`+
		`]}`), 0o644))

	_, _, err := parseKiroIDESession(t.Context(), sessPath, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
