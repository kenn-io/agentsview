package zed

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzZed = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentZed,
	Place:      placeZedFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "zed/thread.json", Want: "Generate the record scaffold"},
		{File: "zed/user_only.json", Want: "Explain the failing test"},
	},
}

func FuzzProviderZed(f *testing.F) { fuzztest.Run(f, fuzzZed) }

// placeZedFuzzInput stores the input as threads.data with data_type json.
// Zed also writes zstd-compressed rows; mutated bytes would almost never
// decompress, so the target fuzzes the decoded JSON document.
func placeZedFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	dbPath := filepath.Join(root, filepath.FromSlash(zedThreadsDBRelPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	createZedThreadsDBAt(t, dbPath, []zedTestThread{{
		id:          "0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10",
		summary:     "Fuzz thread",
		createdAt:   "2026-06-08T09:12:41Z",
		updatedAt:   "2026-06-08T09:14:10Z",
		folderPaths: "/home/user/code/app",
		dataType:    "json",
		data:        data,
	}})
}
