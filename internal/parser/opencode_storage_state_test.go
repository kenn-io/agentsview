package parser

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatOpenCodeStorageSessionState(t *testing.T) {
	root := t.TempDir()
	sessionPath := writeOpenCodeProviderStorageSession(
		t, root, "session", "ses_state", "state-app", "State Session",
	)
	writeOpenCodeStorageFile(t, sessionPath, map[string]any{
		"id": "ses_state", "title": "State Session",
		"time": map[string]any{
			"created": int64(1700000000000),
			"updated": int64(1700000060000),
		},
	})
	projectPath := filepath.Join(root, "storage", "project", "global.json")
	writeOpenCodeStorageFile(t, projectPath, map[string]any{
		"id": "state-app", "worktree": "/home/user/code/state-app",
	})

	state, ok := StatOpenCodeStorageSessionState(sessionPath)
	require.True(t, ok, "state capture must succeed")
	require.NotEmpty(t, state)

	again, ok := StatOpenCodeStorageSessionState(sessionPath)
	require.True(t, ok)
	assert.Equal(t, state, again, "untouched tree must produce equal states")

	t.Run("project content changes state", func(t *testing.T) {
		writeOpenCodeStorageFile(t, projectPath, map[string]any{
			"id": "state-app", "worktree": "/home/user/code/changed-app",
		})
		next, ok := StatOpenCodeStorageSessionState(sessionPath)
		require.True(t, ok)
		assert.NotEqual(t, state, next,
			"project metadata content must invalidate the session state")
		state = next
	})

	t.Run("added part changes state", func(t *testing.T) {
		writeOpenCodeStorageFile(t, filepath.Join(
			root, "storage", "part", "msg_1", "prt_2.json",
		), map[string]any{
			"id":        "prt_2",
			"sessionID": "ses_state",
			"messageID": "msg_1",
			"type":      "text",
			"text":      "appended part",
			"time":      map[string]any{"created": int64(1700000001000)},
		})
		next, ok := StatOpenCodeStorageSessionState(sessionPath)
		require.True(t, ok)
		assert.NotEqual(t, state, next,
			"a new part file must change the state")
		state = next
	})

	t.Run("part mtime bump changes state", func(t *testing.T) {
		partPath := filepath.Join(
			root, "storage", "part", "msg_1", "prt_2.json",
		)
		bumped := time.Unix(1810000000, 123456789)
		require.NoError(t, os.Chtimes(partPath, bumped, bumped))
		next, ok := StatOpenCodeStorageSessionState(sessionPath)
		require.True(t, ok)
		assert.NotEqual(t, state, next,
			"a part mtime change must change the state")
		state = next
	})

	t.Run("size change with restored mtime changes state", func(t *testing.T) {
		partPath := filepath.Join(
			root, "storage", "part", "msg_1", "prt_2.json",
		)
		info, err := os.Stat(partPath)
		require.NoError(t, err)
		writeOpenCodeStorageFile(t, partPath, map[string]any{
			"id":        "prt_2",
			"sessionID": "ses_state",
			"messageID": "msg_1",
			"type":      "text",
			"text":      "appended part grown longer",
			"time":      map[string]any{"created": int64(1700000001000)},
		})
		require.NoError(t, os.Chtimes(partPath, info.ModTime(), info.ModTime()))
		next, ok := StatOpenCodeStorageSessionState(sessionPath)
		require.True(t, ok)
		assert.NotEqual(t, state, next,
			"a size change must change the state even at a restored mtime")
	})

	t.Run("missing session file fails capture", func(t *testing.T) {
		_, ok := StatOpenCodeStorageSessionState(
			filepath.Join(root, "storage", "session", "global", "nope.json"),
		)
		assert.False(t, ok, "missing session file must never be trusted")
	})
}

func TestStatOpenCodeStorageSessionStateWithoutMessages(t *testing.T) {
	root := t.TempDir()
	sessionPath := filepath.Join(
		root, "storage", "session", "global", "ses_lonely.json",
	)
	writeOpenCodeStorageFile(t, sessionPath, map[string]any{
		"id":        "ses_lonely",
		"directory": "/home/user/code/lonely-app",
		"title":     "Lonely",
		"time": map[string]any{
			"created": int64(1700000000000),
			"updated": int64(1700000060000),
		},
	})

	state, ok := StatOpenCodeStorageSessionState(sessionPath)
	require.True(t, ok,
		"a session without a message dir is valid and capturable")
	require.NotEmpty(t, state)

	again, ok := StatOpenCodeStorageSessionState(sessionPath)
	require.True(t, ok)
	assert.Equal(t, state, again)
}

