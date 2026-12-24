package sync

import (
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// roocodeEffectiveStat returns the composite size and latest mtime of
// a RooCode task's history_item.json and its ui_messages.json sibling
// using stat calls only. The values mirror what
// rooCodeFingerprintSource stamps on stored sessions (summed size,
// max mtime), so a stat-only comparison against the stored row is
// sufficient to detect any change to either file.
func roocodeEffectiveStat(historyPath string, info os.FileInfo) (int64, int64) {
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	msgPath := filepath.Join(filepath.Dir(historyPath), "ui_messages.json")
	if msgInfo, err := os.Stat(msgPath); err == nil && !msgInfo.IsDir() {
		size += msgInfo.Size()
		if ts := msgInfo.ModTime().UnixNano(); ts > mtime {
			mtime = ts
		}
	}
	return size, mtime
}

// clineEffectiveStat returns the composite size and latest mtime of
// a Cline session's <id>.json, its <id>.messages.json sibling, and any
// teammate *.messages.json files using stat calls only. The values mirror
// what clineFingerprintSource stamps on stored sessions (summed size, max mtime).
func clineEffectiveStat(metaPath string, info os.FileInfo) (int64, int64) {
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	dir := filepath.Dir(metaPath)
	sessionID := filepath.Base(dir)
	msgPath := filepath.Join(dir, sessionID+".messages.json")
	if msgInfo, err := os.Lstat(msgPath); err == nil && msgInfo.Mode().IsRegular() {
		size += msgInfo.Size()
		if ts := msgInfo.ModTime().UnixNano(); ts > mtime {
			mtime = ts
		}
	}
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if parser.IsClineTeammateMessagesFile(sessionID, name) {
				teammatePath := filepath.Join(dir, name)
				if tInfo, err := os.Lstat(teammatePath); err == nil && tInfo.Mode().IsRegular() {
					size += tInfo.Size()
					if ts := tInfo.ModTime().UnixNano(); ts > mtime {
						mtime = ts
					}
				}
			}
		}
	}
	return size, mtime
}

// kiloLegacyEffectiveStat returns the composite size and latest mtime of
// a Kilo Legacy task's task_metadata.json, ui_messages.json, and
// api_conversation_history.json using stat calls only. The values mirror
// what kiloLegacyFingerprintSource stamps on stored sessions (summed
// size, max mtime), so a stat-only comparison against the stored row is
// sufficient to detect any change to any of the three files.
func kiloLegacyEffectiveStat(metadataPath string, info os.FileInfo) (int64, int64) {
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	dir := filepath.Dir(metadataPath)
	for _, name := range []string{
		"ui_messages.json",
		"api_conversation_history.json",
	} {
		sibPath := filepath.Join(dir, name)
		sibInfo, err := os.Stat(sibPath)
		if err != nil || sibInfo.IsDir() {
			continue
		}
		size += sibInfo.Size()
		if ts := sibInfo.ModTime().UnixNano(); ts > mtime {
			mtime = ts
		}
	}
	return size, mtime
}

// copilotEffectiveMtime returns max(events.jsonl mtime,
// workspace.yaml mtime). For flat .jsonl sessions (no
// workspace.yaml sibling) it returns the events.jsonl mtime.
func copilotEffectiveMtime(eventsPath string, info os.FileInfo) int64 {
	m := info.ModTime().UnixNano()
	if filepath.Base(eventsPath) != "events.jsonl" {
		return m
	}
	yamlPath := filepath.Join(
		filepath.Dir(eventsPath), "workspace.yaml",
	)
	if yi, err := os.Stat(yamlPath); err == nil {
		if ym := yi.ModTime().UnixNano(); ym > m {
			m = ym
		}
	}
	return m
}

func reasonixEffectiveInfo(path string, info os.FileInfo) os.FileInfo {
	size, mtime := parser.ReasonixSourceStat(path, info)
	return fakeSnapshotInfo{fSize: size, fMtime: mtime}
}

