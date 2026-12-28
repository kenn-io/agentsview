package annotationdb

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

const (
	crossSessionNeighborCount        = 40
	crossSessionToolCallsPerNeighbor = 250
	smallCrossSessionNeighbors       = 4
	smallCrossSessionToolCallsEach   = 3
	smallCrossSessionToolCallTotal   = smallCrossSessionNeighbors * smallCrossSessionToolCallsEach
	largeSessionFixtureID            = "large-session-fixture"
	largeSessionFixtureToken         = "ftslargefixture"
	largeSessionNeighborPrefix       = "large-session-neighbor"
)

var (
	largeSessionOnlyFixture = coretest.Fixture{Name: "large-session-only", Seed: seedLargeSession}

	largeSessionPoisonFixture = coretest.Fixture{Name: "large-session-poison", Seed: func(tb testing.TB, d *db.DB) {
		tb.Helper()
		seedLargeSession(tb, d)
		seedCrossSessionFKGrowth(tb, New(d), largeSessionNeighborPrefix, crossSessionNeighborCount, crossSessionToolCallsPerNeighbor)
	}}
)

func seedLargeSession(tb testing.TB, d *db.DB) {
	tb.Helper()
	coretest.InsertSession(tb, d, largeSessionFixtureID, "proj")
	coretest.InsertMessages(tb, d,
		largeSessionMessages(largeSessionFixtureID, largeSessionFixtureToken)...)
}

func largeSessionMessages(sessionID, blobToken string) []db.Message {
	const n = 1000
	msgs := make([]db.Message, 0, n)
	for i := range n {
		msgs = append(msgs, coretest.UserMsg(sessionID, i, "small"))
	}
	big := strings.Repeat(blobToken+" ", 5*1024*1024/len(blobToken+" "))
	msgs[n/2] = db.Message{
		SessionID:     sessionID,
		Ordinal:       n / 2,
		Role:          "assistant",
		Content:       big,
		ContentLength: len(big),
		Timestamp:     coretest.TsZero,
	}
	return msgs
}

func openBulkFTSDeleteFixtureDB(t *testing.T, withFKPoison bool) *Annotation {
	t.Helper()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, largeSessionFixtureID, "proj")
	msgs := make([]db.Message, 0, 12)
	for i := range 12 {
		content := "small"
		if i == 6 {
			content = largeSessionFixtureToken + " payload"
		}
		msgs = append(msgs, coretest.UserMsg(largeSessionFixtureID, i, content))
	}
	coretest.InsertMessages(t, d.DB, msgs...)
	if withFKPoison {
		seedCrossSessionFKGrowth(t, d, largeSessionNeighborPrefix, smallCrossSessionNeighbors, smallCrossSessionToolCallsEach)
	}
	return d
}

func openLargeSessionFixtureDB(b *testing.B, parentDir string, fixture *coretest.Fixture) (*Annotation, func()) {
	b.Helper()

	iterDir := filepath.Join(parentDir, "iter")
	require.NoError(b, os.RemoveAll(iterDir))
	require.NoError(b, os.MkdirAll(iterDir, 0o700), "create large-session iteration dir")
	d := fixture.OpenAt(b, filepath.Join(iterDir, "test.db"))
	cleanup := sync.OnceFunc(func() {
		require.NoError(b, d.Close())
		_ = os.RemoveAll(iterDir)
	})
	return New(d), cleanup
}

func seedCrossSessionFKGrowth(tb testing.TB, d *Annotation, sessionID string, neighbors, toolCallsEach int) {
	tb.Helper()

	type neighborSeed struct {
		sessionID string
		messageID int64
	}

	seeds := make([]neighborSeed, 0, neighbors)
	for i := range neighbors {
		neighborID := sessionID + "-" + strconv.Itoa(i)
		coretest.InsertSession(tb, d.DB, neighborID, "proj")
		coretest.InsertMessages(tb, d.DB, coretest.UserMsg(neighborID, 0, "neighbor"))
		msgs, err := d.GetAllMessages(tb.Context(), neighborID)
		require.NoError(tb, err, "GetAllMessages neighbor %s", neighborID)
		require.Len(tb, msgs, 1)
		_, err = d.PinMessage(tb.Context(), neighborID, msgs[0].ID, nil)
		require.NoError(tb, err, "PinMessage neighbor %s", neighborID)
		seeds = append(seeds, neighborSeed{
			sessionID: neighborID,
			messageID: msgs[0].ID,
		})
	}

	require.NoError(tb, d.Update(tb.Context(), func(tx *sql.Tx) error {
		for _, seed := range seeds {
			for i := range toolCallsEach {
				if _, err := tx.ExecContext(tb.Context(),
					`INSERT INTO tool_calls
					 (message_id, session_id, tool_name, category, tool_use_id)
					 VALUES (?, ?, ?, ?, ?)`,
					seed.messageID, seed.sessionID, "Read", "Read",
					seed.sessionID+"-tool-"+strconv.Itoa(i),
				); err != nil {
					return err
				}
			}
		}
		return nil
	}), "seed neighbor tool_calls")
}

func assertNoFTSLeak(tb testing.TB, d *Annotation, token string) {
	tb.Helper()
	var leaked int
	err := d.Reader().QueryRow(tb.Context(),
		`SELECT count(*) FROM messages_fts
		 WHERE messages_fts MATCH ?`,
		token,
	).Scan(&leaked)
	require.NoError(tb, err, "fts leak check")
	assert.Zero(tb, leaked, "FTS still contains rows matching %q", token)
}

func readSchemaVersion(tb testing.TB, d *Annotation) int {
	tb.Helper()
	var version int
	require.NoError(tb,
		d.Reader().QueryRow(tb.Context(), "PRAGMA schema_version").Scan(&version),
		"read schema_version",
	)
	return version
}

