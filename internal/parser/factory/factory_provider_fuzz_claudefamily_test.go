package factory

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// The settings.json sidecar stays fixed so the aggregate usage path runs
// against every fuzzed transcript.
var fuzzFactory = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentFactory,
	Path:       "-home-user-code-app/" + fuzztest.SessionID + ".jsonl",
	Companions: map[string]string{
		"-home-user-code-app/" + fuzztest.SessionID + factorySettingsSuffix: `{"model":"claude-fable-5","providerLock":"anthropic","tokenUsage":{"inputTokens":10,"outputTokens":5}}`,
	},
	Seeds: []fuzztest.Seed{
		{
			File: "factory/-home-dev-workspace-demo-app/0f9c1c2e-6f7d-4b3a-9c2e-1a2b3c4d5e6f.jsonl",
			Want: "Add exponential backoff to fetchWithRetry",
		},
	},
}

func FuzzProviderFactory(f *testing.F) { fuzztest.Run(f, fuzzFactory) }
