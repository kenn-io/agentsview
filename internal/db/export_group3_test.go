package db

import (
	"context"
	"database/sql"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	DedupeDialogueBatchLockedForTest            = dedupeDialogueBatchLocked
	LinkSubagentSessionsForSessionsQueryForTest = linkSubagentSessionsForSessionsQuery
	LinkSubagentSessionsQueryForTest            = linkSubagentSessionsQuery
	RefreshDialogueFTSForTest                   = refreshDialogueFTS
	SearchRecencyIndexColumnsForTest            = searchRecencyIndexColumns
	StagedSessionContentDigestTxForTest         = stagedSessionContentDigestTx
	StagedSessionHasStoredMessagesTxForTest     = stagedSessionHasStoredMessagesTx
	TermsTrigramSafeForTest                     = termsTrigramSafe
	UploadedIntoForTest                         = uploadedInto
)

const (
	RawSuffixLookupSQLForTest      = rawSuffixLookupSQL
	SqliteSessionIDTailExprForTest = sqliteSessionIDTailExpr
	UnitExtentChunkForTest         = unitExtentChunk
	UnitSessionChunkForTest        = unitSessionChunk
	WALStallLogAttemptsForTest     = walStallLogAttempts
)

func (db *DB) FileHistoryForTest(ctx context.Context, p FileHistoryParams, batchSize int) (FileHistoryResult, error) {
	return db.fileHistory(ctx, p, batchSize)
}

func (db *DB) LoadSessionMirrorSnapshotForTest(ctx context.Context, id string, afterSession func()) (*SessionMirrorSnapshot, error) {
	return db.loadSessionMirrorSnapshot(ctx, id, afterSession)
}

func (db *DB) LogOpenReadsForTest() { db.reads.logOpenReads() }

func SetToolSubstringLargeBatchBytesForTest(n int64) (restore func()) {
	prev := toolSubstringLargeBatchBytes
	toolSubstringLargeBatchBytes = n
	return func() { toolSubstringLargeBatchBytes = prev }
}

func SetToolSubstringPackedBatchBytesForTest(n int) (restore func()) {
	prev := toolSubstringPackedBatchBytes
	toolSubstringPackedBatchBytes = n
	return func() { toolSubstringPackedBatchBytes = prev }
}

// WALProgressForTest is a walCheckpointProgress with readable fields.
type WALProgressForTest struct {
	LogPages, CheckpointedPages, UnmovedPages int
	Generation                                uint64
	progress                                  walCheckpointProgress
}

func (db *DB) CheckpointWALPassiveForTest(ctx context.Context) (WALProgressForTest, error) {
	p, err := db.checkpointWALPassive(ctx)
	return WALProgressForTest{p.logPages, p.checkpointedPages, p.unmovedPages(), p.generation, p}, err
}

// WALStallForTest is a walStall with readable fields.
type WALStallForTest struct{ Attempts, LogPages, UnmovedPages int }

type WALStallTrackerForTest struct{ tracker walStallTracker }

func (t *WALStallTrackerForTest) Observe(p WALProgressForTest) (WALStallForTest, bool) {
	stall, ok := t.tracker.observe(p.progress)
	return WALStallForTest{stall.attempts, stall.logPages, stall.unmovedPages}, ok
}

// The helpers below have no copy in coretest. The ForTest names let tests in
// package db_test use the same one.
var (
	ListScopeIDsForTest = listScopeIDs
	ScanUnitsForTest    = scanUnits
)

