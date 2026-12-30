package alma

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/almafixture"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzAlma = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentAlma,
	Place: func(t *testing.T, root string, data []byte) {
		t.Helper()
		db := almafixture.Open(t, root)
		db.AddThread(t, almafixture.Thread{ID: "fuzz", Title: "Fuzz thread"})
		// An empty body would select the fixture's own encoding.
		db.AddMessage(t, almafixture.Message{
			ID: "fuzz--m1", ThreadID: "fuzz", Body: " " + string(data),
			Timestamp: "2026-11-12T05:30:00.000Z",
		})
	},
	Seeds: []fuzztest.Seed{
		{File: "alma/user_text.json", Want: "List the open pull requests."},
		{File: "alma/tool_call.json", Want: "Reading the parser now."},
	},
}

func FuzzProviderAlma(f *testing.F) { fuzztest.Run(f, fuzzAlma) }

func TestProviderFuzzSeedsReachParser(t *testing.T) { fuzztest.CheckSeeds(t, fuzzAlma) }
