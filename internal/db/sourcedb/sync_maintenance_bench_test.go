package sourcedb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkDeleteSkippedFileAndPrefix clears a source with no cached entry,
// the usual case when sync clears a file that parsed.
func BenchmarkDeleteSkippedFileAndPrefix(b *testing.B) {
	d := testDB(b)
	entries := make(map[string]int64, 50_000)
	for i := range 50_000 {
		entries[fmt.Sprintf("/archive/project-%03d/session-%06d.jsonl?agent=claude", i%200, i)] = int64(i)
	}
	require.NoError(b, d.ReplaceSkippedFiles(b.Context(), entries))
	const key = "/archive/project-100/parsed.jsonl?agent=claude"
	b.ReportAllocs()
	for b.Loop() {
		require.NoError(b, d.DeleteSkippedFileAndPrefix(b.Context(), key, key+"?source_hash="))
	}
}
