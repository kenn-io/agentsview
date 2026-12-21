package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContentOpenCodeStorageStateFileChanges(t *testing.T) {
	for _, change := range []string{"byte flip", "rename part", "remove part", "remove directory", "add message", "add part", "remove message", "session filename", "message filename"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			path := writeOpenCodeProviderStorageSession(t, root, "session", "ses_state", "state-app", "State Session")
			message := filepath.Join(root, "storage", "message", "ses_state", "msg_1.json")
			part := filepath.Join(root, "storage", "part", "msg_1", "prt_1.json")
			before, ok := ContentOpenCodeStorageSessionState(path)
			require.True(t, ok)
			snapshot, err := loadOpenCodeStorageSnapshot(t.Context(), path, false, true)
			require.NoError(t, err)
			require.Equal(t, snapshot.contentDigest, before)
			switch change {
			case "byte flip":
				raw, err := os.ReadFile(part)
				require.NoError(t, err)
				raw[len(raw)-2] ^= 1
				require.NoError(t, os.WriteFile(part, raw, 0o600))
			case "session filename":
				renamed := filepath.Join(filepath.Dir(path), "different.json")
				require.NoError(t, os.Rename(path, renamed))
				path = renamed
			case "message filename":
				require.NoError(t, os.Rename(message, filepath.Join(filepath.Dir(message), "different.json")))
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

func TestContentOpenCodeStorageStateMissingPartsAndInvalidInput(t *testing.T) {
	for _, mode := range []string{"no parts", "bad session", "bad message", "missing session"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			path := writeOpenCodeProviderStorageSession(t, root, "session", "ses_state", "state-app", "State Session")
			switch mode {
			case "no parts":
				require.NoError(t, os.RemoveAll(filepath.Join(root, "storage", "part")))
			case "bad session":
				require.NoError(t, os.WriteFile(path, []byte(`{`), 0o600))
			case "bad message":
				require.NoError(t, os.WriteFile(filepath.Join(root, "storage", "message", "ses_state", "msg_1.json"), []byte(`{`), 0o600))
			case "missing session":
				require.NoError(t, os.Remove(path))
			}
			digest, ok := ContentOpenCodeStorageSessionState(path)
			if mode != "no parts" {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			snapshot, err := loadOpenCodeStorageSnapshot(t.Context(), path, false, true)
			require.NoError(t, err)
			require.Equal(t, snapshot.contentDigest, digest)
		})
	}
}
