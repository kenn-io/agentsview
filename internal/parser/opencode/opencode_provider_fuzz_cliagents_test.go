package opencode

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

// OpenCode, Kilo, and MiMoCode share one parser. Their released CLIs
// write SQLite message and part rows; the JSON storage tree is the
// legacy layout. The fuzz input is one assistant part's data column.
var fuzzOpenCode = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOpenCode,
	Place:      placeOpenCodeFamilyFuzzPart("opencode.db"),
	Seeds: []fuzztest.Seed{
		{File: "opencode/part_tool.json", Want: "config/settings.toml"},
		{File: "opencode/part_text.json", Want: "The server listens on port 8080"},
	},
}

var fuzzKilo = fuzztest.Target{
	NewFactory: NewKiloProviderFactory,
	Agent:      parser.AgentKilo,
	Place:      placeOpenCodeFamilyFuzzPart("kilo.db"),
	Seeds: []fuzztest.Seed{
		{File: "opencode/part_tool.json", Want: "config/settings.toml"},
		{File: "opencode/part_text.json", Want: "The server listens on port 8080"},
	},
}

var fuzzMiMoCode = fuzztest.Target{
	NewFactory: NewMiMoCodeProviderFactory,
	Agent:      parser.AgentMiMoCode,
	Place:      placeOpenCodeFamilyFuzzPart("mimocode.db"),
	Seeds: []fuzztest.Seed{
		{File: "opencode/part_tool.json", Want: "config/settings.toml"},
		{File: "opencode/part_text.json", Want: "The server listens on port 8080"},
	},
}

// placeOpenCodeFamilyFuzzPart builds an OpenCode-schema database named
// dbName with one session: a fixed user prompt, then an assistant message
// whose only part's data column holds the fuzz input.
func placeOpenCodeFamilyFuzzPart(dbName string) func(*testing.T, string, []byte) {
	return func(t *testing.T, root string, data []byte) {
		t.Helper()
		_, seeder, db := opencodefixture.NewDBAt(t, filepath.Join(root, dbName))
		seeder.AddProject("prj_fuzz", "/home/user/code/app")
		seeder.AddSession("ses_fuzz", "prj_fuzz", "", "Fuzz session",
			1700000000000, 1700000060000)
		seeder.AddMessage("msg_user", "ses_fuzz", 1700000001000, 1700000001000,
			`{"role":"user","time":{"created":1700000001000}}`)
		seeder.AddPart("prt_user", "msg_user", "ses_fuzz", 1700000001000, 1700000001000,
			`{"type":"text","text":"Which port does the server use?"}`)
		seeder.AddMessage("msg_asst", "ses_fuzz", 1700000002000, 1700000004000,
			`{"role":"assistant","modelID":"big-pickle","providerID":"opencode","time":{"created":1700000002000,"completed":1700000004000},"tokens":{"input":120,"output":30,"reasoning":0,"cache":{"read":0,"write":0}}}`)
		seeder.AddPart("prt_asst", "msg_asst", "ses_fuzz", 1700000002000, 1700000004000,
			string(data))
		require.NoError(t, db.Close())
	}
}

func FuzzProviderOpenCode(f *testing.F) { fuzztest.Run(f, fuzzOpenCode) }

func FuzzProviderKilo(f *testing.F) { fuzztest.Run(f, fuzzKilo) }

func FuzzProviderMiMoCode(f *testing.F) { fuzztest.Run(f, fuzzMiMoCode) }
