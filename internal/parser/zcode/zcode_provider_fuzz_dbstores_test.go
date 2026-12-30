package zcode

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzZCode = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentZCode,
	Place:      placeZCodeFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "zcode/text_part.json", Want: "Fix the login bug."},
		{File: "zcode/tool_use_part.json", Want: "internal/auth/session.go"},
	},
}

func FuzzProviderZCode(f *testing.F) { fuzztest.Run(f, fuzzZCode) }

// placeZCodeFuzzInput stores the input as part.data under a user message
// and an assistant message.
func placeZCodeFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, "db", zcodeDBName), zcodeTestSchema)
	fixture := &zcodeTestFixture{database: db}
	fixture.insertSession(t, "session-fuzz", "/home/user/code/app", "Fuzz session",
		"2026-07-06T13:00:01Z", "2026-07-06T13:05:00Z", "", "")
	fixture.insertMessage(t, "msg-1", "session-fuzz", "2026-07-06T13:00:01Z", `{"role":"user"}`)
	fixture.insertPart(t, "part-1", "msg-1", "session-fuzz", string(data))
	fixture.insertMessage(t, "msg-2", "session-fuzz", "2026-07-06T13:00:02Z",
		`{"role":"assistant","model":{"modelID":"claude-sonnet-4-6"}}`)
	fixture.insertPart(t, "part-2", "msg-2", "session-fuzz", string(data))
	require.NoError(t, db.Close())
}
