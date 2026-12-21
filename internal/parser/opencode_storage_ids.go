// ABOUTME: Checks that a file-backed OpenCode storage session's IDs match
// ABOUTME: the file names its stat signature is built from.
package parser

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
)

// OpenCodeStorageIDsMatchNames reports whether the session JSON's ID and
// every message JSON's ID equal their file stems. The parse reads message
// files under the session's JSON ID and part files under each message's
// JSON ID, while StatOpenCodeStorageSessionState walks directories named
// after file stems. When the two differ, the stat signature cannot see a
// changed message or part, so the session must not be trusted as unchanged.
// It returns false when anything cannot be read.
func OpenCodeStorageIDsMatchNames(sessionPath string) bool {
	root := filepath.Dir(filepath.Dir(filepath.Dir(
		filepath.Dir(sessionPath),
	)))
	sessionID := fileStem(sessionPath)
	if !jsonFileIDMatches(sessionPath, sessionID) {
		return false
	}
	messageDir := filepath.Join(root, "storage", "message", sessionID)
	entries, err := os.ReadDir(messageDir)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if !jsonFileIDMatches(
			filepath.Join(messageDir, entry.Name()), fileStem(entry.Name()),
		) {
			return false
		}
	}
	return true
}

func fileStem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

func jsonFileIDMatches(path, want string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var v struct {
		ID string `json:"id"`
	}
	return json.Unmarshal(raw, &v) == nil && v.ID == want
}
