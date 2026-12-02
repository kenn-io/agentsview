//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/storage"
)

// resumeFixture is a local archive of three sessions, oldest to newest, and
// an empty PG schema to push them to.
type resumeFixture struct {
	pg     *sql.DB
	local  *db.DB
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
func openResumeArchive(t *testing.T) *db.DB {
	t.Helper()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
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

func TestFullPushResumeClearsRefusalAndPublishesPendingVectors(t *testing.T) {
	t.Parallel()
	s, local, pg := newVectorPushTestSync(t)
	seedVectorSession(t, local, "held")
	s.fullRunCheckpointInterval = time.Nanosecond
	source := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "resume-refusal", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"held": "old"},
		docs: map[string][]storage.VectorPushDoc{
			"held": {vdoc("held", "held#0", 0, "old", "old", []float32{1, 0, 0, 0})},
		},
	}
	s.vectorSource = source
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)

	installRefusal(t, pg, "NEW.id = 'held'")
	name := "changed"
	require.NoError(t, local.RefreshSessionName(t.Context(), "held", &name))
	source.hashes["held"] = "new"
	source.docs["held"] = []storage.VectorPushDoc{
		vdoc("held", "held#0", 0, "new", "new", []float32{0, 1, 0, 0}),
	}
	for range setAsideLimit {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 1, result.Errors)
	}
	entries, err := readSetAsideSessions(t.Context(), local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["held"].Failures)

	_, err = pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	s.afterPushBatch = cancel
	interrupted, err := s.Push(ctx, true, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, interrupted.SessionsPushed)
	entries, err = readSetAsideSessions(t.Context(), local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["held"].Failures,
		"the interrupted push hasn't saved its cleared refusal state")

	restarted := &Sync{
		pg: pg, local: local, machine: "test-machine", schema: vectorPushTestSchema,
		schemaDone: true, vectorSource: source,
		fullRunCheckpointInterval: time.Nanosecond,
	}
	resumed, err := restarted.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.True(t, resumed.Full)
	require.Equal(t, 1, resumed.SkippedResumed)
	require.Zero(t, resumed.Errors)
	entries, err = readSetAsideSessions(t.Context(), local)
	require.NoError(t, err)
	require.Empty(t, entries)
	status, err := (Backend{}).Status(t.Context(), local, storage.ConfiguredReplica{Target: storage.ReplicaTarget{
		URL: testPGSchemaURL(t, vectorPushTestSchema), Schema: vectorPushTestSchema,
		MachineName: "test-machine", AllowInsecure: true,
	}}, nil, nil)
	require.NoError(t, err)
	for _, row := range status.Rows {
		assert.NotEqual(t, "Set aside:", row.Label)
	}
	require.Equal(t, 1, resumed.Vectors.SessionsPushed)
	require.Empty(t, resumed.Vectors.DeferredSessionIDs)

	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = 'held#0'`,
	).Scan(&content))
	require.Equal(t, "new", content)
}

func TestRequestedFullPushResumeRetriesUnchangedHeldSession(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)

	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	installRefusal(t, f.pg, "NEW.id = 'mid'")
	pushUntilSetAside(t, s, 1)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["mid"].Failures)

	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	s.afterPushBatch = cancel
	interrupted, err := s.Push(ctx, true, nil)
	cancel()
	s.afterPushBatch = nil
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, interrupted.SessionsPushed)

	resumed, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.True(t, resumed.Full)
	require.Equal(t, 1, resumed.SkippedResumed)
	require.Zero(t, resumed.Errors)
	entries, err = readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Empty(t, entries)

	var publishedName string
	require.NoError(t, f.pg.QueryRowContext(t.Context(),
		`SELECT session_name FROM sessions WHERE id = 'mid'`,
	).Scan(&publishedName))
	require.Equal(t, name, publishedName)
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

func TestPushSetsAsideRefusedSession(t *testing.T) {
	t.Run("status and retry", pushSetsAsideRefusedSession)
}

func pushSetsAsideRefusedSession(t *testing.T) {
	f := newResumeFixture(t)
	require.NoError(t, f.local.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
		SessionID: "new", Project: "proj", Machine: "machine", RootPath: "/workspace/proj",
		GitRemote: "https://example.com/team/proj.git", ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}))
	_, err := f.local.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine: "machine", PathPrefix: "/workspace/proj", Layout: db.WorktreeMappingLayoutExplicit, Project: "proj", Enabled: true,
	})
	require.NoError(t, err)
	installRefusal(t, f.pg, "NEW.id = 'mid'")
	s := f.sync()
	for i := 0; i < 3; i++ {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, result.Errors)
		watermark, err := f.local.GetSyncState(t.Context(), "last_push_at")
		require.NoError(t, err)
		assert.Empty(t, watermark)
	}
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Errors)
	for _, table := range []string{"source_project_identity_observations", "source_worktree_project_mappings"} {
		var count int
		require.NoError(t, f.pg.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count))
		assert.Equal(t, 1, count, table)
	}
	watermark, err := f.local.GetSyncState(t.Context(), "last_push_at")
	require.NoError(t, err)
	assert.NotEmpty(t, watermark)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	assert.Equal(t, 3, entries["mid"].Failures)
	assert.Contains(t, entries["mid"].LastError, "refused")
	status, err := (Backend{}).Status(t.Context(), f.local, storage.ConfiguredReplica{Target: storage.ReplicaTarget{
		URL: testPGSchemaURL(t, f.schema), Schema: f.schema, MachineName: "machine", AllowInsecure: true,
	}}, nil, nil)
	require.NoError(t, err)
	require.Len(t, status.Rows, 5)
	assert.Equal(t, "Set aside:", status.Rows[4].Label)
	assert.Equal(t, "mid (since "+entries["mid"].Since.UTC().Format(time.RFC3339Nano)+"): "+entries["mid"].LastError, status.Rows[4].Value)
	result, err = s.Push(t.Context(), true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Errors)
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	sess, err := f.local.GetSession(t.Context(), "mid")
	require.NoError(t, err)
	require.NotNil(t, sess)
	sess.Project = "changed"
	require.NoError(t, f.local.UpsertSession(t.Context(), *sess))
	result, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Errors)
	assert.Equal(t, 1, result.SessionsPushed)
	entries, err = readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