func TestStatOpenCodeStorageSessionStateSkipsUnusedProjectMetadata(
	t *testing.T,
) {
	root := t.TempDir()
	sessionPath := writeOpenCodeProviderStorageSession(
		t, root, "session", "ses_directory", "directory-app", "Directory Session",
	)
	projectPath := filepath.Join(root, "storage", "project", "global.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(projectPath), 0o755))
	require.NoError(t, os.WriteFile(projectPath, []byte("{"), 0o644))

	state, ok := StatOpenCodeStorageSessionState(sessionPath)
	require.True(t, ok,
		"a usable session directory must not depend on unused project metadata")
	require.NotEmpty(t, state)
}

func TestContentOpenCodeStorageStateFileChanges(t *testing.T) {
	for _, change := range []string{"byte flip", "rename part", "remove part", "remove directory", "add message", "add part", "remove message", "session filename", "message filename"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			path := writeOpenCodeProviderStorageSession(t, root, "session", "ses_state", "state-app", "State Session")
			message := filepath.Join(root, "storage", "message", "ses_state", "msg_1.json")
			part := filepath.Join(root, "storage", "part", "msg_1", "prt_1.json")
			if change == "session filename" {
				renamed := filepath.Join(filepath.Dir(path), "different.json")
				require.NoError(t, os.Rename(path, renamed))
				path = renamed
			}
			if change == "message filename" {
				require.NoError(t, os.Rename(message, filepath.Join(filepath.Dir(message), "different.json")))
			}
			before, ok := ContentOpenCodeStorageSessionState(path)
			require.True(t, ok)
			snapshot, err := loadOpenCodeStorageSnapshot(t.Context(), path, false, true)
			require.NoError(t, err)
			require.Equal(t, snapshot.contentDigest, before)
			switch change {
			case "byte flip", "session filename", "message filename":
				raw, err := os.ReadFile(part)
				require.NoError(t, err)
				raw[len(raw)-2] ^= 1
				require.NoError(t, os.WriteFile(part, raw, 0o600))
			case "rename part":
				require.NoError(t, os.Rename(part, filepath.Join(filepath.Dir(part), "renamed.json")))
			case "remove part":
				require.NoError(t, os.Remove(part))
			case "remove directory":
				require.NoError(t, os.Remove(part))
				require.NoError(t, os.Remove(filepath.Dir(part)))
			case "add message":
				writeOpenCodeStorageFile(t, filepath.Join(filepath.Dir(message), "new.json"), map[string]any{"id": "new"})
			case "add part":
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(part), "new.json"), []byte(`{}`), 0o600))
			case "remove message":
				require.NoError(t, os.Remove(message))
			}
			after, ok := ContentOpenCodeStorageSessionState(path)
			require.True(t, ok)
			require.NotEqual(t, before, after)
			if change == "remove part" {
				require.NoError(t, os.Remove(filepath.Dir(part)))
				empty, ok := ContentOpenCodeStorageSessionState(path)
				require.True(t, ok)
				require.Equal(t, after, empty)
			}
		})
	}
}

func TestContentOpenCodeStorageStateWithProjectMetadata(t *testing.T) {
	root := t.TempDir()
	path := writeOpenCodeProviderStorageSession(t, root, "session", "ses_state", "state-app", "State Session")
	writeOpenCodeStorageFile(t, path, map[string]any{"id": "ses_state"})
	project := filepath.Join(root, "storage", "project", "global.json")
	writeOpenCodeStorageFile(t, project, map[string]any{"worktree": "/home/user/code/state-app"})

	snapshot, err := loadOpenCodeStorageSnapshot(t.Context(), path, false, true)
	require.NoError(t, err)
	polled, ok := ContentOpenCodeStorageSessionState(path)
	require.True(t, ok)
	require.Equal(t, snapshot.contentDigest, polled)

	writeOpenCodeStorageFile(t, project, map[string]any{"worktree": "/home/user/code/changed"})
	changed, ok := ContentOpenCodeStorageSessionState(path)
	require.True(t, ok)
	require.NotEqual(t, polled, changed)
}
