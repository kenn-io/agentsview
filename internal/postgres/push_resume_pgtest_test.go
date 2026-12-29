//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// resumeFixture is a local archive of three sessions, oldest to newest, and
// an empty PG schema to push them to.
type resumeFixture struct {
	pg     *sql.DB
	local  *archivedb.DB
	schema string
}

func newResumeFixture(t *testing.T) resumeFixture {
	t.Helper()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	fresh := takeFreshSchemaCopy(t, pgURL, schema)
	if !fresh {
		cleanNamedPGSchema(t, pgURL, schema)
	}
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	if !fresh {
		require.NoError(t, EnsureSchema(t.Context(), pg, schema))
	}
	return resumeFixture{pg: pg, local: openResumeArchive(t), schema: schema}
}

// openResumeArchive opens a local archive holding three sessions that end a
// month apart.
func openResumeArchive(t *testing.T) *archivedb.DB {
	t.Helper()
	local, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	for id, ended := range map[string]string{
		"old": "2026-01-01T00:00:00Z",
		"mid": "2026-02-01T00:00:00Z",
		"new": "2026-03-01T00:00:00Z",
	} {
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "proj", Machine: "machine", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, local.InsertMessages(t.Context(), []db.Message{{
			SessionID: id, Ordinal: 0, Role: "user", Content: id,
			ContentLength: len(id), Timestamp: ended,
		}}))
	}
	return local
}

// sync returns a pusher that commits one session per batch and records its
// run progress after every batch.
func (f resumeFixture) sync() *Sync {
	return &Sync{
		pg: f.pg, local: f.local, machine: "machine", schema: f.schema,
		schemaDone: true, pushBatchSize: 1,
		fullRunCheckpointInterval: time.Nanosecond,
	}
}

