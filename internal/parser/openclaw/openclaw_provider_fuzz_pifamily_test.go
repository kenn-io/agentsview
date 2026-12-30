package openclaw

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// OpenClaw reads both its legacy JSONL files and its SQLite store, so the
// input feeds both: as one agent's JSONL transcript and as another
// agent's transcript_events rows, one row per line.
var fuzzOpenClaw = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOpenClaw,
	Place:      placeOpenClawFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "openclaw/session.jsonl", Want: "List the files in the app directory"},
		{File: "pi/session.jsonl", Want: "Fix the login bug"},
	},
}

var fuzzQClaw = fuzztest.Target{
	NewFactory: NewQClawProviderFactory,
	Agent:      parser.AgentQClaw,
	Path:       "main/sessions/2a3b4c5d-6e7f-4801-9a2b-3c4d5e6f7a8b.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "qclaw/session.jsonl", Want: "Show me the hosts file"},
		{File: "pi/session.jsonl", Want: "Fix the login bug"},
	},
}

// placeOpenClawFuzzInput writes data as the legacy JSONL transcript of agent
// "main" and, split on newlines, as the transcript_events rows of agent
// "worker"'s SQLite store.
func placeOpenClawFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	fuzztest.WriteFile(t,
		filepath.Join(root, "main", "sessions", "7b1c2d3e-4f50-4a6b-8c7d-9e0f1a2b3c4d.jsonl"),
		data)
	dbPath := openClawSQLiteDBPath(root, "worker")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db := fuzztest.OpenSQLiteFile(t, dbPath)
	defer db.Close()
	// Same table the OpenClaw SQLite store and createOpenClawSQLiteFixture use.
	_, err := db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	require.NoError(t, err)
	seq := 0
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
			"7b1c2d3e-4f50-4a6b-8c7d-9e0f1a2b3c4d", seq, string(line), 1_700_000_000_000+seq,
		)
		require.NoError(t, err)
		seq++
	}
}

func FuzzProviderOpenClaw(f *testing.F) { fuzztest.Run(f, fuzzOpenClaw) }

func FuzzProviderQClaw(f *testing.F) { fuzztest.Run(f, fuzzQClaw) }
