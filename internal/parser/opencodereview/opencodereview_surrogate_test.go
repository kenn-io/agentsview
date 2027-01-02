package opencodereview

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

func TestOpenCodeReviewRejectsDamagedMessageAndToolIDs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		line string
	}{
		{
			name: "uuid",
			line: `{"type":"llm_response","uuid":"u-\ud83d","timestamp":"2026-01-01T00:00:01Z","content":"ok"}`,
		},
		{
			name: "tool_call_id",
			line: `{"type":"llm_response","uuid":"u-1","timestamp":"2026-01-01T00:00:01Z","tool_calls":[{"id":"call-\ud83d","name":"read","arguments":{}}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "session.jsonl")
			raw := `{"type":"session_start","sessionId":"ses-1","timestamp":"2026-01-01T00:00:00Z"}` + "\n" + tc.line + "\n"
			require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

			_, err := parseOpenCodeReviewFile(t.Context(), path, "proj", "local", parser.SourceFingerprint{})
			require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
		})
	}
}