// killedPush runs a push that is killed after its first session batch, the
// way a restart kills a long full push.
func (f resumeFixture) killedPush(t *testing.T) {
	t.Helper()
	s := f.sync()
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	s.afterPushBatch = kill
	_, err := s.Push(ctx, false, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func (f resumeFixture) sessionIDs(t *testing.T) []string {
	t.Helper()
	rows, err := f.pg.QueryContext(t.Context(), `SELECT id FROM sessions ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func (f resumeFixture) messageCTID(t *testing.T, sessionID string) string {
	t.Helper()
	var ctid string
	require.NoError(t, f.pg.QueryRowContext(t.Context(),
		`SELECT ctid::text FROM messages WHERE session_id = $1`, sessionID,
	).Scan(&ctid))
	return ctid
}

// Each process is killed after committing one session. Every restart must
// keep the sessions earlier processes committed, so the push converges, and
// the run must end with every session in PG and nothing left pending.
func TestFullPushResumesAcrossRestarts(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)

	f.killedPush(t)
	assert.Equal(t, []string{"new"}, f.sessionIDs(t), "newest session goes first")
	newCTID := f.messageCTID(t, "new")

	f.killedPush(t)
	assert.Equal(t, []string{"mid", "new"}, f.sessionIDs(t),
		"the second process kept the first process's session")
	midCTID := f.messageCTID(t, "mid")

	res, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.True(t, res.Full)
	assert.Equal(t, "resuming an unfinished full push, started because: backfilling session aliases", res.FullReason)
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, 2, res.SkippedResumed)
	assert.Zero(t, res.Errors)
	assert.Equal(t, []string{"mid", "new", "old"}, f.sessionIDs(t))
	assert.Equal(t, newCTID, f.messageCTID(t, "new"), "committed sessions are not rewritten")
	assert.Equal(t, midCTID, f.messageCTID(t, "mid"), "committed sessions are not rewritten")

	next, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.False(t, next.Full, "the resumed push recorded its completion")
	assert.Zero(t, next.SessionsPushed)
}

// A run recorded against another archive generation is abandoned: sessions
// it committed may predate the change, so every session is pushed again.
func TestFullPushRestartsWhenArchiveChangedSinceInterruption(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.killedPush(t)

	state := f.sync().effectiveSyncState()
	stored, err := state.GetSyncState(t.Context(), fullPushRunStateKey)
	require.NoError(t, err)
	var run fullPushRun
	require.NoError(t, json.Unmarshal([]byte(stored), &run))
	run.ArchiveID = "previous-archive"
	edited, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, state.SetSyncState(t.Context(), fullPushRunStateKey, string(edited)))

	res, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Equal(t, "backfilling session aliases", res.FullReason)
	assert.Equal(t, 3, res.SessionsPushed)
}

// A session the interrupted run committed but that PG lost while the pusher
// was down is pushed again instead of being skipped.
func TestFullPushResumeRepushesSessionsMissingFromPG(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.killedPush(t)
	_, err := f.pg.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = 'new'`)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = 'new'`)
	require.NoError(t, err)

	res, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, res.SessionsPushed)
	assert.Zero(t, res.SkippedResumed)
	assert.Equal(t, []string{"mid", "new", "old"}, f.sessionIDs(t))
}

// interruptingVectorSource runs onDocs before each session export so a test
// can kill a push partway through its vector phase.
type interruptingVectorSource struct {
	*fakeVectorSource
	onDocs func(sessionID string) error
}

func (s interruptingVectorSource) BeginExport(
	ctx context.Context, sessionIDs []string,
) (storage.VectorExport, bool, error) {
	export, ok, err := s.fakeVectorSource.BeginExport(ctx, sessionIDs)
	if err != nil || !ok {
		return export, ok, err
	}
	return interruptingVectorExport{VectorExport: export, onDocs: s.onDocs}, true, nil
}

type interruptingVectorExport struct {
	storage.VectorExport
	onDocs func(sessionID string) error
}

func (e interruptingVectorExport) SessionDocs(
	ctx context.Context, sessionID string,
) ([]storage.VectorPushDoc, string, error) {
	if err := e.onDocs(sessionID); err != nil {
		return nil, "", err
	}
	return e.VectorExport.SessionDocs(ctx, sessionID)
}

// A full push killed during its vector phase resumes there: the sessions and
// the vectors it already pushed are not sent again.
func TestFullPushResumesVectorPhase(t *testing.T) {
	t.Parallel()
	s, local, _ := newVectorPushTestSync(t)
	seedVectorSession(t, local, "A")
	seedVectorSession(t, local, "B")
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	var exported []string
	source := interruptingVectorSource{
		fakeVectorSource: &fakeVectorSource{
			gen:    storage.VectorGenerationInfo{Fingerprint: "fp-resume", Model: "m", Dimension: 4},
			hasGen: true,
			hashes: map[string]string{"A": "ha", "B": "hb"},
			docs: map[string][]storage.VectorPushDoc{
				"A": {vdoc("A", "A#0", 0, "a", "h1", []float32{1, 0, 0, 0})},
				"B": {vdoc("B", "B#0", 0, "b", "h2", []float32{0, 1, 0, 0})},
			},
		},
		onDocs: func(id string) error {
			if len(exported) == 1 {
				kill()
				return ctx.Err()
			}
			exported = append(exported, id)
			return nil
		},
	}
	s.vectorSource = source
	_, err := s.Push(ctx, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, exported, 1)
	interrupted := exported[0]

	exported = nil
	source.onDocs = func(id string) error {
		exported = append(exported, id)
		return nil
	}
	s.vectorSource = source
	res, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Equal(t, "resuming an unfinished full push, started because: backfilling session aliases", res.FullReason)
	assert.Zero(t, res.SessionsPushed)
	assert.Equal(t, 2, res.SkippedResumed)
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Equal(t, 1, res.Vectors.SessionsUnchanged)
	assert.Len(t, exported, 1)
	assert.NotContains(t, exported, interrupted)
}

// An explicit full push starts over instead of resuming an unfinished one,
// and its reason says it discarded that run only when one was waiting.
func TestRequestedFullPushDiscardsUnfinishedRun(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.killedPush(t)

	res, err := f.sync().Push(t.Context(), true, nil)
	require.NoError(t, err)
	assert.True(t, res.Full)
	assert.Equal(t, "requested; discarded an unfinished full push", res.FullReason)
	assert.Equal(t, 3, res.SessionsPushed)
	assert.Zero(t, res.SkippedResumed)

	again, err := f.sync().Push(t.Context(), true, nil)
	require.NoError(t, err)
	assert.True(t, again.Full)
	assert.Empty(t, again.FullReason, "nothing was discarded")
}

// The CLI resyncs the local archive before a --full push. The rebuilt
// archive is a new generation, so the unfinished run cannot resume there, but
// the push still reports that --full discarded it.
func TestRequestedFullPushAfterResyncReportsDiscardedRun(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.killedPush(t)

	resynced := openResumeArchive(t)
	require.NoError(t, resynced.CopySyncStateFrom(t.Context(), f.local.Path()))
	before, err := f.local.GetDatabaseID(t.Context())
	require.NoError(t, err)
	after, err := resynced.GetDatabaseID(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, before, after, "a resync starts a new archive generation")
	f.local = resynced

	res, err := f.sync().Push(t.Context(), true, nil)
	require.NoError(t, err)
	assert.True(t, res.Full)
	assert.Equal(t, "requested; discarded an unfinished full push", res.FullReason)
	assert.Equal(t, 3, res.SessionsPushed)
	assert.Zero(t, res.SkippedResumed)
}

// A full push that ended with session errors does not keep later pushes
// full once nothing else requires one; they go back to incremental.
func TestErroredFullPushRunDroppedWhenNoFullPushRequired(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	first, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, first.Errors)

	// Reject the full push's upsert while allowing audit stamp updates.
	_, err = f.pg.ExecContext(t.Context(),
		`CREATE FUNCTION reject_old() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'synthetic session publication failure'; END $$;
 CREATE TRIGGER reject_old BEFORE INSERT ON sessions
 FOR EACH ROW WHEN (NEW.id = 'old') EXECUTE FUNCTION reject_old()`)
	require.NoError(t, err)
	errored, err := f.sync().Push(t.Context(), true, nil)
	require.NoError(t, err)
	require.NotZero(t, errored.Errors)
	state := f.sync().effectiveSyncState()
	stored, err := state.GetSyncState(t.Context(), fullPushRunStateKey)
	require.NoError(t, err)
	require.NotEmpty(t, stored, "the errored run stays recorded")

	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER reject_old ON sessions; DROP FUNCTION reject_old()`)
	require.NoError(t, err)
	next, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.False(t, next.Full)
	assert.Empty(t, next.FullReason)
	stored, err = state.GetSyncState(t.Context(), fullPushRunStateKey)
	require.NoError(t, err)
	assert.Empty(t, stored, "the errored run record is cleared")
}

// An incremental push touching every session (as after a quality_signal_version
// or data_version upgrade) checkpoints committed batches so interruptions
// resume from persisted progress instead of restarting from zero.
func TestIncrementalPushResumesAcrossRestarts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newResumeFixture(t)

	// Initial push completes cleanly and establishes last_push_at.
	first, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, first.SessionsPushed)
	require.Zero(t, first.Errors)

	state := f.sync().effectiveSyncState()
	beforeLastPush, err := state.GetSyncState(ctx, "last_push_at")
	require.NoError(t, err)
	require.NotEmpty(t, beforeLastPush)

	newCTID := f.messageCTID(t, "new")
	midCTID := f.messageCTID(t, "mid")
	oldCTID := f.messageCTID(t, "old")

	// Simulate an upgrade bumping quality_signal_version and data_version
	// across all three sessions without changing message content.
	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, f.local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
			Outcome:           "completed",
			OutcomeConfidence: "high",
			QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		}))
		require.NoError(t, f.local.SetSessionDataVersion(ctx, id, db.CurrentDataVersion()))
	}

	// Pass 1: interrupted after committing the newest session.
	f.killedPush(t)
	savedProgress, err := state.GetSyncState(ctx, incrementalPushRunStateKey)
	require.NoError(t, err)
	require.NotEmpty(t, savedProgress, "interrupted incremental push must persist progress")
	stillLastPush, err := state.GetSyncState(ctx, "last_push_at")
	require.NoError(t, err)
	assert.Equal(t, beforeLastPush, stillLastPush, "last_push_at must not advance before completion")

	var newVer, midVer, oldVer int
	require.NoError(t, f.pg.QueryRowContext(ctx, `SELECT quality_signal_version FROM sessions WHERE id = 'new'`).Scan(&newVer))
	require.NoError(t, f.pg.QueryRowContext(ctx, `SELECT quality_signal_version FROM sessions WHERE id = 'mid'`).Scan(&midVer))
	require.NoError(t, f.pg.QueryRowContext(ctx, `SELECT quality_signal_version FROM sessions WHERE id = 'old'`).Scan(&oldVer))
	assert.Equal(t, db.CurrentQualitySignalVersion, newVer, "first batch committed to PG")
	assert.Zero(t, midVer, "remaining batches not yet pushed")
	assert.Zero(t, oldVer, "remaining batches not yet pushed")

	// Pass 2: interrupted after committing the second session.
	var secondProgress []storage.PushProgress
	s2 := f.sync()
	ctx2, kill2 := context.WithCancel(ctx)
	defer kill2()
	s2.afterPushBatch = kill2
	_, err = s2.Push(ctx2, false, func(p storage.PushProgress) {
		if p.Phase == "" {
			secondProgress = append(secondProgress, p)
		}
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, secondProgress, 1)
	assert.Equal(t, 2, secondProgress[0].SessionsTotal, "resumed pass only counts remaining sessions")
	assert.Equal(t, 1, secondProgress[0].SessionsDone)

	// Pass 3: completes the final remaining session.
	res, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, res.Full)
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, 2, res.SkippedResumed)
	assert.Zero(t, res.MessagesPushed, "metadata-only upgrade must not rewrite messages")
	assert.Zero(t, res.Errors)

	assert.Equal(t, newCTID, f.messageCTID(t, "new"), "messages must not be rewritten")
	assert.Equal(t, midCTID, f.messageCTID(t, "mid"), "messages must not be rewritten")
	assert.Equal(t, oldCTID, f.messageCTID(t, "old"), "messages must not be rewritten")

	clearedProgress, err := state.GetSyncState(ctx, incrementalPushRunStateKey)
	require.NoError(t, err)
	assert.Empty(t, clearedProgress, "completed incremental push must clear progress record")

	// Pass 4: steady-state push has nothing left to send.
	next, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, next.Full)
	assert.Zero(t, next.SessionsPushed)
	assert.Zero(t, next.SkippedResumed)
}

