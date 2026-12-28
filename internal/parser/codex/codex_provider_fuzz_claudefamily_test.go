package codex

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
	"go.kenn.io/agentsview/internal/zstdframe"
)

const codexCloudFuzzMirrorPath = "account-key/thread-a.jsonl.zstd"

var fuzzTraeX = fuzztest.Target{
	NewFactory: NewTraeXProviderFactory,
	Agent:      parser.AgentTraeX,
	Path:       CodexRollout,
	Seeds: []fuzztest.Seed{
		{File: "traex/history_mutation_session.jsonl", Want: "Inspect the parser."},
		{File: "traex/rollout_subagent.jsonl", Want: "Explore the parser package."},
	},
}

var fuzzAugureCode = fuzztest.Target{
	NewFactory: NewAugureCodeProviderFactory,
	Agent:      parser.AgentAugureCode,
	Path:       CodexRollout,
	Seeds: []fuzztest.Seed{
		{File: "augure/rollout_session.jsonl", Want: "Summarize the provider facade."},
		{File: "codex/function_calls.jsonl", Want: "Run the tests"},
	},
}

var fuzzInterpreter = fuzztest.Target{
	NewFactory: NewOpenInterpreterProviderFactory,
	Agent:      parser.AgentInterpreter,
	Path:       CodexRollout,
	Seeds: []fuzztest.Seed{
		{File: "openinterpreter/rollout_session.jsonl", Want: "List the notes directory."},
		{File: "codex/standard_session.jsonl", Want: "Add rate limiting"},
	},
}

// Codex cloud mirrors are JSON lines inside zstd frames. Compressing
// the input here keeps the fuzzer on the record parser instead of the
// zstd decoder.
var fuzzCodexCloud = fuzztest.Target{
	NewFactory: NewCodexCloudProviderFactory,
	Agent:      parser.AgentCodexCloud,
	Place: func(t *testing.T, root string, data []byte) {
		t.Helper()
		frame, err := zstdframe.EncodeFrame(data)
		require.NoError(t, err)
		fuzztest.WriteFile(t,
			filepath.Join(root, filepath.FromSlash(codexCloudFuzzMirrorPath)), frame)
	},
	Seeds: []fuzztest.Seed{
		{File: "codex-cloud/thread_session.jsonl", Want: "Make the integration tests pass"},
	},
}

func FuzzProviderTraeX(f *testing.F) { fuzztest.Run(f, fuzzTraeX) }

func FuzzProviderAugureCode(f *testing.F) { fuzztest.Run(f, fuzzAugureCode) }

func FuzzProviderOpenInterpreter(f *testing.F) { fuzztest.Run(f, fuzzInterpreter) }

func FuzzProviderCodexCloud(f *testing.F) { fuzztest.Run(f, fuzzCodexCloud) }
