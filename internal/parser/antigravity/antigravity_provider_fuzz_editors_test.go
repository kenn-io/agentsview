package antigravity

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

var fuzzAntigravity = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentAntigravity,
	Place:      placeAntigravityIDEFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "antigravity/assistant_reply.pb", Want: "The retry loop now backs off exponentially."},
		{File: "antigravity/tool_call.pb", Want: "I will read the file for you"},
	},
}

var fuzzAntigravityCLI = fuzztest.Target{
	NewFactory: NewAntigravityCLIProviderFactory,
	Agent:      parser.AgentAntigravityCLI,
	Place:      placeAntigravityCLIFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "antigravity-cli/user_prompt.pb", Want: "Summarize the open pull requests for this repo."},
		{File: "antigravity-cli/user_request_envelope.pb", Want: "What does the sync engine do on conflict?"},
	},
}

// placeAntigravityIDEFuzzInput writes an Antigravity IDE conversation
// database with a fixed user step and the fuzz input as the step_payload of
// the assistant step that follows it. step_payload is the protobuf the
// parser walks; the rest of the row is schema bookkeeping.
func placeAntigravityIDEFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	dir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	db := fuzztest.OpenSQLiteFile(t, filepath.Join(dir, fuzztest.SessionID+".db"))
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		0, 14, agTestUserStep(1779000000, "Add retries to the push loop"))
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		1, 15, data)
}

// placeAntigravityCLIFuzzInput writes an Antigravity CLI conversation
// database whose only step is a user step carrying the fuzz input as its
// step_payload. With no history or brain transcript the CLI parser selects
// the SQLite steps, so the payload is what it decodes.
func placeAntigravityCLIFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	dir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	db := fuzztest.OpenSQLiteFile(t, filepath.Join(dir, fuzztest.SessionID+".db"))
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		0, 14, data)
}

func FuzzProviderAntigravity(f *testing.F) { fuzztest.Run(f, fuzzAntigravity) }

func FuzzProviderAntigravityCLI(f *testing.F) { fuzztest.Run(f, fuzzAntigravityCLI) }
