package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"strings"
)

// storageContentRecorder hashes records in the shared walk's sorted file order.
type storageContentRecorder struct{ digest hash.Hash }

// add records a file using its already computed content hash.
func (r *storageContentRecorder) addHash(kind, name string, sum [sha256.Size]byte) {
	if r == nil {
		return
	}
	if r.digest == nil {
		r.digest = sha256.New()
	}
	r.digest.Write([]byte(kind + "\x00" + name + "\x00"))
	r.digest.Write(sum[:])
}

// add records bytes read outside the message and part loader.
func (r *storageContentRecorder) add(kind, name string, raw []byte) {
	if r != nil {
		r.addHash(kind, name, sha256.Sum256(raw))
	}
}

// sum returns the digest of all recorded files.
func (r *storageContentRecorder) sum() string {
	if r == nil || r.digest == nil {
		return ""
	}
	return hex.EncodeToString(r.digest.Sum(nil))
}

// walkOpenCodeStorageFiles follows the IDs in message JSON, as the parser does.
func walkOpenCodeStorageFiles(root, sessionID string,
	message func(os.DirEntry, []byte) (string, error),
	part func(string, os.DirEntry, []byte) error,
) error {
	dir := filepath.Join(root, "storage", "message", sessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading opencode message dir %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading opencode message file %s: %w", path, err)
		}
		id, err := message(entry, raw)
		if err != nil {
			return fmt.Errorf("decoding opencode message file %s: %w", path, err)
		}
		partDir := filepath.Join(root, "storage", "part", id)
		parts, err := os.ReadDir(partDir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("reading opencode part dir %s: %w", partDir, err)
		}
		for _, p := range parts {
			if p.IsDir() || !strings.HasSuffix(p.Name(), ".json") {
				continue
			}
			path := filepath.Join(partDir, p.Name())
			raw, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("reading opencode part file %s: %w", path, err)
			}
			if err := part(id, p, raw); err != nil {
				return fmt.Errorf("decoding opencode part file %s: %w", path, err)
			}
		}
	}
	return nil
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
	err = walkOpenCodeStorageFiles(root, session.ID,
		func(entry os.DirEntry, raw []byte) (string, error) {
			rec.add("message", entry.Name(), raw)
			var msg struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil {
				return "", err
			}
			if msg.ID == "" {
				return "", errors.New("missing id")
			}
			return msg.ID, nil
		},
		func(id string, entry os.DirEntry, raw []byte) error {
			rec.add("part", id+"/"+entry.Name(), raw)
			return nil
		},
	)
	if err != nil {
		return "", false
	}
	if _, err = resolveOpenCodeStorageWorktreeRecorded(path, session.Directory, rec); err != nil {
		return "", false
	}
	return rec.sum(), true
}
