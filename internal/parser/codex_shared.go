package parser

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var errCodexIncrementalNeedsFullParse = errors.New(
	"codex incremental event requires full parse",
)

var codexControlWrappers = []string{
	"command-message", "command-name", "command-args", "local-command-caveat", "local-command-stderr", "local-command-stdout", "task-notification", "system-reminder", "ide_opened_file", "ide_selection",
}

// codexControlWrapperEnd matches nested recognized wrappers. A mismatched or
// incomplete wrapper stays in the title with all of its content.
func codexControlWrapperEnd(content string) (int, bool) {
	var stack []string
	for pos := 0; pos < len(content); {
		start := strings.IndexByte(content[pos:], '<')
		if start < 0 {
			return 0, false
		}
		start += pos
		if len(stack) == 0 && start != 0 {
			return 0, false
		}
		end := strings.IndexByte(content[start:], '>')
		if end < 0 {
			return 0, false
		}
		end += start
		if nested := strings.IndexByte(content[start+1:end], '<'); nested >= 0 {
			if len(stack) == 0 {
				return 0, false
			}
			pos = start + 1 + nested
			continue
		}
		tag := content[start+1 : end]
		closing := strings.HasPrefix(tag, "/")
		name := strings.TrimPrefix(tag, "/")
		if !slices.Contains(codexControlWrappers, name) {
			if len(stack) == 0 {
				return 0, false
			}
			pos = end + 1
			continue
		}
		if closing {
			if len(stack) == 0 || stack[len(stack)-1] != name {
				return 0, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return end + 1, true
			}
		} else {
			stack = append(stack, name)
		}
		pos = end + 1
	}
	return 0, false
}

func isCodexImageOpening(text string) bool {
	return text == "<image>" || strings.HasPrefix(text, "<image ") && strings.HasSuffix(text, ">")
}

// CodexShellPrompt returns the typed shortcut from a shell command record.
func CodexShellPrompt(content string) (string, bool) {
	if body, ok := wrappedText(content, "user_shell_command"); ok {
		command, rest, closed := strings.Cut(body, "</command>")
		command, opened := strings.CutPrefix(command, "<command>")
		if _, result := wrappedText(rest, "result"); opened && closed && result {
			return "!" + strings.TrimSpace(command), true
		}
	}
	return "", false
}

// StripLegacyCodexImageWrappers removes adjacent marker lines left by older
// parsers, which skipped the image block but kept both surrounding text blocks.
func StripLegacyCodexImageWrappers(content string) string {
	if !strings.Contains(content, "<image") {
		return content
	}
	lines := strings.Split(content, "\n")
	kept := lines[:0]
	for i := 0; i < len(lines); i++ {
		if isCodexImageOpening(lines[i]) && i+1 < len(lines) && lines[i+1] == "</image>" {
			i++
			continue
		}
		kept = append(kept, lines[i])
	}
	return strings.Join(kept, "\n")
}

// CodexSessionIndexFilename is the name of the Codex index file that maps
// session UUIDs to their (renameable) thread titles. It sits next to the
// sessions/ and archived_sessions/ directories.
const CodexSessionIndexFilename = "session_index.jsonl"

