package vscode

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzVSCodeCopilot = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentVSCodeCopilot,
	Path:       "workspaceStorage/abc123/chatSessions/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "vscode-copilot/basic.jsonl", Want: "Cap the backoff at thirty seconds"},
		{File: "vscode-copilot/tools.jsonl", Want: "Read test.txt and run its command."},
	},
}

func FuzzProviderVSCodeCopilot(f *testing.F) { fuzztest.Run(f, fuzzVSCodeCopilot) }
