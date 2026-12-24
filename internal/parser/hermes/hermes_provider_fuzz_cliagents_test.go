package hermes

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzHermes = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentHermes,
	Path:       "20260403_153620_5a3e2ff1.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "hermes/session_basic.jsonl", Want: "Fix the flaky date parsing test"},
		{File: "hermes/session_tools.jsonl", Want: "cmd/server/main.go"},
	},
}

// Augure Desktop keeps its sessions in a Hermes-schema state.db. The
// fuzz input is the assistant row's tool_calls column, the JSON the
// parser decodes from each message row.
var fuzzAugureDesktop = fuzztest.Target{
	NewFactory: NewAugureDesktopProviderFactory,
	Agent:      parser.AgentAugureDesktop,
	Place:      placeAugureDesktopFuzzToolCalls,
	Seeds: []fuzztest.Seed{
		{File: "augure-desktop/tool_calls_terminal.json", Want: "ls internal/parser"},
		{File: "augure-desktop/tool_calls_read.json", Want: "docs/usage.md"},
	},
}

// placeAugureDesktopFuzzToolCalls builds the Augure Desktop state.db fixture
// and stores the fuzz input as the assistant row's tool_calls JSON.
func placeAugureDesktopFuzzToolCalls(t *testing.T, root string, data []byte) {
	t.Helper()
	stateDB := createAugureDesktopStateDB(t, root)
	db, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(),
		`UPDATE messages SET tool_calls = ? WHERE role = 'assistant'`, string(data))
	require.NoError(t, err)
}

func FuzzProviderHermes(f *testing.F) { fuzztest.Run(f, fuzzHermes) }

func FuzzProviderAugureDesktop(f *testing.F) { fuzztest.Run(f, fuzzAugureDesktop) }
