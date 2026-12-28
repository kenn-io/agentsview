package warp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzWarp = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentWarp,
	Place:      placeWarpFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "warp/conversation_data.json", Want: "[Bash]"},
		{File: "warp/read_only.json", Want: "[Read]"},
	},
}

func FuzzProviderWarp(f *testing.F) { fuzztest.Run(f, fuzzWarp) }

// placeWarpFuzzInput stores the input as agent_conversations.
// conversation_data. Warp keeps only the user's query text per exchange;
// conversation_data is the JSON from which the parser synthesizes the
// assistant's tool calls and token totals. One fixed exchange carries the
// query so the conversation yields a session.
func placeWarpFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, WarpDBFilename), warpSchema)
	seeder := &WarpSeeder{db: db, t: t}
	seeder.AddConversation(t.Context(), "conv-fuzz", string(data), "2026-04-07 10:00:00")
	seeder.AddExchange(t.Context(), "ex-001", "conv-fuzz", "2026-04-07 09:50:00.000000",
		`[{"Query":{"text":"Check the deploy script","context":[]}}]`,
		"/home/user/code/app", `"Completed"`, "auto-genius")
	require.NoError(t, db.Close())
}
