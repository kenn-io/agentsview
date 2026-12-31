package forge

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzForge = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentForge,
	Place:      placeForgeFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "forge/conversation.json", Want: "Add a retry to the HTTP client."},
		{File: "forge/user_only.json", Want: "Explain the build script."},
	},
}

func FuzzProviderForge(f *testing.F) { fuzztest.Run(f, fuzzForge) }

// placeForgeFuzzInput stores the input as conversations.context, the JSON
// document holding the whole Forge transcript.
func placeForgeFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, ForgeDBFilename), forgeSchema)
	seeder := &ForgeSeeder{db: db, t: t}
	seeder.AddConversation(t.Context(), "conv-fuzz", "Fuzz conversation", 1,
		string(data), "2026-05-02 09:58:15", "2026-05-02 10:00:16", "")
	require.NoError(t, db.Close())
}
