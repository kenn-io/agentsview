package artifact

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestModelSourceArtifactSegments(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		touch        bool
		version      string
	}{
		{"legacy", "", false, `"v":4`},
		{"source", "entry", false, `"v":7`},
		{"source and repository", "turn", true, `"v":7`},
		{"repository", "", true, `"v":6`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := db.Message{Ordinal: 0, Role: "assistant", Content: "answer", Model: "model-a", ModelSource: tc.source}
			if tc.touch {
				message.ToolCalls = []db.ToolCall{{RepositoryTouches: []export.ProjectReference{{DisplayLabel: "app"}}}}
			}
			data, err := encodeSegment([]db.Message{message})
			require.NoError(t, err)
			assert.Contains(t, string(data), tc.version)
			decoded, err := decodeSegment(data)
			require.NoError(t, err)
			require.Len(t, decoded, 1)
			assert.Equal(t, tc.source, decoded[0].ModelSource)
		})
	}
	old, err := decodeSegment([]byte("{\"ordinal\":0,\"role\":\"assistant\",\"model\":\"model-a\",\"v\":6}\n"))
	require.NoError(t, err)
	require.Len(t, old, 1)
	assert.Empty(t, old[0].ModelSource)
}

func TestModelSourceRejectedAtImport(t *testing.T) {
	for _, tc := range []struct{ role, model, source string }{
		{"assistant", "m", "bogus"}, {"user", "m", "entry"}, {"assistant", "", "turn"},
	} {
		t.Run(tc.role+tc.model+tc.source, func(t *testing.T) {
			message := db.Message{Ordinal: 0, Role: tc.role, Content: "answer", Model: tc.model, ModelSource: tc.source}
			packet, err := encodeSessionPushData(t.Context(), "source", db.Session{ID: "sample", Agent: "claude", Machine: "source", MessageCount: 1}, db.ArtifactExportData{Messages: []db.Message{message}})
			require.NoError(t, err)
			_, _, err = DecodeSessionPush(packet)
			require.ErrorContains(t, err, "invalid model_source")
		})
	}
}

func TestModelSourceRequiresSegmentV7(t *testing.T) {
	_, err := decodeSegment([]byte(`{"v":6,"ordinal":0,"role":"assistant","model":"m","model_source":"entry"}`))
	require.ErrorContains(t, err, "requires segment v7")
}
