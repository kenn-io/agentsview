package parser

// Phase-1 OpenClaw expansion: cold rows (schema 43+ compaction: both payload
// columns NULL, entry projection in navigation_json) must project their FULL
// event content from the sessions/cold/<archive_name> zstd JSONL archives,
// not the bare navigation skeleton.

import (
	"database/sql"
	"fmt"
	"os"

	"github.com/klauspost/compress/zstd"

	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenClawSQLiteColdArchiveEventsProject(t *testing.T) {
	root := t.TempDir()
	dbPath := openClawSQLiteDBPath(root, "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			navigation_json TEXT,
			PRIMARY KEY (session_id, seq)
		);
		CREATE TABLE session_transcript_cold_archives (
			session_id TEXT NOT NULL,
			generation TEXT NOT NULL,
			archive_name TEXT NOT NULL,
			storage TEXT NOT NULL,
			PRIMARY KEY (session_id, archive_name)
		);
	`)
	require.NoError(t, err)

	events := openClawSQLiteFixtureEvents("cold")
	const archiveName = "aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff6666aaaa77778888bbbb"
	for seq, event := range events {
		if seq == 2 {
			nav := `{"entry":{"id":"m2","timestamp":"2026-09-22T10:00:02Z","type":"message"},` +
				`"navigation":{"type":"message","id":"m2"}}`
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd, navigation_json)
				 VALUES (?, ?, NULL, ?, NULL, ?)`,
				"cold", seq, 1_700_000_000_000+seq, nav)
		} else {
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at)
				 VALUES (?, ?, ?, ?)`,
				"cold", seq, event, 1_700_000_000_000+seq)
		}
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO session_transcript_cold_archives(session_id, generation, archive_name, storage)
		 VALUES ('cold', 'gen1', ?, 'file')`, archiveName)
	require.NoError(t, err)

	// The cold archive file: full events for every seq (the compaction moved
	// the transcript here; the DB keeps only navigation projections).
	coldDir := filepath.Join(root, "main", "sessions", "cold")
	require.NoError(t, os.MkdirAll(coldDir, 0o755))
	var blob []byte
	blob = append(blob, []byte(`{"kind":"header","version":1,"sessionId":"cold","generation":"gen1"}`+"\n")...)
	for seq, event := range events {
		blob = append(blob, []byte(fmt.Sprintf(
			`{"kind":"identity","row":{"event_id":"id-%d","seq":%d}}`+"\n", seq, seq))...)
		blob = append(blob, []byte(fmt.Sprintf(
			`{"kind":"event","row":{"seq":%d,"created_at":%d,"event_json":%s}}`+"\n",
			seq, 1_700_000_000_000+seq, mustQuoteJSON(event)))...)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(true))
	require.NoError(t, err)
	compressed := enc.EncodeAll(blob, nil)
	require.NoError(t, enc.Close())
	require.NoError(t, os.WriteFile(
		filepath.Join(coldDir, archiveName+".jsonl.zst"), compressed, 0o600))

	provider, ok := NewProvider(AgentOpenClaw, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fp, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source: sources[0], Fingerprint: fp,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)

	msgs := outcome.Results[0].Result.Messages
	joined := ""
	for _, m := range msgs {
		joined += m.Content + "\n"
	}
	assert.Contains(t, joined, "hello from sqlite", "hot rows project")
	assert.Contains(t, joined, "[Read: /tmp/file]",
		"COLD row: the archived full event content must project, not the bare navigation skeleton")
}

func mustQuoteJSON(s string) string {
	quoted := ""
	for _, r := range s {
		switch r {
		case '"':
			quoted += `\"`
		case '\\':
			quoted += `\\`
		case '\n':
			quoted += `\n`
		default:
			quoted += string(r)
		}
	}
	return `"` + quoted + `"`
}
