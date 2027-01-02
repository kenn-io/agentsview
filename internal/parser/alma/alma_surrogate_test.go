package alma

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parsertest/almafixture"
)

func TestAlmaRejectsDamagedSubagentTaskID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fx := almafixture.Open(t, root)
	fx.AddTaskThread(t, "th")

	dbPath := filepath.Join(root, DBName)
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO chat_messages (id, thread_id, message, metadata, timestamp, created_at, updated_at, parent_tool_call_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"m-bad-1", "th", `{"role":"assistant","parts":[{"type":"text","text":"Reply A"}]}`,
		`{"subagentTaskId":"task-\ud83d"}`, "2026-11-12T10:01:00Z", "2026-11-12T10:01:00Z", "2026-11-12T10:01:00Z", "call-1",
	)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO chat_messages (id, thread_id, message, metadata, timestamp, created_at, updated_at, parent_tool_call_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"m-bad-2", "th", `{"role":"assistant","parts":[{"type":"text","text":"Reply B"}]}`,
		`{"subagentTaskId":"task-\ud83e"}`, "2026-11-12T10:02:00Z", "2026-11-12T10:02:00Z", "2026-11-12T10:02:00Z", "call-2",
	)
	require.NoError(t, err)

	_, err = parseThread(t.Context(), dbPath, "th", "local", false)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
