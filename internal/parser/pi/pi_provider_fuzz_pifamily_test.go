package pi

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

const providerFuzzPiSessionFile = "2025-01-01T10-00-00-000Z_0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.jsonl"

var providerFuzzPiSeeds = []fuzztest.Seed{
	{File: "pi/session.jsonl", Want: "Fix the login bug"},
}

// Pi, OMO, StepCode, and Direct API accept transcripts at any depth.
var fuzzPi = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentPi,
	Path:       "--home-user-code-app--/" + providerFuzzPiSessionFile,
	Seeds:      providerFuzzPiSeeds,
}

var fuzzOMO = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOMO,
	Path:       "--home-user-code-app--/" + providerFuzzPiSessionFile,
	Seeds:      providerFuzzPiSeeds,
}

var fuzzStepCode = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentStepCode,
	Path:       "--home-user-code-app--/" + providerFuzzPiSessionFile,
	Seeds:      providerFuzzPiSeeds,
}

var fuzzDirectAPI = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentDirectAPI,
	Path:       "--home-user-code-app--/" + providerFuzzPiSessionFile,
	Seeds:      providerFuzzPiSeeds,
}

// OMP requires at least one project directory level.
var fuzzOMP = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOMP,
	Path:       "--home-user-code-app--/0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.jsonl",
	Seeds:      providerFuzzPiSeeds,
}

// Prime Agent keeps sessions flat under its root.
var fuzzPrimeAgent = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentPrimeAgent,
	Path:       "0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.jsonl",
	Seeds:      providerFuzzPiSeeds,
}

func FuzzProviderPi(f *testing.F) { fuzztest.Run(f, fuzzPi) }

func FuzzProviderPrimeAgent(f *testing.F) { fuzztest.Run(f, fuzzPrimeAgent) }

func FuzzProviderOMP(f *testing.F) { fuzztest.Run(f, fuzzOMP) }

func FuzzProviderOMO(f *testing.F) { fuzztest.Run(f, fuzzOMO) }

func FuzzProviderStepCode(f *testing.F) { fuzztest.Run(f, fuzzStepCode) }

func FuzzProviderDirectAPI(f *testing.F) { fuzztest.Run(f, fuzzDirectAPI) }
