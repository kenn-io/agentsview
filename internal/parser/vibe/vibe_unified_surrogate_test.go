package vibe

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

func TestVibeUnifiedJournalRejectsDamagedEntryID(t *testing.T) {
	t.Parallel()
	var state vibeUnifiedReplay
	rec := vibeUnifiedJournalRecord{
		Type:    "projection_delta",
		Payload: jsontext.Value(`{"delta":[{"op":"remove_entry","id":"entry-\ud83d"}]}`),
	}
	err := applyVibeUnifiedJournalRecord(rec, &state)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}

func TestVibeLegacyRejectsDamagedToolCallIDs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "messages.jsonl")
	raw := `{"role":"user","content":"Hi"}` + "\n" +
		`{"role":"assistant","content":"","tool_calls":[{"id":"call-\ud83d","function":{"name":"read","arguments":"{}"}}]}` + "\n" +
		`{"role":"tool","tool_call_id":"call-\ud83e","content":"wrong"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, err := parseVibeResultFile(t.Context(), path, parser.FileInfo{Path: path})
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
