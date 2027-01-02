package visualstudio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestVisualStudioCopilotRejectsDamagedConversationID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "copilot.jsonl")
	raw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83d"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"First\"}]}]"}}]},` +
		`{"traceId":"t2","spanId":"s2","name":"chat","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83e"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Second\"}]}]"}}]}` +
		`]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(raw), 0o644))

	_, err := VisualStudioCopilotFileConversationIDs(tracePath)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
