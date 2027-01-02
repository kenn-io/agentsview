package muse

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestMuseSanitizesLoneSurrogateToolArguments(t *testing.T) {
	t.Parallel()

	tc, _ := museToolCall(gjson.Parse(`{"call_id":"c1","name":"bash","args":"{\"cmd\":\"echo \\ud83d\"}"}`))
	assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "InputJSON must be valid JSON: %s", tc.InputJSON)
	assert.Contains(t, tc.InputJSON, "\ufffd")

	dir := t.TempDir()
	path := filepath.Join(dir, "11111111-2222-4333-8444-555555555555.jsonl")
	raw := musePersonalTestHeader +
		`{"type":"item","seq":1,"created_at":"2026-10-05T15:05:01Z","role":"user","item":{"type":"message","text":"Hi"}}` + "\n" +
		`{"type":"item","seq":2,"created_at":"2026-10-05T15:05:02Z","role":"assistant","item":{"type":"function_call","call_id":"c2","name":"bash","arguments":"{\"cmd\":\"echo \\ud83d\"}"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	sess, msgs, err := parseMusePersonalSession(t.Context(), path, "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	got := msgs[1].ToolCalls[0].InputJSON
	assert.True(t, jsontext.Value(got).IsValid(), "muse-personal InputJSON must be valid JSON: %s", got)
	assert.Contains(t, got, "\ufffd")
}

func TestMusePersonalRejectsDamagedToolCallIDs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "11111111-2222-4333-8444-555555555555.jsonl")
	raw := musePersonalTestHeader +
		`{"type":"item","seq":1,"created_at":"2026-10-05T15:05:01Z","source":"runtime","item":{"type":"message","role":"user","text":"Hi"}}` + "\n" +
		`{"type":"item","seq":2,"created_at":"2026-10-05T15:05:02Z","source":"runtime","item":{"type":"function_call","call_id":"call-\ud83d","name":"bash","arguments":"{}"}}` + "\n" +
		`{"type":"item","seq":3,"created_at":"2026-10-05T15:05:03Z","source":"runtime","item":{"type":"function_call_output","call_id":"call-\ud83e","output":"wrong","success":true}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	_, _, err := parseMusePersonalSession(t.Context(), path, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
