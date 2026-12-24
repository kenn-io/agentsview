package parser

import (
	"path/filepath"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

// VirtualSourcePath identifies one logical source inside a shared physical
// container path, for example one conversation row inside a SQLite database.
func VirtualSourcePath(containerPath, sourceID string) string {
	return containerPath + "#" + sourceID
}

// ParseVirtualSourcePath splits a path created by VirtualSourcePath.
func ParseVirtualSourcePath(path string) (string, string, bool) {
	containerPath, sourceID, ok := strings.CutLast(path, "#")
	if !ok {
		return "", "", false
	}
	if containerPath == "" || sourceID == "" {
		return "", "", false
	}
	return containerPath, sourceID, true
}

// ParseVirtualSourcePathForBase splits a virtual source path and verifies that
// the physical container has the expected base filename.
func ParseVirtualSourcePathForBase(
	path string,
	baseName string,
) (string, string, bool) {
	containerPath, sourceID, ok := ParseVirtualSourcePath(path)
	if !ok || filepath.Base(containerPath) != baseName {
		return "", "", false
	}
	return containerPath, sourceID, true
}

const aiderHistoryFile = ".aider.chat.history.md"

const aiderVPathSep = "#"

// ParseAiderVirtualPath splits a virtual aider source path back into its
// physical history-file path and run index. It validates that the base
// name is the aider history file and the index is a non-negative
// integer, so a real path (no "#") or any other "#"-bearing path is
// rejected. Mirrors ParseShelleyVirtualPath.
func ParseAiderVirtualPath(path string) (string, int, bool) {
	physical, idxStr, ok := strings.CutLast(path, aiderVPathSep)
	if !ok {
		return "", 0, false
	}
	if filepath.Base(physical) != aiderHistoryFile || idxStr == "" {
		return "", 0, false
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 {
		return "", 0, false
	}
	return physical, idx, true
}

// VisualStudioCopilotVirtualPath pairs a trace file with one conversation ID.
// A single physical trace file can hold spans for multiple conversations, so
// each conversation is tracked as its own work item under this virtual path.
func VisualStudioCopilotVirtualPath(tracePath, conversationID string) string {
	conversationID = canonicalVisualStudioCopilotConversationID(conversationID)
	return VirtualSourcePath(tracePath, conversationID)
}

func canonicalVisualStudioCopilotConversationID(id string) string {
	if isVisualStudioCopilotVS2026SessionID(id) {
		return strings.ToLower(id)
	}
	return id
}

// IsVisualStudioCopilotTraceFile reports whether path names a Visual Studio
// Copilot OpenTelemetry trace file. Callers outside the parser use it to detect
// a physical trace path whose synced sessions are stored under
// <traceFile>#<conversationID> virtual paths.
func IsVisualStudioCopilotTraceFile(path string) bool {
	base := filepath.Base(path)
	return strings.HasSuffix(base, ".jsonl") &&
		strings.Contains(base, "_VSGitHubCopilot_traces")
}

func isVisualStudioCopilotConversationPath(path string) bool {
	return IsVisualStudioCopilotTraceFile(path) ||
		isVisualStudioCopilotVS2026SessionPath(path)
}

func isVisualStudioCopilotVS2026SessionPath(path string) bool {
	if !isVisualStudioCopilotVS2026SessionFileName(filepath.Base(path)) {
		return false
	}

	parts := strings.Split(filepath.ToSlash(filepath.Dir(path)), "/")
	if len(parts) < 4 {
		return false
	}
	return strings.EqualFold(parts[len(parts)-1], "sessions") &&
		strings.EqualFold(parts[len(parts)-3], "copilot-chat")
}

func isVisualStudioCopilotVS2026SessionFileName(name string) bool {
	return isVisualStudioCopilotVS2026SessionID(name)
}

func isVisualStudioCopilotVS2026SessionID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isVisualStudioCopilotVS2026Hex(c) {
				return false
			}
		}
	}
	return true
}

func isVisualStudioCopilotVS2026Hex(c rune) bool {
	return (c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'f') ||
		(c >= 'A' && c <= 'F')
}

// ResolveSourceFilePath maps a stored session source path to a path that can
// be opened on disk. Visual Studio Copilot stores a
// <traceFile>#<conversationID> virtual path whose conversations share one
// physical trace file, and aider stores a <historyFile>#<runIdx> virtual
// path whose runs share one physical history file, and Windsurf stores a
// <state.vscdb>#<sessionID> virtual path whose chats share one SQLite DB.
// These resolve to the physical source file. Every other agent stores a real
// path, returned unchanged.
func ResolveSourceFilePath(storedPath string) string {
	if tracePath, _, ok := splitVisualStudioCopilotVirtualPath(storedPath); ok {
		return tracePath
	}
	if historyPath, _, ok := ParseAiderVirtualPath(storedPath); ok {
		return historyPath
	}
	if dbPath, _, ok := SplitWindsurfVirtualPath(storedPath); ok {
		return dbPath
	}
	if dbPath, _, ok := ParseVirtualSourcePathForBase(storedPath, "state.db"); ok {
		return dbPath
	}
	return storedPath
}

// splitVisualStudioCopilotVirtualPath splits a <traceFile>#<conversationID>
// virtual source path into its physical trace file and conversation ID. It
// builds on the provider-neutral ParseVirtualSourcePath splitter and adds the
// Visual Studio Copilot validation: the container must name a trace file path and
// source ID must be a valid conversation ID. It returns ok=false for a plain
// trace-file path.
func splitVisualStudioCopilotVirtualPath(
	sourcePath string,
) (tracePath, conversationID string, ok bool) {
	tracePath, conversationID, ok = ParseVirtualSourcePath(sourcePath)
	if !ok {
		return "", "", false
	}
	if !isVisualStudioCopilotConversationPath(tracePath) ||
		!IsValidSessionID(conversationID) {
		return "", "", false
	}
	conversationID = canonicalVisualStudioCopilotConversationID(conversationID)
	return tracePath, conversationID, true
}

const windsurfStateDBName = "state.vscdb"

func SplitWindsurfVirtualPath(path string) (string, string, bool) {
	return splitWindsurfVirtualPath(path)
}

func splitWindsurfVirtualPath(path string) (string, string, bool) {
	return ParseVirtualSourcePathForBase(path, windsurfStateDBName)
}
