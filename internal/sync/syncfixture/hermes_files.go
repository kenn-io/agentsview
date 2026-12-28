package syncfixture

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func WriteHermesTranscriptFile(t *testing.T, dir, sessionID string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, sessionID+".jsonl"), []byte(
			`{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00Z"}`+"\n"+
				`{"role":"user","content":"hello","timestamp":"2026-05-14T10:01:00Z"}`+"\n"+
				`{"role":"assistant","content":"Done.","timestamp":"2026-05-14T10:02:00Z"}`+"\n",
		), 0o600))
}

// ExecHermesState opens stateDB and execs one statement. It mirrors
// cursor_ide_integration_test.go's execCursorIDEStateDB, but this file
// is package sync (internal tests) while that one is package sync_test
// (external/integration tests), so the two can't share one unexported
// helper across that package boundary.
func ExecHermesState(t *testing.T, stateDB, statement string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), statement)
	require.NoError(t, err)
}
