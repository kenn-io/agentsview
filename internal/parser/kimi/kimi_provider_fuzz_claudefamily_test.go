package kimi

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

const kimiFuzzWorkspaceDir = "wd_app_057f5c09ee3f"

var fuzzKimi = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentKimi,
	Path:       kimiFuzzWorkspaceDir + "/session_" + fuzztest.SessionID + "/agents/main/wire.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "kimi/wire_session.jsonl", Want: "List the Go files in this module"},
		{File: "kimi-work/wire_session.jsonl", Want: "Summarize the meeting notes file"},
	},
}

// Kimi Work only reads conv-* session directories.
var fuzzKimiWork = fuzztest.Target{
	NewFactory: NewKimiWorkProviderFactory,
	Agent:      parser.AgentKimiWork,
	Path:       kimiFuzzWorkspaceDir + "/conv-" + fuzztest.SessionID + "/agents/main/wire.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "kimi-work/wire_session.jsonl", Want: "Summarize the meeting notes file"},
		{File: "kimi/wire_session.jsonl", Want: "List the Go files in this module"},
	},
}

func FuzzProviderKimi(f *testing.F) { fuzztest.Run(f, fuzzKimi) }

func FuzzProviderKimiWork(f *testing.F) { fuzztest.Run(f, fuzzKimiWork) }
