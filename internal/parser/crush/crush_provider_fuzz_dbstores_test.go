package crush

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCrush = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCrush,
	Place:      placeCrushFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "crush/user_parts.json", Want: "Review the auth flow please."},
		{File: "crush/tool_parts.json", Want: "Reading the handler now."},
	},
}

func FuzzProviderCrush(f *testing.F) { fuzztest.Run(f, fuzzCrush) }

// placeCrushFuzzInput stores the input as messages.parts for a user, an
// assistant, and a tool row; Crush interprets parts by role.
func placeCrushFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	const created = int64(1_789_093_626)
	db := fuzztest.OpenDB(t, filepath.Join(root, parser.CrushDBName), crushTestSchema)
	fixture := &crushTestFixture{database: db}
	fixture.insertSession(t, "sess-fuzz", "Fuzz session", "", created, created+120, 100, 20, 0.01)
	fixture.insertMessage(t, "msg-user", "sess-fuzz", "user", string(data), created, "", "")
	fixture.insertMessage(t, "msg-assistant", "sess-fuzz", "assistant", string(data),
		created+1, "glm-5.3-flash", "hyper")
	fixture.insertMessage(t, "msg-tool", "sess-fuzz", "tool", string(data), created+2, "", "")
	require.NoError(t, db.Close())
}
