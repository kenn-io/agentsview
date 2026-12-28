package exportcmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
)

func assertGoldenBytes(t *testing.T, name string, got []byte) {
	t.Helper()

	path := filepath.Join("..", "..", "..", "testdata", "golden", name)
	if *clitest.UpdateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755),
			"mkdir golden dir")
		require.NoError(t, os.WriteFile(path, got, 0o644),
			"write golden %s", name)
		t.Logf("rewrote %s (%d bytes)", path, len(got))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "read golden (run with -update to generate)")
	if strings.HasSuffix(name, ".json") {
		assert.JSONEq(t, string(want), string(got), "golden mismatch for %s", name)
		return
	}
	if strings.HasSuffix(name, ".ndjson") {
		wantLines := strings.Split(strings.TrimSpace(string(want)), "\n")
		gotLines := strings.Split(strings.TrimSpace(string(got)), "\n")
		require.Len(t, gotLines, len(wantLines), "line count for %s", name)
		for i := range wantLines {
			assert.JSONEq(t, wantLines[i], gotLines[i],
				"golden mismatch for %s line %d", name, i+1)
		}
		return
	}
	if !bytes.Equal(want, got) {
		assert.Equal(t, string(want), string(got),
			"golden mismatch for %s", name)
	}
}