// A session committed before an incremental interruption that changes locally
// before the resumed run must be re-pushed with its updated data.
func TestIncrementalPushResumeRepushesLocallyModifiedSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newResumeFixture(t)

	first, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, first.SessionsPushed)

	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, f.local.SetSessionDataVersion(ctx, id, db.CurrentDataVersion()))
	}

	// Interrupt after committing "new".
	f.killedPush(t)

	// Modify "new" locally before resuming.
	require.NoError(t, f.local.RefreshSessionName(ctx, "new", new("updated after interrupt")))

	res, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, res.Full)
	assert.Equal(t, 3, res.SessionsPushed, "modified session must not be skipped on resume")
	assert.Zero(t, res.SkippedResumed)

	var sessionName sql.NullString
	require.NoError(t, f.pg.QueryRowContext(ctx, `SELECT session_name FROM sessions WHERE id = 'new'`).Scan(&sessionName))
	assert.Equal(t, "updated after interrupt", sessionName.String)
}

// A session committed before an incremental interruption that PG subsequently
// lost must be re-pushed rather than skipped on resume.
func TestIncrementalPushResumeRepushesSessionDeletedFromPG(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newResumeFixture(t)

	first, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, first.SessionsPushed)

	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, f.local.SetSessionDataVersion(ctx, id, db.CurrentDataVersion()))
	}

	f.killedPush(t)
	_, err = f.pg.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 'new'`)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'new'`)
	require.NoError(t, err)

	res, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, res.Full)
	assert.Equal(t, 3, res.SessionsPushed)
	assert.Zero(t, res.SkippedResumed)
	assert.Equal(t, []string{"mid", "new", "old"}, f.sessionIDs(t))
}