func codexSessionIndexPath(sessionPath string) string {
	dir := filepath.Dir(sessionPath)
	for dir != "" {
		base := filepath.Base(dir)
		if base == "sessions" || base == "archived_sessions" {
			return filepath.Join(
				filepath.Dir(dir), CodexSessionIndexFilename,
			)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// IsIncrementalFullParseFallback reports whether an incremental
// parse error requires the caller to fall back to a full parse.
func IsIncrementalFullParseFallback(err error) bool {
	return errors.Is(err, errCodexIncrementalNeedsFullParse) ||
		errors.Is(err, ErrIncrementalNeedsFullParse) ||
		errors.Is(err, ErrClaudeIncrementalNeedsFullParse)
}

// CodexCloudAccountFromPath returns the account key of the login a Codex
// cloud mirror file was fetched for. The fetcher stores each login's
// mirrors in a directory named by its key, a hash of the workspace and
// user IDs, so every computer that syncs the login agrees on it. It returns
// empty when the file's directory is not named by a key.
func CodexCloudAccountFromPath(path string) string {
	dir := path[:max(strings.LastIndexAny(path, `/\`), 0)]
	key := dir[strings.LastIndexAny(dir, `/\`)+1:]
	if !IsCodexCloudAccountKey(key) {
		return ""
	}
	return key
}

// IsCodexCloudAccountKey reports whether key has the form of a Codex cloud
// account key: 32 lowercase hex characters.
func IsCodexCloudAccountKey(key string) bool {
	return len(key) == 32 && strings.Trim(key, "0123456789abcdef") == ""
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

// codexFormatAgents lists the agents whose sessions are Codex rollout JSONL
// served by the shared Codex provider: Codex itself and the forks that
// relabel its results onto their own ID prefix.
var codexFormatAgents = []AgentType{
	AgentCodex, AgentTraeX, AgentAugureCode, AgentInterpreter,
}

// CodexFormatAgents returns the agents whose sessions are Codex rollout
// JSONL, Codex first.
func CodexFormatAgents() []AgentType { return slices.Clone(codexFormatAgents) }

// IsCodexFormatAgent reports whether an agent's sessions are Codex rollout
// JSONL served by the shared Codex provider.
func IsCodexFormatAgent(agent AgentType) bool {
	return slices.Contains(codexFormatAgents, agent)
}

func codexSourceKey(agent AgentType, uuid string) string {
	return string(agent) + ":" + uuid
}

// CodexSourceKey is the discovery identity of a Codex-format session UUID
// under the given agent. Every on-disk copy of a duplicated UUID shares this
// key, so the sync engine's reconciliation index resolves same-UUID
// replacements with one bounded lookup instead of an archive walk. The agent
// keeps Codex and its TraeX fork in separate identity namespaces even when
// both archives happen to hold the same UUID.
func CodexSourceKey(agent AgentType, uuid string) string {
	return codexSourceKey(agent, uuid)
}

// CodexRetryLogCursor anchors the highest row already consumed. If Codex
// rotates the database or prunes the anchor, replay the short retained window.
// The destination deduplicates replayed events by Key.
type CodexRetryLogCursor struct {
	ID      int64
	Seconds int64
	Nanos   int64
}

type CodexRetryLogEvent struct {
	Key        string
	ThreadID   string
	TurnID     string
	OccurredAt time.Time
	Retries    int
	MaxRetries int
	Wait       time.Duration
	Reason     string
}

// Codex compresses a rollout whose file has not changed for a week to
// rollout-<ts>-<uuid>.jsonl.zst and removes the plain file, keeping the
// file's modification time. The compressed file contains the original JSONL
// bytes, not a separate transcript. Codex reads prefer the plain sibling while
// both exist. Resuming a compressed rollout restores the JSONL at the same
// path and removes the compressed file before returning for append.
// Compression does not replicate sessions into other configured roots.
//
// Upstream lifecycle and source links are recorded in
// docs/internal/session-format-sources.md under Codex. Keep representation
// selection distinct from policies for independently imported copies.
//
// AgentsView decodes the compressed stream once through io.Reader. Compressed
// rollouts are parsed in full; no checkpoint or cursor resumes from offsets
// into their compressed bytes.
const (
	codexRolloutSuffix           = ".jsonl"
	codexCompressedRolloutSuffix = ".jsonl.zst"
)

// hasCodexRolloutSuffix reports whether path names a rollout in either of
// the forms Codex writes.
func hasCodexRolloutSuffix(path string) bool {
	return strings.HasSuffix(path, codexRolloutSuffix) ||
		strings.HasSuffix(path, codexCompressedRolloutSuffix)
}

// codexRolloutStem strips the plain or compressed rollout suffix from a
// filename, so both forms of one rollout share a stem.
func codexRolloutStem(name string) string {
	name = strings.TrimSuffix(name, codexCompressedRolloutSuffix)
	return strings.TrimSuffix(name, codexRolloutSuffix)
}
