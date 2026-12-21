// ABOUTME: Change-detection state for file-backed OpenCode storage sessions,
// ABOUTME: built from the stat signature of every file the parser would read.
package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
)

// StatOpenCodeStorageSessionState captures a change-detection state for a
// file-backed OpenCode-format storage session: a digest over the name, size,
// and nanosecond mtime of the session JSON and of every message and part
// file under the session's message and part directories. It takes each
// message's part directory from its JSON ID through the parser's shared walk.
// Two equal states mean those files carry an identical stat signature, so a
// session whose state matches a previously verified one can skip re-parsing.
//
// The signature is deliberately per-file rather than an aggregate max-mtime:
// a composite max cannot see a child rewritten within one filesystem mtime
// granule or with a restored timestamp, while a per-file (name, size,
// mtimeNS) set narrows the blind spot to a same-size in-place rewrite that
// also preserves the file's mtime. Callers that learn about a change out of
// band (a watcher event naming a child file) must invalidate any trust in
// the previous state rather than rely on the stat signature alone.
//
// ok is false when the session file is missing or a directory listing
// fails, in which case the session must never be treated as unchanged.
func StatOpenCodeStorageSessionState(sessionPath string) (string, bool) {
	info, err := os.Stat(sessionPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	h := sha256.New()
	record := func(kind, name string, size, mtimeNS int64) {
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\n", kind, name, size, mtimeNS)
	}
	record(
		"session", filepath.Base(sessionPath),
		info.Size(), info.ModTime().UnixNano(),
	)
	var session struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
	}
	raw, err := os.ReadFile(sessionPath)
	if err != nil || json.Unmarshal(raw, &session) != nil {
		return "", false
	}
	if !openCodeUsableWorktree(strings.TrimSpace(session.Directory)) {
		projectPath := openCodeProjectPath(sessionPath)
		projectInfo, projectErr := os.Stat(projectPath)
		if projectErr == nil {
			if !projectInfo.Mode().IsRegular() {
				return "", false
			}
			projectRaw, err := os.ReadFile(projectPath)
			if err != nil {
				return "", false
			}
			record("project", filepath.Base(projectPath),
				projectInfo.Size(), projectInfo.ModTime().UnixNano())
			record("project-content", filepath.Base(projectPath),
				int64(len(projectRaw)), int64(crc32.ChecksumIEEE(projectRaw)))
		} else if !os.IsNotExist(projectErr) {
			return "", false
		} else {
			record("project-missing", filepath.Base(projectPath), 0, 0)
		}
	}

	root := filepath.Dir(filepath.Dir(filepath.Dir(
		filepath.Dir(sessionPath),
	)))
	err = walkOpenCodeStorageFiles(root, session.ID,
		func(entry os.DirEntry, raw []byte) (string, error) {
			info, err := entry.Info()
			if err != nil {
				return "", err
			}
			record("message", entry.Name(), info.Size(), info.ModTime().UnixNano())
			var msg struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil {
				return "", err
			}
			if msg.ID == "" {
				return "", fmt.Errorf("missing id")
			}
			return msg.ID, nil
		},
		func(id string, entry os.DirEntry, _ []byte) error {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			record("part", id+"/"+entry.Name(), info.Size(), info.ModTime().UnixNano())
			return nil
		},
	)
	if err != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}
