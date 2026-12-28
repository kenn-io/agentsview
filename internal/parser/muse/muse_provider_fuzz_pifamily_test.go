package muse

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// Muse keeps only records whose stream ID names the session directory,
// so the subagent log is not a usable seed at this path.
var fuzzMuse = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentMuse,
	Path:       "2026/09/10/0199a1b2-6c3d-7e4f-8a5b-000000000001/session.jsonl",
	Seeds: []fuzztest.Seed{{
		File: "muse/sessions/2026/09/10/0199a1b2-6c3d-7e4f-8a5b-000000000001/session.jsonl",
		Want: "Fix the failing login test",
	}},
}

// Muse Personal reads agent-<uuid>/sessions/<uuid>.jsonl, and the
// header's session_id must match the file name.
var fuzzMusePersonal = fuzztest.Target{
	NewFactory: NewMusePersonalProviderFactory,
	Agent:      parser.AgentMusePersonal,
	Path:       "agent-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee/sessions/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee.jsonl",
	Seeds: []fuzztest.Seed{{
		File: "muse_personal/agent-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee/sessions/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee.jsonl",
		Want: "Synthetic daily check complete",
	}},
}

func FuzzProviderMuse(f *testing.F) { fuzztest.Run(f, fuzzMuse) }

func FuzzProviderMusePersonal(f *testing.F) { fuzztest.Run(f, fuzzMusePersonal) }
