package pi

import (
	"testing"

	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

func TestProviderFuzzSeedsReachParser(t *testing.T) {
	fuzztest.CheckSeeds(t, fuzzDirectAPI, fuzzOMO, fuzzOMP, fuzzPi, fuzzPiRoam, fuzzPrimeAgent, fuzzStepCode)
}
