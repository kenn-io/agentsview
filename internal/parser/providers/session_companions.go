package providers

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codebuddy"
	"go.kenn.io/agentsview/internal/parser/cortex"
)

// SessionCompanionFiles returns the files next to storedPath that hold the
// conversation of the same session. Some agents store the prompts and replies
// apart from the file that identifies the session, so deleting only storedPath
// would leave the text behind. Files that belong to other sessions, such as a
// workspace index or a Cline teammate transcript, are not included. The
// returned files may not exist. It fails when a directory that can hold such
// files cannot be read, so that a caller does not take them for deleted.
func SessionCompanionFiles(agent parser.AgentType, storedPath string) ([]string, error) {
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
	case agent == parser.AgentRooCode && name == "history_item.json",
		agent == parser.AgentKiloLegacy && name == "task_metadata.json":
		return beside("ui_messages.json", "api_conversation_history.json"), nil
	case agent == parser.AgentCline && name == filepath.Base(dir)+".json":
		return beside(filepath.Base(dir) + ".messages.json"), nil
	case agent == parser.AgentCortex && filepath.Ext(name) == ".json":
		return []string{cortex.HistoryCompanionPath(storedPath)}, nil
	case agent == parser.AgentGrok && name == "summary.json":
		// updates.jsonl is the full stream; the others are derived from it.
		checkpoints, err := jsonFilesIn(filepath.Join(dir, "compaction_checkpoints"))
		return append(
			beside("chat_history.jsonl", "updates.jsonl", "prompt_context.json"), checkpoints...,
		), err
	case agent == parser.AgentGrok && parser.IsGrokAgentHostSourcePath(storedPath):
		// Grok CLI 2.x gives each session a database of its own.
		return beside("session.sqlite-wal", "session.sqlite-shm", "session.sqlite"), nil
	case agent == parser.AgentCodeBuddy && codebuddy.IsCodeBuddySourcePath("", storedPath):
		return jsonFilesIn(filepath.Join(dir, "messages"))
	}
	return nil, nil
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
