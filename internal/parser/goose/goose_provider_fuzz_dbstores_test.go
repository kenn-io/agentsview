package goose

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzGoose = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentGoose,
	Place:      placeGooseFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "goose/text_message.json", Want: "Inspect the authentication flow."},
		{File: "goose/tool_turn.json", Want: "Checking the auth package."},
	},
}

func FuzzProviderGoose(f *testing.F) { fuzztest.Run(f, fuzzGoose) }

// placeGooseFuzzInput stores the input as messages.content_json for a user
// row and an assistant row, since Goose reads tool requests and responses
// differently by role.
func placeGooseFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, parser.GooseDBName), gooseTestSchema)
	fixture := &gooseTestFixture{database: db}
	fixture.insertSession(t, "fuzz-session", "Fuzz session", "user", "")
	fixture.insertMessage(t, "fuzz-session", "user", string(data), 1_700_000_000)
	fixture.insertMessage(t, "fuzz-session", "assistant", string(data), 1_700_000_001)
	require.NoError(t, db.Close())
}
