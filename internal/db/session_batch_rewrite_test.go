package db

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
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

// exportedRewriteTestMessages applies pages of the conversation export in order
// and returns the live message IDs by ordinal.
func exportedRewriteTestMessages(t *testing.T, pages ...ConversationExportResult) map[int]string {
	t.Helper()
	ordinals := map[string]int{}
	for _, page := range pages {
		for _, change := range page.Changes {
			if change.Type != "message" || change.SessionID != rewriteTestID {
				continue
			}
			if change.Deleted {
				delete(ordinals, change.MessageID)
			} else {
				ordinals[change.MessageID] = change.Ordinal
			}
		}
	}
	ids := make(map[int]string, len(ordinals))
	for id, ordinal := range ordinals {
		ids[ordinal] = id
	}
	require.Len(t, ids, len(ordinals), "each ordinal must have one live message")
	return ids
}

// Rereading a whole transcript must store what a first import would, without
// rewriting the rows before the first message that changed.
func TestWriteSessionBatchKeepsRowsBeforeFirstChange(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		next func() []Message
		kept int
	}{
		{"unchanged", func() []Message { return rewriteTestTranscript("u1", "a1", "u2", "a2") }, 4},
		{"messages appended", func() []Message { return rewriteTestTranscript("u1", "a1", "u2", "a2", "u3", "a3") }, 4},
		{"record sorts before the last message", func() []Message { return rewriteTestTranscript("u1", "a1", "u2", "h1", "a2", "u3") }, 3},
		{"last reply completed", func() []Message {
			msgs := rewriteTestTranscript("u1", "a1", "u2", "a2", "u3")
			msgs[3].Content += " and the rest"
			msgs[3].ContentLength = len(msgs[3].Content)
			return msgs
		}, 4},
		{"middle message replaced", func() []Message { return rewriteTestTranscript("u1", "a9", "u2", "a2") }, 1},
		{"messages removed", func() []Message { return rewriteTestTranscript("u1", "a1") }, 2},
		{"first message replaced", func() []Message { return rewriteTestTranscript("u9", "a1", "u2", "a2") }, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, fresh := testDB(t), testDB(t)
			requireFTS(t, d)
			writeRewriteTestTranscript(t, d, rewriteTestTranscript("u1", "a1", "u2", "a2"))
			// Hold later row IDs so that a reinserted row cannot get its old ID back.
			seedDiffSession(t, d, "neighbor", []Message{diffTestMsg("neighbor", 0, "user", "other")})
			before := messageIDsByOrdinal(t, d, rewriteTestID)
			first, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			exported := exportedRewriteTestMessages(t, first)

			writeRewriteTestTranscript(t, d, tt.next())
			writeRewriteTestTranscript(t, fresh, tt.next())

			after := messageIDsByOrdinal(t, d, rewriteTestID)
			for ordinal, id := range before {
				if ordinal < tt.kept {
					assert.Equal(t, id, after[ordinal], "ordinal %d keeps its row", ordinal)
				} else {
					assert.NotEqual(t, id, after[ordinal], "ordinal %d holds another message", ordinal)
				}
			}
			got, err := d.GetAllMessages(ctx, rewriteTestID)
			require.NoError(t, err)
			want, err := fresh.GetAllMessages(ctx, rewriteTestID)
			require.NoError(t, err)
			assert.Equal(t, stripRowIdentity(want), stripRowIdentity(got))

			for _, key := range []string{"u1", "a1", "a9", "u2", "h1", "a2", "rest"} {
				count := func(d *DB) (n int) {
					require.NoError(t, d.getReader().QueryRow(ctx, `SELECT count(*) FROM messages_fts f
						JOIN messages m ON m.id = f.rowid WHERE messages_fts MATCH ? AND m.session_id = ?`,
						key, rewriteTestID).Scan(&n))
					return n
				}
				assert.Equal(t, count(fresh), count(d), "search for %s", key)
			}

			second, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: first.Checkpoint})
			require.NoError(t, err)
			live := exportedRewriteTestMessages(t, first, second)
			assert.Len(t, live, len(want))
			for ordinal, id := range exported {
				if ordinal < tt.kept {
					assert.Equal(t, id, live[ordinal], "ordinal %d keeps its exported message", ordinal)
				}
			}
		})
	}
}

func TestWriteSessionBatchKeepsPinsAcrossInsertedRecord(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		pinned      int
		wantOrdinal int
	}{
		{"on a message before the record", 1, 1},
		{"on a message the record moved", 3, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			writeRewriteTestTranscript(t, d, rewriteTestTranscript("u1", "a1", "u2", "a2"))
			note := "keep this"
			_, err := d.PinMessage(ctx, rewriteTestID, messageIDsByOrdinal(t, d, rewriteTestID)[tt.pinned], &note)
			require.NoError(t, err)

			writeRewriteTestTranscript(t, d, rewriteTestTranscript("u1", "a1", "u2", "h1", "a2"))

			pins, err := d.ListPinnedMessages(ctx, rewriteTestID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, messageIDsByOrdinal(t, d, rewriteTestID)[tt.wantOrdinal], pins[0].MessageID)
			assert.Equal(t, &note, pins[0].Note)
			trashed, err := d.ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed)
		})
	}
}

// Queued prompts have no source ID. When an identical one sorts before a pinned
// prompt, the pin must not end up on the other prompt.
func TestWriteSessionBatchKeepsPinOffEarlierIdenticalPrompt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	prompt := func(ordinal int, at string) Message {
		return diffTestMsg(rewriteTestID, ordinal, "user", "continue", func(m *Message) { m.Timestamp = at })
	}
	opening := rewriteTestTranscript("u1", "a1")
	late, pinned := "2026-06-20T10:00:05Z", "2026-06-20T10:00:09Z"
	writeRewriteTestTranscript(t, d, append(slices.Clone(opening), prompt(2, pinned)))
	note := "keep this"
	_, err := d.PinMessage(ctx, rewriteTestID, messageIDsByOrdinal(t, d, rewriteTestID)[2], &note)
	require.NoError(t, err)

	writeRewriteTestTranscript(t, d, append(slices.Clone(opening), prompt(2, late), prompt(3, pinned)))

	pins, err := d.ListPinnedMessages(ctx, rewriteTestID, "")
	require.NoError(t, err)
	assert.Empty(t, pins)
	trashed, err := d.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	pins, err = d.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, &note, pins[0].Note)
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
					_, err := d.getWriter().Exec(b.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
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
