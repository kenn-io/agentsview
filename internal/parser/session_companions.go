package parser

import (
	"os"
	"path/filepath"
)

// SessionCompanionFiles returns the files next to storedPath that hold the
// conversation of the same session. Some agents store the prompts and replies
// apart from the file that identifies the session, so deleting only storedPath
// would leave the text behind. Files that belong to other sessions, such as a
// workspace index or a Cline teammate transcript, are not included. The
// returned files may not exist.
func SessionCompanionFiles(agent AgentType, storedPath string) []string {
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
		return beside("ui_messages.json", "api_conversation_history.json")
	case agent == AgentCline && name == filepath.Base(dir)+".json":
		return beside(filepath.Base(dir) + ".messages.json")
	case agent == AgentCortex && filepath.Ext(name) == ".json":
		return []string{cortexHistoryCompanionPath(storedPath)}
	case agent == AgentGrok && name == "summary.json":
		// updates.jsonl is the full stream; the others are derived from it.
		return append(
			beside("chat_history.jsonl", "updates.jsonl", "prompt_context.json"),
			jsonFilesIn(filepath.Join(dir, "compaction_checkpoints"))...,
		)
	case agent == AgentCodeBuddy && isCodeBuddySourcePath("", storedPath):
		return jsonFilesIn(filepath.Join(dir, "messages"))
	}
	return nil
}

func jsonFilesIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths
}