// vibeEffectiveInfo returns size/mtime for a Vibe session that account
// for the sibling meta.json file: size is the sum of both files, and
// mtime is the larger of the two. Returns info unchanged when meta.json
// is absent or unreadable.
func vibeEffectiveInfo(path string, info os.FileInfo) os.FileInfo {
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	siblings := []string{filepath.Join(filepath.Dir(path), "meta.json")}
	// A unified session's running turn is appended to its journal segment.
	if journal, ok := parser.VibeUnifiedJournalPath(path); ok {
		siblings = append(siblings, journal)
	}
	for _, sibling := range siblings {
		if siblingInfo, err := os.Stat(sibling); err == nil {
			size += siblingInfo.Size()
			mtime = max(mtime, siblingInfo.ModTime().UnixNano())
		}
	}
	return fakeSnapshotInfo{fSize: size, fMtime: mtime}
}

func commandCodeEffectiveInfo(path string, info os.FileInfo) os.FileInfo {
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	metaPath := strings.TrimSuffix(path, ".jsonl") + ".meta.json"
	if metaInfo, err := os.Stat(metaPath); err == nil {
		size += metaInfo.Size()
		if metaMtime := metaInfo.ModTime().UnixNano(); metaMtime > mtime {
			mtime = metaMtime
		}
	}
	return fakeSnapshotInfo{fSize: size, fMtime: mtime}
}

func codebuffEffectiveStat(path string, info os.FileInfo) (int64, int64) {
	dir := filepath.Dir(path)
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	for _, name := range parser.CodebuffCompanionFilenames {
		companion := filepath.Join(dir, name)
		if ci, err := os.Stat(companion); err == nil {
			size += ci.Size()
			if ts := ci.ModTime().UnixNano(); ts > mtime {
				mtime = ts
			}
		}
	}
	return size, mtime
}

// TranscriptStat returns the size and modification time sync stores for a
// local transcript, including companions that contribute to its fingerprint.
func TranscriptStat(agent parser.AgentType, path string, info os.FileInfo) (size, mtime int64, err error) {
	if usesCompositeSidecarFreshness(agent, path) {
		return parser.ClaudeLayoutCompositeFileInfo(path)
	}
	size, mtime = info.Size(), info.ModTime().UnixNano()
	switch agent {
	case parser.AgentCodex:
		mtime = parser.CodexEffectiveMtime(path, mtime)
	case parser.AgentCowork:
		mtime = parser.CoworkSessionMtime(path, mtime)
	case parser.AgentRooCode:
		size, mtime = roocodeEffectiveStat(path, info)
	case parser.AgentCline:
		size, mtime = clineEffectiveStat(path, info)
	case parser.AgentKiloLegacy:
		size, mtime = kiloLegacyEffectiveStat(path, info)
	case parser.AgentCodebuff, parser.AgentFreebuff:
		size, mtime = codebuffEffectiveStat(path, info)
	case parser.AgentCopilot:
		size, mtime = parser.CopilotCompositeFileStat(path, info)
	case parser.AgentVSCopilot:
		return parser.VisualStudioCopilotTraceFingerprintStrict(path)
	case parser.AgentReasonix:
		size, mtime = parser.ReasonixSourceStat(path, info)
	case parser.AgentVibe:
		return transcriptInfo(vibeEffectiveInfo(path, info), nil)
	case parser.AgentCommandCode:
		return transcriptInfo(commandCodeEffectiveInfo(path, info), nil)
	case parser.AgentAntigravityCLI:
		return transcriptInfo(parser.AntigravityCLIFileInfo(path))
	case parser.AgentAntigravity:
		return transcriptInfo(parser.AntigravityFileInfo(path))
	default:
		// Other agents use the transcript's own size and modification time.
	}
	return size, mtime, nil
}

func transcriptInfo(info os.FileInfo, err error) (int64, int64, error) {
	if err != nil {
		return 0, 0, err
	}
	return info.Size(), info.ModTime().UnixNano(), nil
}
