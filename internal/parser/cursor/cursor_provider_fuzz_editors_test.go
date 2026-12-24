package cursor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCursor = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCursor,
	Path:       "fuzz-project/agent-transcripts/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "cursor/tool_use.jsonl", Want: "Fix the failing build in main.go."},
		{File: "cursor/legacy-timestamps.txt", Want: "Inspect the repository."},
	},
}

var fuzzCursorIDE = fuzztest.Target{
	NewFactory: NewCursorIDEProviderFactory,
	Agent:      parser.AgentCursorIDE,
	Place:      placeCursorIDEFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "cursor-ide/user_bubble.json", Want: "Rename the config loader and update its callers."},
		{File: "cursor-ide-object-tool-result.json", Want: "TODO_STATUS_IN_PROGRESS"},
	},
}

// placeCursorIDEFuzzInput writes a Cursor IDE state.vscdb holding one
// composer whose single bubble row is the fuzz input. Bubbles carry the
// transcript text and tool calls; the composer document only lists them.
func placeCursorIDEFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	if data == nil {
		data = []byte{}
	}
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        fuzztest.SessionID,
		name:      "Fuzz composer",
		createdAt: 1779000000000,
		updatedAt: 1779000100000,
		cwd:       "/home/user/code/app",
		bubbles:   []cursorIDETestBubble{{id: "fuzz-bubble", bubbleType: 1, raw: data}},
	}})
	require.NoError(t, os.Rename(dbPath, filepath.Join(root, CursorIDEDBRelPath)))
}

func FuzzProviderCursor(f *testing.F) { fuzztest.Run(f, fuzzCursor) }

func FuzzProviderCursorIDE(f *testing.F) { fuzztest.Run(f, fuzzCursorIDE) }
