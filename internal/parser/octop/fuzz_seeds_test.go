package octop

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
	"go.kenn.io/agentsview/internal/parsertest/octopfixture"
)

var fuzzOctop = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOctop,
	Place:      placeFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "octop/user_text.json", Want: "List the project files"},
		{File: "octop/assistant_tool_call.json", Want: "Checking the files now."},
	},
}

func FuzzProviderOctop(f *testing.F) { fuzztest.Run(f, fuzzOctop) }

func TestProviderFuzzSeedsReachParser(t *testing.T) {
	fuzztest.CheckSeeds(t, fuzzOctop)
}

// placeFuzzInput stores the input as a user, an assistant, and a tool row.
func placeFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := octopfixture.Create(t, root)
	db.AddThread(t, "thr_fuzz", "Fuzz thread")
	for i, role := range []string{"human", "ai", "tool"} {
		db.AddMessage(t, "thr_fuzz", "", role, string(data), i)
	}
}