// Terminating the pushing backend mid-batch (SQLSTATE 57P01, as happens on a
// PostgreSQL hub restart) must retry the batch inside the same pass instead of
// aborting the run or counting the sessions as errored.
func TestPushRetriesTransientConnectionTermination57P01(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const schema = "push_retry_57p01"
	const appName = "agentsview_test_retry_57p01"
	pgURL := testPGSchemaURL(t, schema)
	cleanNamedPGSchema(t, pgURL, schema)

	adminPG, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminPG.Close() })
	require.NoError(t, EnsureSchema(ctx, adminPG, schema))

	pushURL, err := appendConnParams(pgURL, map[string]string{"application_name": appName})
	require.NoError(t, err)
	pushPG, err := Open(ctx, pushURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pushPG.Close() })
	// Pin the pusher pool to a single backend so pg_terminate_backend is
	// guaranteed to kill the active batch transaction rather than an idle conn.
	pushPG.SetMaxOpenConns(1)

	local := openResumeArchive(t)
	syncer := &Sync{
		pg: pushPG, local: local, machine: "machine", schema: schema,
		schemaDone: true, pushBatchSize: 3,
		pushBatchRetryMaxTries: 4,
		pushBatchRetryBackoff:  func() backoff.BackOff { return &backoff.ZeroBackOff{} },
	}
	first, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, first.SessionsPushed)

	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
			Outcome:           "completed",
			OutcomeConfidence: "high",
			QualitySignals:    db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		}))
	}

	var attempts atomic.Int32
	var terminatedCount int
	var terminateErr error
	syncer.beforeExistingSessionBatch = func() {
		if attempts.Add(1) == 1 {
			terminateErr = adminPG.QueryRowContext(ctx,
				`SELECT COUNT(*) FILTER (WHERE pg_terminate_backend(pid))
				 FROM pg_stat_activity
				 WHERE application_name = $1 AND pid <> pg_backend_pid()`,
				appName,
			).Scan(&terminatedCount)
		}
	}

	res, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, terminateErr, "pg_terminate_backend query must succeed")
	require.Equal(t, 1, terminatedCount, "expected to terminate the active pushing backend")
	assert.Equal(t, 3, res.SessionsPushed)
	assert.Zero(t, res.Errors)
	// All 3 sessions fit in one batch (pushBatchSize == 3): attempt 1 is
	// terminated with 57P01 and attempt 2 succeeds as a single retried batch.
	// Falling back to sequential writes would leave attempts == 1; falling back
	// to individual-session retries would produce attempts == 4.
	assert.Equal(t, int32(2), attempts.Load(), "interrupted batch must retry once as a whole batch")

	for _, id := range []string{"old", "mid", "new"} {
		var version int
		require.NoError(t, adminPG.QueryRowContext(ctx, `SELECT quality_signal_version FROM sessions WHERE id = $1`, id).Scan(&version))
		assert.Equal(t, db.CurrentQualitySignalVersion, version, id)
	}
}

// A completed --full push must clear any leftover incremental push checkpoint
// so a later incremental push cannot skip sessions against stale checkpoint state.
func TestIncrementalPushCheckpointClearedByFullPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newResumeFixture(t)

	seed, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, seed.SessionsPushed)

	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, f.local.SetSessionDataVersion(ctx, id, db.CurrentDataVersion()))
	}

	f.killedPush(t)

	saved, err := f.local.GetSyncState(ctx, incrementalPushRunStateKey)
	require.NoError(t, err)
	require.NotEmpty(t, saved, "interrupted incremental push should save a checkpoint")

	fullRes, err := f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	assert.True(t, fullRes.Full)
	assert.Zero(t, fullRes.Errors)

	cleared, err := f.local.GetSyncState(ctx, incrementalPushRunStateKey)
	require.NoError(t, err)
	assert.Empty(t, cleared, "completed full push must clear incremental push checkpoint")
}
