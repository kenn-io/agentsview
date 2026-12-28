package windsurf

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzWindsurf = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentWindsurf,
	Companions: map[string]string{
		"workspaceStorage/workspace-hash/workspace.json": `{"folder":"file:///home/user/code/app"}`,
	},
	Place: placeWindsurfFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "windsurf/requests.json", Want: "How do I add a new provider?"},
		{File: "windsurf/tabs.json", Want: "Why does the watcher test flake?"},
	},
}

// placeWindsurfFuzzInput writes a Windsurf workspace state.vscdb whose
// chat-data ItemTable value is the fuzz input. That value is the JSON
// document holding every chat in the workspace.
func placeWindsurfFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	writeWindsurfStateDB(t,
		filepath.Join(root, "workspaceStorage", "workspace-hash", parser.WindsurfStateDBName),
		string(data))
}

func FuzzProviderWindsurf(f *testing.F) { fuzztest.Run(f, fuzzWindsurf) }