func listScopeIDs(t *testing.T, d *DB, f ContentSearchFilter) []string {
	t.Helper()
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer func() { _ = snapshot.Close() }()
	where, args := ContentScopeWhere(f)
	sessions, _, err := ListScopeSessions(t.Context(), snapshot.Tx, where, args, f.SessionID, 0)
	require.NoError(t, err)
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

// UncappedRunRunes keeps runs bounded only by user rows, sessions, and sidechains.
const UncappedRunRunes = math.MaxInt

// scanUnits runs ScanEmbeddableUnits and collects every emitted unit in
// stream order, failing the test on error.
func scanUnits(
	t *testing.T, d *DB, since string, includeAutomated bool,
) ([]EmbeddableUnit, string) {
	t.Helper()
	var got []EmbeddableUnit
	maxEnded, err := d.ScanEmbeddableUnits(
		t.Context(), since, includeAutomated, nil, UncappedRunRunes,
		func(u EmbeddableUnit) error {
			got = append(got, u)
			return nil
		})
	require.NoError(t, err)
	return got, maxEnded
}

// The helpers below also exist in coretest. They stay until the last test in
// package db that uses them moves to package db_test.

func dropToolSubstringIndexForTest(t *testing.T, d *DB) {
	t.Helper()
	for _, stmt := range DropToolSubstringSQL() {
		_, err := d.Writer().ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	_, err := d.Writer().ExecContext(t.Context(), "DELETE FROM stats WHERE key=?", ToolSubstringStateKey)
	require.NoError(t, err)
}

// narrowSearchRecencyIndex puts back the index form archives had before the
// wide one.
func narrowSearchRecencyIndex(t *testing.T, d *DB) {
	t.Helper()
	_, err := d.Writer().ExecContext(t.Context(), `
		DROP INDEX idx_sessions_search_recency;
		CREATE INDEX idx_sessions_search_recency
		ON sessions(julianday(COALESCE(ended_at, started_at)) DESC, id ASC)`)
	require.NoError(t, err)
}

func seedRecencyOrderSessions(t *testing.T, d *DB) {
	t.Helper()
	ctx := t.Context()
	day := "2024-03-01T10:00:00Z"
	later := "2024-03-02T10:00:00Z"
	empty := ""
	for _, s := range []Session{
		{ID: "undated", Project: "p"},
		{ID: "empty-end", Project: "p", EndedAt: &empty},
		{ID: "tie-b", Project: "p", StartedAt: &day, EndedAt: &day},
		{ID: "tie-a", Project: "p", StartedAt: &day, EndedAt: &day},
		{ID: "started-only", Project: "p", StartedAt: &later},
		{ID: "ended-later", Project: "p", StartedAt: &day, EndedAt: &later},
	} {
		s.Machine, s.Agent, s.MessageCount, s.UserMessageCount = "m", "claude", 2, 2
		require.NoError(t, d.UpsertSession(ctx, s))
	}
}

// seedSearchSession inserts one session with the given messages
// (role/content pairs) for content-search tests.
func seedSearchSession(t *testing.T, d *DB, id, project string, msgs [][2]string) {
	t.Helper()
	// UserMessageCount > 1 so the session is not treated as one-shot and
	// excluded by the default session-list-parity filter.
	insertSession(t, d, id, project, func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	var out []Message
	for i, rc := range msgs {
		out = append(out, Message{
			SessionID: id, Ordinal: i, Role: rc[0],
			Content: rc[1], Timestamp: "2026-05-20T12:00:0" + itoa(i) + "Z",
		})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, out), "ReplaceSessionMessages")
}

// queryPlanOf returns the EXPLAIN QUERY PLAN detail lines for sql.
func queryPlanOf(t *testing.T, d *DB, sql string, args ...any) string {
	t.Helper()
	return queryPlanDetails(t, d, false, sql, args...)
}

func queryPlanDetails(t *testing.T, d *DB, topLevelOnly bool, sql string, args ...any) string {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(), "EXPLAIN QUERY PLAN "+sql, args...)
	requireNoError(t, err, "EXPLAIN QUERY PLAN")
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		if !topLevelOnly || parent == 0 {
			details = append(details, detail)
		}
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

// scratchStagedResults is a minimal StagedToolResults backed by a real
// scratch SQLite file, so the publish transaction's ATTACH and
// INSERT..SELECT run against genuine cross-database SQL.
type scratchStagedResults struct {
	path   string
	db     *sql.DB
	seq    int64
	closed bool
}

func newScratchStagedResults(t *testing.T) *scratchStagedResults {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "staged-*.sqlite")
	require.NoError(t, err)
	path := f.Name()
	require.NoError(t, f.Close())
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE stage_events (
		    seq INTEGER PRIMARY KEY,
		    tool_use_id TEXT NOT NULL,
		    agent_id TEXT NOT NULL DEFAULT '',
		    subagent_session_id TEXT NOT NULL DEFAULT '',
		    source TEXT NOT NULL,
		    status TEXT NOT NULL,
		    content TEXT NOT NULL,
		    content_length INTEGER NOT NULL,
		    timestamp TEXT NOT NULL DEFAULT '',
		    blanked INTEGER NOT NULL DEFAULT 0
		)`)
	require.NoError(t, err)
	return &scratchStagedResults{path: path, db: db}
}

func (s *scratchStagedResults) AddEvent(
	t *testing.T, toolUseID, content string,
) {
	t.Helper()
	s.seq++
	_, err := s.db.ExecContext(t.Context(),
		`INSERT INTO stage_events (
		     seq, tool_use_id, agent_id, subagent_session_id,
		     source, status, content, content_length, timestamp, blanked
		 ) VALUES (?, ?, '', '', 'function_call_output', '',
		           ?, ?, '', 0)`,
		s.seq, toolUseID, content, len(content),
	)
	require.NoError(t, err)
}

func (s *scratchStagedResults) ResolveSummary(
	context.Context, string,
) (string, int, error) {
	return "", 0, nil
}

func (s *scratchStagedResults) InsertEventsTx(
	ctx context.Context, tx *sql.Tx, sessionID string,
	positions map[string]StagedToolCallPosition,
) error {
	for _, pos := range positions {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tool_result_events (
				session_id, tool_call_message_ordinal, call_index,
				tool_use_id, agent_id, subagent_session_id,
				source, status, content, content_length,
				timestamp, event_index
			)
			SELECT ?, ?, ?, tool_use_id,
			       CASE WHEN agent_id = '' THEN NULL ELSE agent_id END,
			       CASE WHEN subagent_session_id = ''
			            THEN NULL ELSE subagent_session_id END,
			       source, status, content, content_length,
			       CASE WHEN timestamp = '' THEN NULL ELSE timestamp END,
			       row_number() OVER (ORDER BY seq) - 1
			FROM codex_staging.stage_events
			WHERE tool_use_id = ?
			ORDER BY seq`,
			sessionID, pos.Ordinal, pos.CallIndex, pos.ToolUseID,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *scratchStagedResults) Path() string { return s.path }

func (s *scratchStagedResults) Close() error {
	s.closed = true
	return nil
}
