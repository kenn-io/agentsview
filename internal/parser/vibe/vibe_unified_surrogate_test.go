package vibe

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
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
