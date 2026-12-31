package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaterRolloutCopyComparesLastRecords(t *testing.T) {
	t.Parallel()
	const early, late = `{"timestamp":"2026-01-01T00:00:00Z","type":"event_msg"}`, `{"timestamp":"2026-01-01T00:00:01Z","type":"event_msg"}`
	write := func(name string, lines ...string) string {
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600))
		return path
	}
	padding := `{"timestamp":"2026-01-01T00:00:00Z","pad":"` + strings.Repeat("x", rolloutTailSize) + `"}`
	current := write("a.jsonl", early, "")
	for _, tc := range []struct {
		name, path      string
		later, compared bool
	}{
		{"later", write("a.jsonl", late, ""), true, true},
		{"half-written last record", write("a.jsonl", late, `{"timestamp":"2026-01`), true, true},
		{"later after a long file", write("a.jsonl", padding, late), true, true},
		{"same end", write("a.jsonl", early, early), false, false},
		{"record too long to read", write("a.jsonl", padding), false, false},
		{"other name", write("b.jsonl", late), false, false},
		{"empty", write("a.jsonl"), false, false},
		{"missing", filepath.Join(t.TempDir(), "a.jsonl"), false, false},
	} {
		later, compared := LaterRolloutCopy(tc.path, current)
		assert.Equal(t, tc.later, later, tc.name)
		assert.Equal(t, tc.compared, compared, tc.name)
	}
	later, compared := LaterRolloutCopy(current, write("a.jsonl", late))
	assert.True(t, compared)
	assert.False(t, later)
}

func TestLaterRolloutCopyComparesCompressedCopies(t *testing.T) {
	t.Parallel()
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, encoder.Close()) })
	write := func(records int) string {
		var lines strings.Builder
		for i := range records {
			fmt.Fprintf(&lines, `{"timestamp":"2026-01-01T00:00:%02dZ","pad":"%s"}`+"\n", i, strings.Repeat("x", rolloutTailSize/2))
		}
		path := filepath.Join(t.TempDir(), "a.jsonl.zst")
		require.NoError(t, os.WriteFile(path, encoder.EncodeAll([]byte(lines.String()), nil), 0o600))
		return path
	}
	older, newer := write(3), write(8)
	later, compared := LaterRolloutCopy(newer, older)
	assert.True(t, later)
	assert.True(t, compared)
	later, compared = LaterRolloutCopy(older, newer)
	assert.False(t, later)
	assert.True(t, compared)
	_, compared = LaterRolloutCopy(older, write(3))
	assert.False(t, compared, "an unchanged copy")
}
