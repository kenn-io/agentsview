package codex

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkReadCodexJSONLReader(b *testing.B) {
	_, err := readCodexJSONLReader(bytes.NewReader(nil), func(string) {})
	require.NoError(b, err)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r := bytes.NewReader(nil)
		_, err = readCodexJSONLReader(r, func(string) {})
	}
	b.StopTimer()
	require.NoError(b, err)
}
