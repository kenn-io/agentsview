package parser

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
)

// codexSessionMetaLineLimit bounds the first rollout line, which carries the
// session's instructions.
const codexSessionMetaLineLimit = 8 << 20

// CodexForkOrigin returns the thread a Codex rollout was forked from and when
// the fork was made, from the rollout's session_meta line. It returns "" for a
// rollout that isn't a fork.
func CodexForkOrigin(path string) (parentID, forkedAt string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	line, err := bufio.NewReader(io.LimitReader(f, codexSessionMetaLineLimit)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", "", err
	}
	meta := gjson.ParseBytes(line)
	if meta.Get("type").Str != "session_meta" {
		return "", "", nil
	}
	parentID = strings.TrimSpace(meta.Get("payload.forked_from_id").Str)
	if parentID == "" {
		return "", "", nil
	}
	return parentID, meta.Get("timestamp").Str, nil
}

// CodexMetadata is an immutable snapshot of the metadata directories for each
// transcript root. Each provider owns its snapshot; imports use their own paths.
type CodexMetadata struct{ roots map[string][]string }

func (m CodexMetadata) dirs(root string) []string {
	if dirs, ok := m.roots[root]; ok {
		return dirs
	}
	return []string{filepath.Dir(root)}
}

func (m CodexMetadata) IndexPaths(path string) []string {
	root := codexSessionRootForIndex(path)
	if root == "" {
		return nil
	}
	return m.IndexFiles(root)
}

// IndexFiles lists title indexes for one configured transcript root.
func (m CodexMetadata) IndexFiles(root string) []string {
	var paths []string
	for _, dir := range m.dirs(root) {
		paths = append(paths, filepath.Join(dir, CodexSessionIndexFilename))
	}
	return paths
}

func codexSessionRootForIndex(path string) string {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if base := filepath.Base(dir); base == "sessions" || base == "archived_sessions" {
			return dir
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
}

func codexRunHome(path string) string {
	sessions := codexSessionRootForIndex(path)
	if filepath.Base(sessions) != "sessions" {
		return ""
	}
	if _, _, ok := CodexSessionPathInfo(sessions, path); !ok {
		return ""
	}
	home := filepath.Dir(sessions)
	if !strings.HasPrefix(filepath.Base(home), ".codex-run-v1-") {
		return ""
	}
	return home
}

func codexRunMetadataPath(path string) string {
	if home := codexRunHome(path); home != "" {
		return filepath.Join(home, CodexRunMetadataFilename)
	}
	return ""
}

// CodexSupplementaryInputPaths returns the path-derived sidecars that can
// affect a transcript's parsed session. It omits paths that cannot be inferred
// from the transcript path.
func CodexSupplementaryInputPaths(sessionPath string) []string {
	var paths []string
	if indexPath := codexSessionIndexPath(sessionPath); indexPath != "" {
		paths = append(paths, indexPath)
	}
	if metadataPath := codexRunMetadataPath(sessionPath); metadataPath != "" {
		paths = append(paths, metadataPath)
	}
	return paths
}

// CodexRunMetadataFilename is the file roborev writes in each retained run
// home to record the label its caller gave the run.
const CodexRunMetadataFilename = "roborev.json"

// CodexRecordedLabel returns the label roborev recorded in the run home that
// holds the rollout at path, independent of configured roots. The home is the
// direct parent of the rollout's sessions directory and must be a marked
// .codex-run-v1- home. Missing, malformed, or empty metadata returns "" so
// callers keep the path-derived label. Read errors leave the session for retry.
// The label is display text and never names a path.
func CodexRecordedLabel(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	metadataPath := codexRunMetadataPath(path)
	if metadataPath == "" {
		return "", nil
	}
	data, err := os.ReadFile(metadataPath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var meta struct {
		Label string `json:"label"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return "", nil //nolint:nilerr // Invalid optional metadata uses the path-derived label.
	}
	return meta.Label, nil
}

// loadCodexSessionIndexes concatenates the title indexes at the given paths.
// Files are applied oldest first so the most recently written index wins
// when two homes both name the same session. A path that does not exist is
// skipped; the result is os.ErrNotExist only when every path is absent.
func loadCodexSessionIndexes(paths []string) (map[string]string, error) {
	type loaded struct {
		mtime  int64
		titles map[string]string
	}
	var found []loaded
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		titles, err := loadCodexSessionIndex(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = append(found, loaded{
			mtime: info.ModTime().UnixNano(), titles: titles,
		})
	}
	if len(found) == 0 {
		return nil, os.ErrNotExist
	}
	if len(found) == 1 {
		return found[0].titles, nil
	}
	sort.SliceStable(found, func(i, j int) bool {
		return found[i].mtime < found[j].mtime
	})
	merged := make(map[string]string)
	for _, entry := range found {
		maps.Copy(merged, entry.titles)
	}
	return merged, nil
}

// CodexMetadataProvider exposes the same metadata snapshot used by parsing to
// the engine's Codex title and freshness operations.
type CodexMetadataProvider interface{ Metadata() CodexMetadata }

func (m CodexMetadata) ReadThreadName(
	sessionPath, sessionID string,
) (string, bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", false, nil
	}
	indexPaths := m.IndexPaths(sessionPath)
	if len(indexPaths) == 0 {
		return "", false, nil
	}
	titles, err := loadCodexSessionIndexes(indexPaths)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	title, ok := titles[CodexThreadIDFromSessionKey(sessionID)]
	return strings.TrimSpace(title), ok, nil
}

func (m CodexMetadata) Verify(sessionPath string) error {
	indexPaths := m.IndexPaths(sessionPath)
	if len(indexPaths) == 0 {
		return nil
	}
	_, err := loadCodexSessionIndexes(indexPaths)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m CodexMetadata) EffectiveMtime(sessionPath string, fileMtime int64) int64 {
	for _, idxPath := range m.IndexPaths(sessionPath) {
		if si, err := os.Stat(idxPath); err == nil {
			if idxMtime := si.ModTime().UnixNano(); idxMtime > fileMtime {
				fileMtime = idxMtime
			}
		}
	}
	return fileMtime
}
