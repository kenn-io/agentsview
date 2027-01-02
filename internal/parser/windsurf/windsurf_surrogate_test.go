package windsurf

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestWindsurfRejectsDamagedSessionAndTabIDs(t *testing.T) {
	t.Parallel()

	t.Run("session_id_stream", func(t *testing.T) {
		t.Parallel()
		raw := `{"version":3,"sessionId":"ses-\ud83d","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[{"value":"Ok"}]}]}`
		err := forEachWindsurfRecordFromReader(t.Context(), strings.NewReader(raw), "fallback", func(windsurfSessionRecord) error {
			return nil
		})
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tab_id_stream", func(t *testing.T) {
		t.Parallel()
		raw := `{"tabs":[{"tabId":"tab-\ud83d","bubbles":[{"type":"user","text":"Hi"}]}]}`
		err := forEachWindsurfRecordFromReader(t.Context(), strings.NewReader(raw), "fallback", func(windsurfSessionRecord) error {
			return nil
		})
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("session_id_value", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"version":3,"sessionId":"ses-\ud83d","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[{"value":"Ok"}]}]}`)
		_, err := windsurfRecordsFromValue(raw, "fallback")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tab_id_value", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"tabs":[{"tabId":"tab-\ud83d","bubbles":[{"type":"user","text":"Hi"}]}]}`)
		_, err := windsurfRecordsFromValue(raw, "fallback")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tool_call_id_stream", func(t *testing.T) {
		t.Parallel()
		raw := `{"version":3,"sessionId":"ses-1","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[` +
			`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},` +
			`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}]}`
		err := forEachWindsurfRecordFromReader(t.Context(), strings.NewReader(raw), "fallback", func(windsurfSessionRecord) error {
			return nil
		})
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tool_call_id_value", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"version":3,"sessionId":"ses-1","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[` +
			`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},` +
			`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}]}`)
		_, err := windsurfRecordsFromValue(raw, "fallback")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})
}
