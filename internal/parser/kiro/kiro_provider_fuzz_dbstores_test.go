package kiro

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzKiro = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentKiro,
	Place:      placeKiroFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "kiro_sqlite/standard_payload.json", Want: "Build the Kiro parser"},
		{File: "kiro_sqlite/overlap_payload.json", Want: "Current store should win"},
	},
}

var fuzzKiroIDE = fuzztest.Target{
	NewFactory: NewKiroIDEProviderFactory,
	Agent:      parser.AgentKiroIDE,
	Place:      placeKiroIDEFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "kiro-ide/old_format.chat", Want: "Rename the config loader"},
		{File: "kiro-ide/new_format.json", Want: "Add pagination to the list endpoint"},
	},
}

func FuzzProviderKiro(f *testing.F) { fuzztest.Run(f, fuzzKiro) }

func FuzzProviderKiroIDE(f *testing.F) { fuzztest.Run(f, fuzzKiroIDE) }

// placeKiroFuzzInput stores the input as conversations_v2.value in Kiro
// CLI's data.sqlite3. The JSONL session layouts Kiro also reads are not
// covered by this target.
func placeKiroFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, kiroSQLiteDBName), kiroSQLiteSchema)
	seedKiroSQLiteSession(t, db, "/home/user/code/kiro-app", "fuzz-session",
		string(data), 1_779_012_000_000, 1_779_012_030_000)
	require.NoError(t, db.Close())
}

// placeKiroIDEFuzzInput writes the input in both Kiro IDE layouts: an old
// <workspace-hash>/<file-hash>.chat file and a new
// workspace-sessions/<workspace>/<session>.json file. The provider picks the
// parser by extension, so one input exercises both.
func placeKiroIDEFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	fuzztest.WriteFile(t, filepath.Join(root,
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.chat"), data)
	fuzztest.WriteFile(t, filepath.Join(root,
		"workspace-sessions", "encoded-workspace", "0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.json"), data)
}
