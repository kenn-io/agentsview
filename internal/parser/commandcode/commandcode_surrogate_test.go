package commandcode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestCommandCodeRejectsDamagedParentSessionID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sess1.jsonl")
	raw := `{"type":"session","version":3,"parentSession":"/tmp/parent-\ud83d.jsonl","timestamp":"2026-01-01T00:00:00Z"}` + "\n" +
		`{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"Hello"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o644))

	p := &commandCodeProvider{}
	_, _, err := p.parseSessionContext(t.Context(), path, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
