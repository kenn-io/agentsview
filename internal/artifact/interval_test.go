package artifact

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestIntervalSegmentVersionAndRoundTrip(t *testing.T) {
	for _, call := range []db.ToolCall{{StartedAt: "2026-01-01T00:00:00.123Z"}, {PairingUnresolved: true}} {
		data, err := encodeSegment([]db.Message{{Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{call}}})
		require.NoError(t, err)
		require.Contains(t, string(data), `"v":8`)
		msgs, err := decodeSegment(data)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].ToolCalls, 1)
		require.Equal(t, call.StartedAt, msgs[0].ToolCalls[0].StartedAt)
		require.Equal(t, call.PairingUnresolved, msgs[0].ToolCalls[0].PairingUnresolved)
	}
	for _, version := range []string{"6", "7"} {
		msgs, err := decodeSegment([]byte(`{"v":` + version + `,"ordinal":0,"role":"assistant","tool_calls":[{"tool_name":"Bash"}]}`))
		require.NoError(t, err)
		require.Empty(t, msgs[0].ToolCalls[0].StartedAt)
		require.False(t, msgs[0].ToolCalls[0].PairingUnresolved)
	}
}

func TestIntervalSessionPushIdentity(t *testing.T) {
	m := segmentMessage{Ordinal: 0, Role: "assistant", ToolCalls: []segmentToolCall{{ToolName: "Bash", ToolUseID: "x"}}}
	before, err := canonicalJSON(sessionPushIdentity(m))
	require.NoError(t, err)
	require.NotContains(t, string(before), "started_at")
	require.NotContains(t, string(before), "pairing_unresolved")
	m.ToolCalls[0].StartedAt = "2026-01-01T00:00:00.123Z"
	after, err := canonicalJSON(sessionPushIdentity(m))
	require.NoError(t, err)
	require.NotEqual(t, string(before), string(after))
	m.ToolCalls[0].PairingUnresolved = true
	unresolved, err := canonicalJSON(sessionPushIdentity(m))
	require.NoError(t, err)
	require.NotEqual(t, string(after), string(unresolved))
}

func TestIntervalSegmentRejectsInvalidStart(t *testing.T) {
	for _, value := range []string{`"bad"`, `123`} {
		_, err := decodeSegment([]byte(`{"v":8,"ordinal":0,"role":"assistant","tool_calls":[{"tool_name":"Bash","started_at":` + value + `}]}`))
		require.Error(t, err)
	}
}

func TestIntervalSegmentRejectsInvalidPairingFlag(t *testing.T) {
	for _, value := range []string{`"true"`, `1`, `{}`} {
		_, err := decodeSegment([]byte(`{"v":8,"ordinal":0,"role":"assistant","tool_calls":[{"tool_name":"Bash","pairing_unresolved":` + value + `}]}`))
		require.Error(t, err)
	}
}
