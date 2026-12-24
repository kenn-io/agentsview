package parser

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/tidwall/gjson"
)

// PreservesStoredSessionName reports whether a parse carries no title signal
// for an agent whose titles live outside the transcript.
func PreservesStoredSessionName(sess ParsedSession) bool {
	return (sess.Agent == AgentCodex ||
		sess.Agent == AgentAntigravity ||
		sess.Agent == AgentAntigravityCLI ||
		sess.Agent == AgentQoder) && !sess.SessionNamePresent
}

const copilotReportedCostSource = "copilot-reported"

// normalizeCopilotModel converts the model identifier used in
// Copilot session events to the form used in the pricing catalog.
// Claude model IDs use dots in version numbers in Copilot events
// (e.g. "claude-sonnet-4.6") but hyphens in the pricing catalog
// (e.g. "claude-sonnet-4-6"). Other model families such as GPT
// already use dots in the catalog (e.g. "gpt-5.4"), so only
// claude-prefixed names are normalized.
func normalizeCopilotModel(model string) string {
	if strings.HasPrefix(model, "claude-") {
		return strings.ReplaceAll(model, ".", "-")
	}
	return model
}

// DefaultCursorMaxTranscriptMB is the default largest Cursor transcript, in
// MiB, that the parser reads into memory. Cursor transcripts are typically
// under 500 KB; 10 MiB provides generous headroom.
const DefaultCursorMaxTranscriptMB = 10

// cursorMaxTranscriptBytes holds the configured transcript cap. It is
// process-wide so every provider instance, the sync-worker child, and the S3
// skip cache agree on which transcripts are oversized.
var cursorMaxTranscriptBytes atomic.Int64

// SetCursorMaxTranscriptMB sets the largest Cursor transcript, in MiB, that
// the parser reads. A value below 1 restores the default.
func SetCursorMaxTranscriptMB(mb int) {
	if mb < 1 {
		mb = DefaultCursorMaxTranscriptMB
	}
	cursorMaxTranscriptBytes.Store(int64(mb) << 20)
}

// FXCompleteFileResultSourcePrefix, followed by the tool name, identifies a
// local file result with an explicit outcome and complete provider payload.
const FXCompleteFileResultSourcePrefix = "fx_complete_file_result:"

// GrokMissingUsage identifies missing billing rows and turn totals.
// The legacy update stream can supply billing without a full turn count.
type GrokMissingUsage struct {
	Legacy, Unified bool
	LegacyTurns     bool
	UnifiedTurns    int
	SignalOutput    int `json:",omitzero"` // 1.x fallback already included in the parsed total
}

// IsGrokAgentHostSourcePath reports whether path is a Grok CLI 2.x agent-host
// session source (anchored by meta.json) rather than a legacy 1.x summary.json.
func IsGrokAgentHostSourcePath(path string) bool {
	return filepath.Base(path) == "meta.json"
}

func hermesStatePaths(root string) (stateDB, sessionsDir string, ok bool) {
	if root == "" {
		return "", "", false
	}
	info, err := os.Stat(root)
	if err == nil && !info.IsDir() &&
		filepath.Base(root) == "state.db" {
		dir := filepath.Dir(root)
		return root, filepath.Join(dir, "sessions"), true
	}
	if st := filepath.Join(root, "state.db"); IsRegularFile(st) {
		return st, filepath.Join(root, "sessions"), true
	}
	if filepath.Base(root) == "sessions" {
		parent := filepath.Dir(root)
		st := filepath.Join(parent, "state.db")
		if IsRegularFile(st) {
			return st, root, true
		}
	}
	return "", "", false
}

// HermesCronJobName strips the run timestamp from a recorded job title.
func HermesCronJobName(job, title string) string {
	job, _, _ = strings.Cut(job, ":")
	before, after, ok := strings.CutLast(title, " · ")
	if !ok || strings.TrimSpace(after) == "" {
		return ""
	}
	name := strings.TrimSpace(before)
	if name == job || name == "cron "+job {
		return ""
	}
	return name
}

func ResolveHermesWatchRoots(root string) []string {
	root = filepath.Clean(root)
	if _, sessionsDir, ok := hermesArchiveRootPaths(root); ok {
		return []string{sessionsDir}
	}
	return []string{root}
}

func ResolveHermesShallowWatchRoots(root string) []string {
	root = filepath.Clean(root)
	if stateDB, _, ok := hermesArchiveRootPaths(root); ok {
		return []string{filepath.Dir(stateDB)}
	}
	return nil
}

func hermesArchiveRootPaths(root string) (stateDB, sessionsDir string, ok bool) {
	root = filepath.Clean(root)
	if stateDB, sessionsDir, ok := hermesStatePaths(root); ok {
		return stateDB, sessionsDir, true
	}
	switch filepath.Base(root) {
	case "state.db":
		return root, filepath.Join(filepath.Dir(root), "sessions"), true
	case "sessions":
		return filepath.Join(filepath.Dir(root), "state.db"), root, true
	default:
		stateDB = filepath.Join(root, "state.db")
		sessionsDir = filepath.Join(root, "sessions")
		if IsRegularFile(stateDB) {
			return stateDB, sessionsDir, true
		}
		if info, err := os.Stat(sessionsDir); err == nil && info.IsDir() {
			return stateDB, sessionsDir, true
		}
		return "", "", false
	}
}

const openCodeStorageFingerprintPrefix = "opencode-storage:v1:"

func HasOpenCodeStorageFingerprint(hash string) bool {
	return strings.HasPrefix(hash, openCodeStorageFingerprintPrefix)
}

func piPersistedPathSessionID(value string) string {
	base := piPersistedPathBase(value)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func piPersistedPathBase(value string) string {
	return filepath.Base(strings.ReplaceAll(value, `\`, "/"))
}

func parsePiCompactionMessage(
	line string, ordinal int, sourceUUID, sourceParentUUID string,
) *ParsedMessage {
	summary := gjson.Get(line, "summary").Str
	ts := parseTimestamp(gjson.Get(line, "timestamp").Str)
	boundary := compactBoundary(summary, ts)
	boundary.Ordinal = ordinal
	boundary.SourceUUID = sourceUUID
	boundary.SourceParentUUID = sourceParentUUID
	return &boundary
}

// IsPiRawCaptureAgent reports whether agent belongs to the Pi-family providers
// enabled for hosted raw capture (excluding Direct API).
func IsPiRawCaptureAgent(agent AgentType) bool {
	switch agent {
	case AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent:
		return true
	default:
		return false
	}
}

var vibeUnifiedSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
