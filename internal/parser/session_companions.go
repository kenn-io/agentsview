package parser

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// SessionCompanionFiles returns the files next to storedPath that hold the
// conversation of the same session. Some agents store the prompts and replies
// apart from the file that identifies the session, so deleting only storedPath
// would leave the text behind. Files that belong to other sessions, such as a
// workspace index or a Cline teammate transcript, are not included. The
// returned files may not exist. It fails when a directory that can hold such
// files cannot be read, so that a caller does not take them for deleted.
func SessionCompanionFiles(agent AgentType, storedPath string) ([]string, error) {
	dir, name := filepath.Split(storedPath)
	dir = filepath.Clean(dir)
	beside := func(names ...string) []string {
		paths := make([]string, len(names))
		for i, name := range names {
			paths[i] = filepath.Join(dir, name)
		}
		return paths
	}
	switch {
	case agent == AgentRooCode && name == "history_item.json",
		agent == AgentKiloLegacy && name == "task_metadata.json":
		return beside("ui_messages.json", "api_conversation_history.json"), nil
	case agent == AgentCline && name == filepath.Base(dir)+".json":
		return beside(filepath.Base(dir) + ".messages.json"), nil
	case agent == AgentCortex && filepath.Ext(name) == ".json":
		return []string{cortexHistoryCompanionPath(storedPath)}, nil
	case agent == AgentGrok && name == "summary.json":
		// updates.jsonl is the full stream; the others are derived from it.
		checkpoints, err := jsonFilesIn(filepath.Join(dir, "compaction_checkpoints"))
		return append(
			beside("chat_history.jsonl", "updates.jsonl", "prompt_context.json"), checkpoints...,
		), err
	case agent == AgentGrok && IsGrokAgentHostSourcePath(storedPath):
		// Grok CLI 2.x gives each session a database of its own.
		return beside("session.sqlite-wal", "session.sqlite-shm", "session.sqlite"), nil
	case agent == AgentCodeBuddy && isCodeBuddySourcePath("", storedPath):
		return jsonFilesIn(filepath.Join(dir, "messages"))
	}
	return nil, nil
}

// CompanionChangedSince reports the first file of SessionCompanionFiles that
// changed after mtime, the time that sync stored for the session. That time is
// the newest of all files that sync reads, so the copies that it does not read
// are left out here.
func CompanionChangedSince(agent AgentType, storedPath string, mtime int64) (string, error) {
	files, err := SessionCompanionFiles(agent, storedPath)
	if err != nil {
		return "", err
	}
	for _, path := range files {
		name := filepath.Base(path)
		if filepath.Ext(name) == ".sqlite-shm" || filepath.Base(filepath.Dir(path)) == "compaction_checkpoints" ||
			(agent == AgentRooCode && name == "api_conversation_history.json") {
			continue
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if filepath.Ext(name) == ".sqlite-wal" && !SQLiteWALInfoHasFrames(info) {
			continue
		}
		if info.ModTime().UnixNano() > mtime {
			return path, nil
		}
	}
	return "", nil
}

func jsonFilesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Windows reports a plain file in place of dir as a missing path.
		if _, statErr := os.Lstat(dir); errors.Is(statErr, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}
