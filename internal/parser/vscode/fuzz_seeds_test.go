package vscode

import (
	"testing"

	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

func TestProviderFuzzSeedsReachParser(t *testing.T) {
	fuzztest.CheckSeeds(t, fuzzVSCodeCopilot)
}
