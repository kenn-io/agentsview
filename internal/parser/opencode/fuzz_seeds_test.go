package opencode

import (
	"testing"

	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

func TestProviderFuzzSeedsReachParser(t *testing.T) {
	fuzztest.CheckSeeds(t, fuzzKilo, fuzzMiMoCode, fuzzOpenCode)
}
