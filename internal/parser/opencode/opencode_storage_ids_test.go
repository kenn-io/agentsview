package opencode

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

func TestOpenCodeStorageFingerprintMatchesNames(t *testing.T) {
	for _, tc := range []struct {
		name, sessionName, sessionID, firstID, secondID, hash string
		want                                                  bool
	}{
		{name: "matching", sessionName: "ses", sessionID: "ses", firstID: "one", secondID: "two", want: true},
		{name: "swapped IDs", sessionName: "ses", sessionID: "ses", firstID: "two", secondID: "one", want: true},
		{name: "renamed message", sessionName: "ses", sessionID: "ses", firstID: "renamed", secondID: "two"},
		{name: "renamed session", sessionName: "renamed", sessionID: "ses", firstID: "one", secondID: "two"},
		{name: "duplicate IDs", sessionName: "ses", sessionID: "ses", firstID: "one", secondID: "one"},
		{name: "empty hash", sessionName: "ses", sessionID: "ses", hash: "empty"},
		{name: "other hash", sessionName: "ses", sessionID: "ses", hash: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			session := filepath.Join(root, "storage", "session", "global", tc.sessionName+".json")
			for _, path := range []string{session, filepath.Join(root, "storage", "message", tc.sessionID, "one.json"), filepath.Join(root, "storage", "message", tc.sessionID, "two.json")} {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, nil, 0o600))
			}
			hash := buildOpenCodeStorageFingerprintWithSession(&openCodeStorageFingerprintSession{ID: tc.sessionID}, []openCodeMessageRow{{id: tc.firstID}, {id: tc.secondID}}, nil)
			if tc.hash == "empty" {
				hash = ""
			}
			if tc.hash == "other" {
				hash = "unrelated"
			}
			require.Equal(t, tc.want, OpenCodeStorageFingerprintMatchesNames(session, hash))
		})
	}
}

func TestOpenCodeStorageFingerprintMatchesNamesWithoutReadingMessages(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced")
	}
	root := t.TempDir()
	session := filepath.Join(root, "storage", "session", "global", "ses.json")
	message := filepath.Join(root, "storage", "message", "ses", "msg.json")
	opencodefixture.WriteStorageFile(t, session, map[string]any{"id": "ses"})
	opencodefixture.WriteStorageFile(t, message, map[string]any{"id": "msg"})
	require.NoError(t, os.Chmod(message, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(message, 0o600)) })
	hash := buildOpenCodeStorageFingerprintWithSession(&openCodeStorageFingerprintSession{ID: "ses"}, []openCodeMessageRow{{id: "msg"}}, nil)
	require.True(t, OpenCodeStorageFingerprintMatchesNames(session, hash))
}
