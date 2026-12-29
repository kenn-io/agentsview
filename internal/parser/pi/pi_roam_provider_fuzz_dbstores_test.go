package pi

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
	"go.kenn.io/agentsview/internal/parsertest/piroamfixture"
)

var fuzzPiRoam = fuzztest.Target{
	NewFactory: NewPiRoamProviderFactory,
	Agent:      parser.AgentPiRoam,
	Place:      placePiRoamFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "pi-roam/input.json", Want: "Count the apples"},
		{File: "pi-roam/assistant.json", Want: "There are two apples."},
	},
}

func FuzzProviderPiRoam(f *testing.F) { fuzztest.Run(f, fuzzPiRoam) }

// placePiRoamFuzzInput stores the input as an entry's record.
func placePiRoamFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenDB(t, filepath.Join(root, "default", "workers", "fuzz", piRoamDBName), piroamfixture.Schema)
	piroamfixture.InsertEntry(t, db, 7, 1, string(data))
	require.NoError(t, db.Close())
}
