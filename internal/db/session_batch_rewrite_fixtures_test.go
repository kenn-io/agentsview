package db

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

const rewriteTestID = "rewrite"

// rewriteTestTranscript builds messages named by keys, in order. An assistant
// message, named a*, runs one tool.
func rewriteTestTranscript(keys ...string) []Message {
	msgs := make([]Message, len(keys))
	for i, key := range keys {
		msgs[i] = diffTestMsg(rewriteTestID, i, "user", "text "+key, func(m *Message) {
			m.SourceUUID = "uuid-" + key
			if key[0] != 'a' {
				return
			}
			m.Role, m.HasToolUse = "assistant", true
			m.ToolCalls = []ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tool-" + key, InputJSON: `{"command":"pwd"}`,
				ResultEvents: []ToolResultEvent{{
					ToolUseID: "tool-" + key, Source: "tool_result", Status: "ok",
					Content: "result " + key, ContentLength: len("result " + key),
				}},
			}}
		})
	}
	return msgs
}

func writeRewriteTestTranscript(tb testing.TB, d *DB, msgs []Message) {
	tb.Helper()
	_, err := d.WriteSessionBatchAtomic(tb.Context(), []SessionBatchWrite{{
		Session: Session{
			ID: rewriteTestID, Project: "proj", Machine: defaultMachine, Agent: "claude", MessageCount: len(msgs),
		},
		Messages: msgs, DataVersion: CurrentDataVersion(),
		ReplaceMessages: true, KeepTrashedCopyOnlyOnPinLoss: true,
	}})
	require.NoError(tb, err)
}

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
				d := testDB(b)
				keys := make([]string, stored)
				for i := range keys {
					keys[i] = fmt.Sprintf("%c%d", "ua"[i%2], i)
				}
				msgs := rewriteTestTranscript(keys...)
				writeRewriteTestTranscript(b, d, msgs)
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
					msgs = rewriteTestTranscript(keys...)
					_, err := d.Writer().Exec(b.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
					require.NoError(b, err)
					b.StartTimer()
					writeRewriteTestTranscript(b, d, msgs)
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