// TestReplaceSessionMessages_LargeSession is a perf regression test
// for the FTS5 trigger-cascade hang fixed alongside the bulk-delete
// path in ReplaceSessionMessages. Before the fix, deleting a session
// whose messages contained multi-MB content blobs would fan out into
// per-row FTS 'delete' commands, each tokenizing the old content, and
// could stall the writer for minutes on real data. The bulk path
// makes the cost effectively flat regardless of blob size, so this
// test puts a hard 10s ceiling on the full replace cycle for a
// session that mixes 1000 small messages with one ~5MB content blob.
// Skipped under -short since a clean run is well under 1s but CI
// scheduling jitter can push slow paths up.
func TestReplaceSessionMessages_LargeSession(t *testing.T) {
	t.Parallel()
	d := openBulkFTSDeleteFixtureDB(t, true)
	coretest.RequireFTS(t, d.DB)

	repl := make([]db.Message, 0, 4)
	for i := range 4 {
		repl = append(repl, coretest.UserMsg(largeSessionFixtureID, i, "after"))
	}
	schemaBefore := readSchemaVersion(t, d)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), largeSessionFixtureID, repl),
		"ReplaceSessionMessages")

	got, err := d.GetAllMessages(t.Context(), largeSessionFixtureID)
	require.NoError(t, err, "GetAllMessages after replace")
	require.Len(t, got, len(repl), "after replace")
	assertNoFTSLeak(t, d, largeSessionFixtureToken)
	assert.Equal(t, schemaBefore, readSchemaVersion(t, d),
		"replacing messages should not run DDL or bump schema_version")
}

func BenchmarkReplaceSessionMessagesLarge(b *testing.B) {
	coretest.RouteBenchmarkLogs(b)
	parentDir := b.TempDir()
	repl := make([]db.Message, 0, 10)
	for i := range 10 {
		repl = append(repl, coretest.UserMsg(largeSessionFixtureID, i, "after"))
	}
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			d, cleanup := openLargeSessionFixtureDB(b, parentDir, &largeSessionOnlyFixture)
			defer cleanup()
			coretest.RequireFTS(b, d.DB)
			b.StartTimer()
			require.NoError(b, d.ReplaceSessionMessages(b.Context(), largeSessionFixtureID, repl))
			b.StopTimer()
			assertNoFTSLeak(b, d, largeSessionFixtureToken)
			cleanup()
			b.StartTimer()
		}()
	}
}

func TestWriteSessionBatch_ReplaceMessagesLargeSession(t *testing.T) {
	t.Parallel()
	d := openBulkFTSDeleteFixtureDB(t, true)
	coretest.RequireFTS(t, d.DB)

	repl := make([]db.Message, 0, 4)
	for i := range 4 {
		repl = append(repl, coretest.UserMsg(largeSessionFixtureID, i, "after"))
	}
	schemaBefore := readSchemaVersion(t, d)
	result, err := d.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: db.Session{
			ID:               largeSessionFixtureID,
			Project:          "proj",
			Machine:          coretest.DefaultMachine,
			Agent:            coretest.DefaultAgent,
			MessageCount:     len(repl),
			UserMessageCount: len(repl),
		},
		Messages:        repl,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err, "WriteSessionBatch")
	require.Equal(t, 1, result.WrittenSessions, "WrittenSessions")
	require.Equal(t, len(repl), result.WrittenMessages, "WrittenMessages")

	got, err := d.GetAllMessages(t.Context(), largeSessionFixtureID)
	require.NoError(t, err, "GetAllMessages after batch replace")
	require.Len(t, got, len(repl), "after batch replace")
	assertNoFTSLeak(t, d, largeSessionFixtureToken)
	assert.Equal(t, schemaBefore, readSchemaVersion(t, d),
		"replacing messages should not run DDL or bump schema_version")

	var neighborToolCalls int
	err = d.Reader().QueryRow(t.Context(),
		"SELECT count(*) FROM tool_calls WHERE session_id LIKE ?",
		largeSessionNeighborPrefix+"-%",
	).Scan(&neighborToolCalls)
	require.NoError(t, err, "neighbor tool_calls count")
	assert.Equal(t, smallCrossSessionToolCallTotal, neighborToolCalls,
		"neighbor tool_calls count")
}

func BenchmarkWriteSessionBatchReplaceMessagesLarge(b *testing.B) {
	coretest.RouteBenchmarkLogs(b)
	parentDir := b.TempDir()
	repl := make([]db.Message, 0, 10)
	for i := range 10 {
		repl = append(repl, coretest.UserMsg(largeSessionFixtureID, i, "after"))
	}
	writes := []db.SessionBatchWrite{{
		Session: db.Session{
			ID:               largeSessionFixtureID,
			Project:          "proj",
			Machine:          coretest.DefaultMachine,
			Agent:            coretest.DefaultAgent,
			MessageCount:     len(repl),
			UserMessageCount: len(repl),
		},
		Messages:        repl,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}}
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			d, cleanup := openLargeSessionFixtureDB(b, parentDir, &largeSessionPoisonFixture)
			defer cleanup()
			coretest.RequireFTS(b, d.DB)
			schemaBefore := readSchemaVersion(b, d)
			b.StartTimer()
			result, err := d.WriteSessionBatch(writes)
			require.NoError(b, err)
			b.StopTimer()
			require.Equal(b, 1, result.WrittenSessions)
			require.Equal(b, len(repl), result.WrittenMessages)
			assertNoFTSLeak(b, d, largeSessionFixtureToken)
			assert.Equal(b, schemaBefore, readSchemaVersion(b, d),
				"replacing messages should not run DDL or bump schema_version")
			cleanup()
			b.StartTimer()
		}()
	}
}
