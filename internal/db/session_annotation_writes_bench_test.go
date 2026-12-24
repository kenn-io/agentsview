package db_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func BenchmarkSessionUpsertTransaction(b *testing.B) {
	for _, linked := range []bool{false, true} {
		for _, transactional := range []bool{false, true} {
			b.Run(fmt.Sprintf("linked=%t/transaction=%t", linked, transactional), func(b *testing.B) {
				d := coretest.Open(b)
				s := db.Session{ID: "worker", Project: "bench", Machine: "local", Agent: "claude", MessageCount: 4, UserMessageCount: 2}
				require.NoError(b, d.UpsertSession(b.Context(), s))
				if linked {
					require.NoError(b, d.UpsertSession(b.Context(), db.Session{ID: "launcher", Project: "bench", Machine: "local", Agent: "claude"}))
					_, err := d.SetSessionExternalParent(b.Context(), s.ID, "launcher")
					require.NoError(b, err)
				}
				writer, err := d.Writer().CurrentForTest()
				require.NoError(b, err)
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if transactional {
						require.NoError(b, d.UpsertSession(b.Context(), s))
						continue
					}
					// Autocommit is a measurement baseline; production keeps row and parent recomputation atomic.
					d.Mu.Lock()
					_, err := db.UpsertSessionExec(b.Context(), writer, d.SessionForStorage(s), true, false)
					d.Mu.Unlock()
					require.NoError(b, err)
				}
			})
		}
	}
}

func BenchmarkSessionPRLinkUpdate(b *testing.B) {
	d := coretest.Open(b)
	s := db.Session{ID: "worker", Project: "bench", Machine: "local", Agent: "claude", MessageCount: 4, UserMessageCount: 2}
	s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "example/project", Number: 1}}
	require.NoError(b, d.UpsertSession(b.Context(), s))
	b.ResetTimer()
	for i := range b.N {
		s.PRLinks[0].Number = i%2 + 1
		require.NoError(b, d.UpsertSession(b.Context(), s))
	}
}
