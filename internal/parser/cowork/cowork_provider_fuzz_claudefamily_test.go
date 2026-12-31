package cowork

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

const coworkFuzzSessionDir = "org/ws/local_50000000-0000-4000-8000-000000000001"

const coworkFuzzCLISessionID = "c0000000-0000-4000-8000-000000000001"

// Cowork finds a transcript only through its local_<uuid>.json
// metadata file, whose cliSessionId names the transcript.
var fuzzCowork = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCowork,
	Path: coworkFuzzSessionDir + "/.claude/projects/-sessions-demo/" +
		coworkFuzzCLISessionID + ".jsonl",
	Companions: map[string]string{
		coworkFuzzSessionDir + ".json": `{"sessionId":"local_50000000-0000-4000-8000-000000000001",` +
			`"cliSessionId":"` + coworkFuzzCLISessionID + `","title":"Demo session",` +
			`"userSelectedFolders":["/home/user/code/app"]}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "claude/valid_session.jsonl", Want: "Fix the login bug"},
		{File: "claude/tool_call_pending.jsonl", Want: "Read auth.ts"},
	},
}

func FuzzProviderCowork(f *testing.F) { fuzztest.Run(f, fuzzCowork) }
