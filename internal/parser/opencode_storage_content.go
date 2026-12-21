package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type storageContentRecorder struct{ lines []string }

func (r *storageContentRecorder) add(kind, name string, raw []byte) {
	if r == nil {
		return
	}
	sum := sha256.Sum256(raw)
	r.lines = append(r.lines, fmt.Sprintf("%s\x00%s\x00%x\n", kind, name, sum))
}
func (r *storageContentRecorder) sum() string {
	sort.Strings(r.lines)
	h := sha256.New()
	for _, line := range r.lines {
		h.Write([]byte(line))
	}
	return hex.EncodeToString(h.Sum(nil))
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
	if !openCodeUsableWorktree(session.Directory) {
		project := openCodeProjectPath(path)
		raw, err := os.ReadFile(project)
		if err != nil && !os.IsNotExist(err) {
			return "", false
		}
		if err == nil {
			var p openCodeProjectFile
			if json.Unmarshal(raw, &p) != nil {
				return "", false
			}
			rec.add("project", filepath.Base(project), raw)
		}
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(path))))
	dir := filepath.Join(root, "storage", "message", session.ID)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return "", false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", false
		}
		rec.add("message", e.Name(), raw)
		var msg struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &msg) != nil || msg.ID == "" {
			return "", false
		}
		partsDir := filepath.Join(root, "storage", "part", msg.ID)
		parts, err := os.ReadDir(partsDir)
		if err != nil && !os.IsNotExist(err) {
			return "", false
		}
		for _, p := range parts {
			if p.IsDir() || !strings.HasSuffix(p.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(partsDir, p.Name()))
			if err != nil {
				return "", false
			}
			rec.add("part", msg.ID+"/"+p.Name(), raw)
		}
	}
	return rec.sum(), true
}
