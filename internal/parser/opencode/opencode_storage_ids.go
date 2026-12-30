// ABOUTME: Checks that an OpenCode storage fingerprint covers the part
// ABOUTME: directories walked by the session's stat signature.
package opencode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// OpenCodeStorageFingerprintMatchesNames reports whether the fingerprint's
// IDs name the directories walked by the stat signature.
func OpenCodeStorageFingerprintMatchesNames(sessionPath, hash string) bool {
	fp, ok := decodeOpenCodeStorageFingerprint(hash)
	if !ok || fp.Session == nil || fp.Session.ID != fileStem(sessionPath) {
		return false
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(sessionPath))))
	entries, err := os.ReadDir(filepath.Join(root, "storage", "message", fp.Session.ID))
	if err != nil {
		return false
	}
	var names, ids []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, fileStem(entry.Name()))
		}
	}
	for _, msg := range fp.Messages {
		ids = append(ids, msg.ID)
	}
	slices.Sort(names)
	slices.Sort(ids)
	return slices.Equal(names, ids)
}

func fileStem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}
