package artifact

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestModelSourceRejectedAtImport(t *testing.T) {
	message := db.Message{Ordinal: 0, Role: "assistant", Content: "answer", Model: "m", ModelSource: "bogus"}
	packet, err := encodeSessionPushData(t.Context(), "source", db.Session{ID: "sample", Agent: "claude", Machine: "source", MessageCount: 1}, db.ArtifactExportData{Messages: []db.Message{message}})
	require.NoError(t, err)
	_, _, err = DecodeSessionPush(packet)
	require.ErrorContains(t, err, "invalid model_source")
}

func TestModelSourceRequiresSegmentV7(t *testing.T) {
	_, err := decodeSegment([]byte(`{"v":6,"ordinal":0,"role":"assistant","model":"m","model_source":"entry"}`))
	require.ErrorContains(t, err, "requires segment v7")
}
