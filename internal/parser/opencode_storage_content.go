package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// storageContentRecorder records parse inputs independently of traversal order.
type storageContentRecorder struct{ records []string }

func (r *storageContentRecorder) add(kind, name string, raw []byte) string {
	if r == nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	r.records = append(r.records, kind+"\x00"+name+"\x00"+digest)
	return digest
}
func (r *storageContentRecorder) sum() string {
	if r == nil {
		return ""
	}
	sort.Strings(r.records)
	sum := sha256.Sum256([]byte(strings.Join(r.records, "\n")))
	return hex.EncodeToString(sum[:])
}

// ContentOpenCodeStorageSessionState hashes the bytes and names read by the storage parser.
func ContentOpenCodeStorageSessionState(path string) (string, bool) {
	rec := &storageContentRecorder{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	rec.add("session", filepath.Base(path), raw)
	var session struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
	}
	if json.Unmarshal(raw, &session) != nil || session.ID == "" {
		return "", false
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(path))))
	entries, err := os.ReadDir(filepath.Join(root, "storage", "message", session.ID))
	if err != nil && !os.IsNotExist(err) {
		return "", false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, "storage", "message", session.ID, entry.Name()))
		if err != nil {
			return "", false
		}
		rec.add("message", entry.Name(), raw)
		var msg struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &msg) != nil || msg.ID == "" {
			return "", false
		}
		parts, err := os.ReadDir(filepath.Join(root, "storage", "part", msg.ID))
		if err != nil && !os.IsNotExist(err) {
			return "", false
		}
		for _, part := range parts {
			if part.IsDir() || !strings.HasSuffix(part.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(root, "storage", "part", msg.ID, part.Name()))
			if err != nil {
				return "", false
			}
			rec.add("part", msg.ID+"/"+part.Name(), raw)
		}
	}
	if _, err = resolveOpenCodeStorageWorktreeRecorded(path, session.Directory, rec); err != nil {
		return "", false
	}
	return rec.sum(), true
}
