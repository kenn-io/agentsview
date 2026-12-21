package rawcapture

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCapturerAntigravitySummaries(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	primary := filepath.Join(root, "conversations", id+".db")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	conversation, err := sql.Open("sqlite3", primary)
	require.NoError(t, err)
	_, err = conversation.ExecContext(t.Context(), `CREATE TABLE steps(idx INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, conversation.Close())
	summaries, err := sql.Open("sqlite3", filepath.Join(root, parser.AntigravitySummariesDBName))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, summaries.Close()) })
	_, err = summaries.ExecContext(t.Context(), `PRAGMA journal_mode=DELETE; CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY, workspace_uris TEXT, parent_conversation_id TEXT, title TEXT); INSERT INTO conversation_summaries VALUES (?, '["file:///work/demo"]', 'parent', 'Original'), ('other', '[]', '', 'Other')`, id)
	require.NoError(t, err)
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 1)
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	capture := func(want Status) Result {
		t.Helper()
		result, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
		require.NoError(t, err)
		require.Equal(t, want, result.Status)
		return result
	}
	capture(StatusCaptured)
	capture(StatusUnchanged)
	// A transient lock must retain the last complete generation until retry.
	_, err = summaries.ExecContext(t.Context(), `BEGIN EXCLUSIVE`)
	require.NoError(t, err)
	_, captureErr := capturer.Capture(t.Context(), provider, sources.Sources[0])
	_, rollbackErr := summaries.ExecContext(t.Context(), `ROLLBACK`)
	require.Error(t, captureErr)
	require.NoError(t, rollbackErr)
	capture(StatusUnchanged)

	historyPath := filepath.Join(root, "history.jsonl")
	history := `{"conversationId":"` + id + `","display":"Selected prompt","timestamp":1}` + "\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(history), 0o600))
	cachePath := filepath.Join(root, "cache", "last_conversations.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o700))
	require.NoError(t, os.WriteFile(cachePath, []byte(`{"/work/demo":"`+id+`"}`), 0o600))
	capture(StatusCaptured)
	capture(StatusUnchanged)
	history += "{\"conversationId\":\"other\",\"display\":\"Unrelated prompt\",\"timestamp\":2}\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(history), 0o600))
	require.NoError(t, os.WriteFile(cachePath, []byte(`{"/work/demo":"`+id+`","/work/other":"other"}`), 0o600))
	capture(StatusUnchanged)
	const tail = `{"conversationId":"` + id + `","display":"Next prompt","timestamp":3}` + "\n"
	require.NoError(t, appendFile(historyPath, tail))
	changed := capture(StatusCaptured)
	base, ok, err := store.CaptureBase(t.Context(), changed.Source)
	require.NoError(t, err)
	require.True(t, ok)
	var capturedHistory string
	for _, entry := range base.Entries {
		if entry.Path == "history.jsonl" {
			require.Len(t, entry.Objects, 1)
			content, err := os.ReadFile(store.ObjectPath(entry.Objects[0]))
			require.NoError(t, err)
			capturedHistory = string(content)
		}
	}
	assert.Equal(t, `{"conversationId":"`+id+`","display":"Selected prompt","timestamp":1}`+"\n"+tail, capturedHistory)
	_, err = summaries.ExecContext(t.Context(), `UPDATE conversation_summaries SET workspace_uris = '["file:///work/else"]' WHERE conversation_id = 'other'`)
	require.NoError(t, err)
	capture(StatusUnchanged)
	_, err = summaries.ExecContext(t.Context(), `UPDATE conversation_summaries SET parent_conversation_id = 'newparent' WHERE conversation_id = ?`, id)
	require.NoError(t, err)
	capture(StatusCaptured)
	capture(StatusUnchanged)
	_, err = summaries.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0`)
	require.NoError(t, err)
	_, err = summaries.ExecContext(t.Context(), `UPDATE conversation_summaries SET title = 'Changed title' WHERE conversation_id = ?`, id)
	require.NoError(t, err)
	updated := capture(StatusCaptured)
	capture(StatusUnchanged)
	base, ok, err = store.CaptureBase(t.Context(), updated.Source)
	require.NoError(t, err)
	require.True(t, ok)
	var capturedTitle string
	for _, entry := range base.Entries {
		if entry.Path == parser.AntigravitySummariesDBName {
			require.Len(t, entry.Objects, 1)
			snapshot, err := sql.Open("sqlite3", store.ObjectPath(entry.Objects[0]))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
			err = snapshot.QueryRowContext(t.Context(), `SELECT title FROM conversation_summaries WHERE conversation_id = ?`, id).Scan(&capturedTitle)
			require.NoError(t, err)
		}
	}
	assert.Equal(t, "Changed title", capturedTitle)
	dirs, err := os.ReadDir(store.CaptureTempDir())
	require.NoError(t, err)
	assert.Empty(t, dirs)
}

func TestCapturerAntigravityOptionalSummaries(t *testing.T) {
	for _, state := range []string{"missing", "empty", "garbage", "absent row"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			primary := filepath.Join(root, "implicit", "11111111-2222-3333-4444-555555555551.pb")
			require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
			require.NoError(t, os.WriteFile(primary, []byte("synthetic"), 0o600))
			path := filepath.Join(root, parser.AntigravitySummariesDBName)
			switch state {
			case "empty":
				require.NoError(t, os.WriteFile(path, nil, 0o600))
			case "garbage":
				require.NoError(t, os.WriteFile(path, []byte("invalid database"), 0o600))
			case "absent row":
				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `CREATE TABLE conversation_summaries(conversation_id TEXT, workspace_uris TEXT, parent_conversation_id TEXT, title TEXT); INSERT INTO conversation_summaries VALUES ('other', '[]', '', 'Other')`)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}
			provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, sources.Sources, 1)
			store, _ := openCapturerTestStore(t, 1<<20)
			result, err := New(store).Capture(t.Context(), provider, sources.Sources[0])
			require.NoError(t, err)
			require.Equal(t, StatusCaptured, result.Status)
			base, ok, err := store.CaptureBase(t.Context(), result.Source)
			require.NoError(t, err)
			require.True(t, ok)
			require.Len(t, base.Entries, 1)
			assert.Equal(t, "implicit/11111111-2222-3333-4444-555555555551.pb", base.Entries[0].Path)
		})
	}
}
