package codex

import (
	"bytes"
	"os"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// CodexEndsWithCompaction reports whether the last conversation record in a
// Codex rollout is a compaction. Codex runs the SessionStart hook for a manual
// compaction only when the next turn starts, so a session closed before then
// resumes as "resume" with nothing yet said about the compaction.
func CodexEndsWithCompaction(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	r := parser.ClaudeBackwardReader{F: f, Pos: info.Size()}
	for {
		line, _, ok, err := r.Prev()
		if err != nil || !ok {
			return false, err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		switch gjson.GetBytes(line, "type").Str {
		case codexTypeCompacted:
			return true, nil
		// Bookkeeping Codex writes around turns, including the resumed turn
		// that is starting when the hook runs.
		case codexTypeEventMsg, parser.CodexTypeTurnContext, codexTypeTokenUsageRecord, "world_state":
		default:
			return false, nil
		}
	}
}
