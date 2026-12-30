package trae

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzTrae = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentTrae,
	Companions: map[string]string{
		"workspaceStorage/hash/workspace.json": `{"folder":"file:///home/user/code/app"}`,
	},
	Place: placeTraeFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "trae/session.json", Want: "Add pagination to the users endpoint"},
		{File: "trae/two_sessions.json", Want: "Why is the cache cold after restart?"},
	},
}

// placeTraeFuzzInput writes a Trae workspace state.vscdb whose agent
// storage ItemTable value is the fuzz input, beside an unrelated key the
// parser must ignore.
func placeTraeFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	writeTraeDB(t,
		filepath.Join(root, "workspaceStorage", "hash", traeStateDBName),
		string(data), "memento/unrelated-chat-storage")
}

func FuzzProviderTrae(f *testing.F) { fuzztest.Run(f, fuzzTrae) }
