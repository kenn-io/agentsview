package windsurf

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestWindsurfRejectsDamagedSessionAndTabIDs(t *testing.T) {
	t.Parallel()

	t.Run("session_id_stream", func(t *testing.T) {
		t.Parallel()
		raw := `{"version":3,"sessionId":"ses-\ud83d","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[{"value":"Ok"}]}]}`
		err := forEachWindsurfRecordFromReader(t.Context(), strings.NewReader(raw), "fallback", func(windsurfSessionRecord) error {
			return nil
		})
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tab_id_stream_reports_damaged_tab_and_yields_clean_sibling", func(t *testing.T) {
		t.Parallel()
		raw := `{"tabs":[{"tabId":"tab-\ud83d","bubbles":[{"type":"user","text":"Bad"}]},{"tabId":"tab-clean","bubbles":[{"type":"user","text":"Hi"},{"type":"assistant","text":"Hello"}]}]}`
		var ids []string
		err := forEachWindsurfRecordFromReader(t.Context(), strings.NewReader(raw), "fallback", func(rec windsurfSessionRecord) error {
			ids = append(ids, rec.SessionID)
			return nil
		})
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
		assert.Equal(t, []string{"tab-clean"}, ids)
	})

	t.Run("session_id_value", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"version":3,"sessionId":"ses-\ud83d","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[{"value":"Ok"}]}]}`)
		_, err := windsurfRecordsFromValue(raw, "fallback")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tab_id_value_rejects_damaged_tab", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"tabs":[{"tabId":"tab-\ud83d","bubbles":[{"type":"user","text":"Bad"}]},{"tabId":"tab-clean","bubbles":[{"type":"user","text":"Hi"},{"type":"assistant","text":"Hello"}]}]}`)
		_, err := windsurfRecordsFromValue(raw, "fallback")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tool_call_id_stream", func(t *testing.T) {
		t.Parallel()
		raw := `{"version":3,"sessionId":"ses-1","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[` +
			`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},` +
			`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}]}`
		err := forEachWindsurfRecordFromReader(t.Context(), strings.NewReader(raw), "fallback", func(windsurfSessionRecord) error {
			return nil
		})
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tool_call_id_value", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"version":3,"sessionId":"ses-1","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[` +
			`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},` +
			`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}]}`)
		_, err := windsurfRecordsFromValue(raw, "fallback")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("db_discover_reports_damaged_tab_and_still_exports_clean_tab", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsDir := filepath.Join(root, "workspaceStorage", "ws1")
		require.NoError(t, os.MkdirAll(wsDir, 0o755))
		dbPath := filepath.Join(wsDir, WindsurfStateDBName)
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
		require.NoError(t, err)
		chatVal := `{"tabs":[{"tabId":"tab-\ud83d","bubbles":[{"type":"user","text":"Bad"}]},{"tabId":"tab-clean","bubbles":[{"type":"user","text":"Clean ask"},{"type":"assistant","text":"Clean reply"}]}]}`
		_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable (key, value) VALUES (?, ?)`, windsurfChatDataKeys[0], chatVal)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		ss := newWindsurfSourceSet([]string{root})
		_, err = ss.Discover(t.Context())
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)

		var exported bytes.Buffer
		require.NoError(t, WriteWindsurfSessionJSON(t.Context(), &exported, dbPath, "tab-clean"))
		assert.Contains(t, exported.String(), "Clean reply")
	})

	t.Run("damaged_request_id_with_valid_session_id_still_parses_and_updates", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsDir := filepath.Join(root, "workspaceStorage", "ws1")
		require.NoError(t, os.MkdirAll(wsDir, 0o755))
		dbPath := filepath.Join(wsDir, WindsurfStateDBName)
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
		require.NoError(t, err)
		chatVal := `{"version":3,"sessionId":"ses-windsurf","requests":[{"requestId":"req-\ud83d","message":{"text":"Ask"},"response":[{"value":"Updated reply"}]}]}`
		_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable (key, value) VALUES (?, ?)`, windsurfChatDataKeys[0], chatVal)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		ss := newWindsurfSourceSet([]string{root})
		discovered, err := ss.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, discovered, 1)
		assert.Contains(t, discovered[0].Key, "#ses-windsurf")

		sess, msgs, err := parseWindsurfSessionContext(
			t.Context(), dbPath, "ses-windsurf", "proj", "local", discovered[0].Key,
		)
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Updated reply", msgs[1].Content)
	})

	t.Run("duplicate_tab_id_rejected_before_legitimate_tab", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsDir := filepath.Join(root, "workspaceStorage", "ws1")
		require.NoError(t, os.MkdirAll(wsDir, 0o755))
		dbPath := filepath.Join(wsDir, WindsurfStateDBName)
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
		require.NoError(t, err)
		chatVal := `{"tabs":[` +
			`{"tabId":"tab-b","tabId":"tab-a","bubbles":[{"type":"user","text":"Secret B"},{"type":"assistant","text":"Reply B"}]},` +
			`{"tabId":"tab-a","bubbles":[{"type":"user","text":"Legit A"},{"type":"assistant","text":"Reply A"}]}` +
			`]}`
		_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable (key, value) VALUES (?, ?)`, windsurfChatDataKeys[0], chatVal)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		var exported bytes.Buffer
		err = WriteWindsurfSessionJSON(t.Context(), &exported, dbPath, "tab-a")
		require.Error(t, err)
		assert.NotContains(t, exported.String(), "Secret B")
		assert.NotContains(t, exported.String(), "Reply B")
	})
}
