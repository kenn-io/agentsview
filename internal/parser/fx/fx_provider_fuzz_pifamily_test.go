package fx

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzFx = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentFx,
	Path:       "parent-session/events.jsonl",
	Companions: map[string]string{
		"parent-session/session.json": `{"schema_version":4,"id":"parent-session",` +
			`"workspace_root":"/tmp/fx-demo/widget","created_at_ms":1791839193807,` +
			`"updated_at_ms":1791839193807,"provider":"codex","model":"gpt-6.1-sol",` +
			`"title":"Rename widget helper","subagent_child":false}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "fx/parent-session/events.jsonl", Want: "rename helper to buildWidget"},
		{File: "fx/child-session/events.jsonl", Want: "Review widget.go in /tmp/fx-demo/widget read-only"},
	},
}

func FuzzProviderFx(f *testing.F) { fuzztest.Run(f, fuzzFx) }
