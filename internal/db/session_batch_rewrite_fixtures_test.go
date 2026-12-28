package db_test

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// BenchmarkRereadSessionBatch measures saving a reread transcript that gained
// one message. The WAL bytes must not grow with the length of the history.
func BenchmarkRereadSessionBatch(b *testing.B) {
	for _, late := range []bool{false, true} {
		for _, stored := range []int{500, 4000} {
			name := "append"
			if late {
				name = "late-record"
			}
			b.Run(fmt.Sprintf("%s/stored=%d", name, stored), func(b *testing.B) {
				d := coretest.Open(b)
				keys := make([]string, stored)
				for i := range keys {
					keys[i] = fmt.Sprintf("%c%d", "ua"[i%2], i)
				}
				msgs := coretest.RewriteTestTranscript(keys...)
				coretest.WriteRewriteTestTranscript(b, d, msgs)
				var written int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					b.StopTimer()
					at := len(keys)
					if late {
						at--
					}
					keys = slices.Insert(keys, at, fmt.Sprintf("u-new%d", i))
					msgs = coretest.RewriteTestTranscript(keys...)
					_, err := d.Writer().Exec(b.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
					require.NoError(b, err)
					b.StartTimer()
					coretest.WriteRewriteTestTranscript(b, d, msgs)
					b.StopTimer()
					info, err := os.Stat(d.Path() + "-wal")
					require.NoError(b, err)
					written += info.Size()
				}
				b.ReportMetric(float64(written)/float64(b.N), "WAL-B/op")
			})
		}
	}
}
