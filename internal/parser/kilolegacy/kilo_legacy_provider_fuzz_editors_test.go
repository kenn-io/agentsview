package kilolegacy

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzKiloLegacy = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentKiloLegacy,
	Path:       "tasks/" + fuzztest.SessionID + "/ui_messages.json",
	Companions: map[string]string{
		"tasks/" + fuzztest.SessionID + "/task_metadata.json":            `{"files_in_context":[]}`,
		"tasks/" + fuzztest.SessionID + "/api_conversation_history.json": `[]`,
	},
	Seeds: []fuzztest.Seed{
		{File: "kilo-legacy/ui_messages.json", Want: "Review the new parser implementation"},
	},
}

func FuzzProviderKiloLegacy(f *testing.F) { fuzztest.Run(f, fuzzKiloLegacy) }
