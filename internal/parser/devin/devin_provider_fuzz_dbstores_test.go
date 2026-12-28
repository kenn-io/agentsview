package devin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzDevin = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentDevin,
	Place:      placeDevinFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "devin/transcript.json", Want: "Fix the login bug"},
		{File: "devin/user_only.json", Want: "Summarize the README"},
	},
}

func FuzzProviderDevin(f *testing.F) { fuzztest.Run(f, fuzzDevin) }

// placeDevinFuzzInput registers one session in cli/sessions.db and writes
// the input as its transcript file, which Devin prefers over the database's
// message_nodes rows.
func placeDevinFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	const sessionID = "session-fuzz"
	cliDir := filepath.Join(root, "cli")
	dbPath := filepath.Join(cliDir, devinDBFilename)
	require.NoError(t, os.MkdirAll(cliDir, 0o755))
	initDevinTestDB(t, dbPath)
	execDevinTestSQL(t, dbPath, devinSyntheticSessionsSchema)
	execDevinTestSQL(t, dbPath, devinSyntheticMessageNodesSchema)
	insertDevinSessionRow(t, dbPath, devinSessionRow{
		ID:               sessionID,
		Title:            "Fuzz session",
		WorkingDirectory: "/home/user/code/app",
		CreatedAt:        new(int64(1_704_103_199)),
		LastActivityAt:   new(int64(1_704_103_265)),
	})
	fuzztest.WriteFile(t, filepath.Join(cliDir, "transcripts", sessionID+".json"), data)
}
