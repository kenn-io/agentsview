package cortex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestCortexRejectsDamagedToolUseIDs(t *testing.T) {
	t.Parallel()

	t.Run("embedded_history", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "11111111-2222-4333-8444-555555555555.json")
		raw := `{"session_id":"11111111-2222-4333-8444-555555555555","history":[` +
			`{"role":"user","content":[{"type":"text","text":"Hi"}]},` +
			`{"role":"assistant","content":[{"type":"tool_use","tool_use":{"tool_use_id":"call-\ud83d","name":"read","input":{}}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_result":{"tool_use_id":"call-\ud83e","name":"read","content":[{"type":"text","text":"wrong"}]}}]}` +
			`]}`
		require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

		p := &cortexProvider{}
		_, _, err := p.parseSession(t.Context(), path, "local")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("split_history_jsonl", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		base := filepath.Join(dir, "11111111-2222-4333-8444-555555555556")
		require.NoError(t, os.WriteFile(base+".json", []byte(`{"session_id":"11111111-2222-4333-8444-555555555556"}`), 0o644))
		hist := `{"role":"user","content":[{"type":"text","text":"Hi"}]}` + "\n" +
			`{"role":"assistant","content":[{"type":"tool_use","tool_use":{"tool_use_id":"call-\ud83d","name":"read","input":{}}}]}` + "\n"
		require.NoError(t, os.WriteFile(base+".history.jsonl", []byte(hist), 0o644))

		p := &cortexProvider{}
		_, _, err := p.parseSession(t.Context(), base+".json", "local")
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})
}
