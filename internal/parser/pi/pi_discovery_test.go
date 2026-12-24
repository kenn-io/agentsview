package pi

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsPiSessionFile(t *testing.T) {
	t.Run("ValidSession", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "pi-*.jsonl")
		require.NoError(t, err)
		_, _ = f.WriteString(`{"type":"session","id":"abc"}` + "\n")
		f.Close()
		assert.True(t, IsPiSessionFile(f.Name()),
			"expected true for valid session file")
	})

	t.Run("LongHeaderLine", func(t *testing.T) {
		// Header line longer than 1 MiB — the old 1 MiB buffer would fail.
		padding := strings.Repeat("x", 2*1024*1024)
		line := `{"type":"session","id":"abc","pad":"` + padding + `"}` + "\n"
		f, err := os.CreateTemp(t.TempDir(), "pi-*.jsonl")
		require.NoError(t, err)
		_, _ = f.WriteString(line)
		f.Close()
		assert.True(t, IsPiSessionFile(f.Name()),
			"expected true for session file with long header line (>1 MiB)")
	})

	t.Run("LeadingBlankLines", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "pi-*.jsonl")
		require.NoError(t, err)
		_, _ = f.WriteString("\n\n" + `{"type":"session","id":"abc"}` + "\n")
		f.Close()
		assert.True(t, IsPiSessionFile(f.Name()),
			"expected true for session file with leading blank lines")
	})

	t.Run("NonSessionJSON", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "pi-*.jsonl")
		require.NoError(t, err)
		_, _ = f.WriteString(`{"type":"message","id":"abc"}` + "\n")
		f.Close()
		assert.False(t, IsPiSessionFile(f.Name()),
			"expected false for non-session JSON")
	})

	t.Run("OMPTitleSlotBeforeSession", func(t *testing.T) {
		// OMP (Oh My Pi) v16.3+ writes a fixed-width rewritable title slot
		// as the first line; the session header is on the second line.
		f, err := os.CreateTemp(t.TempDir(), "omp-*.jsonl")
		require.NoError(t, err)
		_, _ = f.WriteString(
			`{"type":"title","v":1,"title":"","updatedAt":"2026-07-02T09:48:32.328Z","pad":"      "}` + "\n" +
				`{"type":"session","version":3,"id":"abc","timestamp":"2026-07-02T09:48:32.328Z","cwd":"/repos/x"}` + "\n")
		f.Close()
		assert.True(t, IsPiSessionFile(f.Name()),
			"expected true for OMP file with title slot before session header")
	})

	t.Run("OMPTitleSlotWithoutSession", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "omp-*.jsonl")
		require.NoError(t, err)
		_, _ = f.WriteString(
			`{"type":"title","v":1,"title":"orphan","updatedAt":"2026-07-02T09:48:32.328Z","pad":" "}` + "\n")
		f.Close()
		assert.False(t, IsPiSessionFile(f.Name()),
			"expected false for title slot with no session header")
	})

	t.Run("EmptyFile", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "pi-*.jsonl")
		require.NoError(t, err)
		f.Close()
		assert.False(t, IsPiSessionFile(f.Name()),
			"expected false for empty file")
	})
}
