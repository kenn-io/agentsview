package shelley

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzShelley = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentShelley,
	Place:      placeShelleyFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "shelley/user_llm_data.json", Want: "Add a Shelley parser"},
		{File: "shelley/agent_llm_data.json", Want: "Listing the directory first."},
	},
}

func FuzzProviderShelley(f *testing.F) { fuzztest.Run(f, fuzzShelley) }

// placeShelleyFuzzInput stores the input as messages.llm_data for a user,
// an agent, and a tool row.
func placeShelleyFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, shelleyDBName), shelleySchema)
	seedShelleyConversation(t, db, "cFUZZ1", "Fuzz conversation",
		"/home/user/code/app", "claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", "2026-06-15T10:05:00Z")
	seedShelleyMessage(t, db, "cFUZZ1", 1, 1, "user", string(data), "", "", "2026-06-15T10:00:00Z")
	seedShelleyMessage(t, db, "cFUZZ1", 2, 1, "agent", string(data), "", "", "2026-06-15T10:00:05Z")
	seedShelleyMessage(t, db, "cFUZZ1", 3, 1, "tool", string(data), "", "", "2026-06-15T10:00:06Z")
	require.NoError(t, db.Close())
}
