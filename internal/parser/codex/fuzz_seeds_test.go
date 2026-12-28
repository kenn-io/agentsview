package codex

import (
	"testing"

	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

func TestProviderFuzzSeedsReachParser(t *testing.T) {
	fuzztest.CheckSeeds(t, fuzzAugureCode, fuzzCodex, fuzzCodexCloud, fuzzInterpreter, fuzzTraeX)
}
