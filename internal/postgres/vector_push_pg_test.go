//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

// fakeVectorSource is an in-memory storage.VectorPushSource whose generation, aggregate
// hashes, and per-session docs are mutated between pushes to drive the delta,
// eviction, and cross-generation cases. genOverride, when set, replaces the
// nth BeginExport answer (1-based call count) so a test can change the source
// between the push's initial scoped export and any promoted full re-export.
// exportHashes, when set, overrides the per-session hash SessionDocs returns
// (simulating a local index that changed between the delta scan and the
// export); by default SessionDocs echoes the delta-scan hash so pushes
// proceed.
type fakeVectorSource struct {
	gen          storage.VectorGenerationInfo
	hasGen       bool
	hashes       map[string]string
	docs         map[string][]storage.VectorPushDoc
	exportHashes map[string]string
	docsCalls    map[string]int // per-session SessionDocs invocation count
	genCalls     int
	genOverride  func(call int, sessionIDs []string) (storage.VectorGenerationInfo, bool, error)
	genScopes    [][]string // sessionIDs of each Generation call
	hashScopes   [][]string // sessionIDs of each SessionDocHashes call
}

func (f *fakeVectorSource) BeginExport(
	ctx context.Context, sessionIDs []string,
) (storage.VectorExport, bool, error) {
	f.genCalls++
	f.genScopes = append(f.genScopes, append([]string(nil), sessionIDs...))
	gen, ok, err := f.gen, f.hasGen, error(nil)
	if f.genOverride != nil {
		gen, ok, err = f.genOverride(f.genCalls, sessionIDs)
	}
	if err != nil || !ok {
		return nil, ok, err
	}
	return &fakeVectorExport{source: f, gen: gen}, true, nil
}

type fakeVectorExport struct {
	source *fakeVectorSource
	gen    storage.VectorGenerationInfo
	closed bool
}

func (e *fakeVectorExport) Generation() storage.VectorGenerationInfo { return e.gen }

func (e *fakeVectorExport) SessionDocHashes(
	ctx context.Context, sessionIDs []string,
) (map[string]string, error) {
	e.source.hashScopes = append(e.source.hashScopes, append([]string(nil), sessionIDs...))
	if sessionIDs == nil {
		return e.source.hashes, nil
	}
	out := make(map[string]string, len(sessionIDs))
	for _, id := range sessionIDs {
		if h, ok := e.source.hashes[id]; ok {
			out[id] = h
		}
	}
	return out, nil
}

func (e *fakeVectorExport) SessionDocs(
	ctx context.Context, id string,
) ([]storage.VectorPushDoc, string, error) {
	f := e.source
	if f.docsCalls == nil {
		f.docsCalls = make(map[string]int)
	}
	f.docsCalls[id]++
	if hash, ok := f.exportHashes[id]; ok {
		return f.docs[id], hash, nil
	}
	return f.docs[id], f.hashes[id], nil
}

func (e *fakeVectorExport) Close() error { e.closed = true; return nil }

// newVectorPushTestSync creates a fresh schema with the base + vector tables
// and returns a Sync wired to a local SQLite DB. It skips the test when the
// pgvector extension is unavailable, since the whole phase no-ops there.
// vectorPushTestSchema is the schema newVectorPushTestSync pushes into.
const vectorPushTestSchema = "agentsview_vector_push_test"

func newVectorPushTestSync(t *testing.T) (*Sync, *archivedb.DB, *sql.DB) {
	t.Helper()
	const schema = vectorPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	t.Cleanup(func() { _ = pg.Close() })

	ctx := t.Context()
	if !takeFreshSchemaCopy(t, pgURL, schema) {
		_, err = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		require.NoError(t, err, "drop schema")
		require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")
	}

	unavailable, err := ensureVectorBaseSchemaPG(ctx, pg)
	require.NoError(t, err, "ensureVectorBaseSchemaPG")
	if unavailable != "" {
		t.Skip(unavailable)
	}

	localDB, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err, "db.Open")
	t.Cleanup(func() { _ = localDB.Close() })

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}
	return sync, localDB, pg
}

// seedVectorSession inserts a minimal session with one message so that a Push
// creates a PG sessions row carrying this pusher's owner marker.
func seedVectorSession(t *testing.T, localDB *archivedb.DB, id string) {
	t.Helper()
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:               id,
		Project:          "proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}), "UpsertSession "+id)
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     id,
		Ordinal:       0,
		Role:          "user",
		Content:       id,
		ContentLength: len(id),
	}}), "InsertMessages "+id)
}

// seedVectorSessionProject inserts a minimal session under the given project so
// the PG sessions row carries a project the vector push filter can scope on.
func seedVectorSessionProject(t *testing.T, localDB *archivedb.DB, id, project string) {
	t.Helper()
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:               id,
		Project:          project,
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}), "UpsertSession "+id)
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     id,
		Ordinal:       0,
		Role:          "user",
		Content:       id,
		ContentLength: len(id),
	}}), "InsertMessages "+id)
}

// vdoc builds a storage.VectorPushDoc with the supplied embeddings as consecutive
// chunks (chunk_index 0..n-1).
func vdoc(
	sessionID, docKey string, ordinal int,
	content, hash string, chunks ...[]float32,
) storage.VectorPushDoc {
	d := storage.VectorPushDoc{
		DocKey:      docKey,
		SessionID:   sessionID,
		Ordinal:     ordinal,
		OrdinalEnd:  ordinal,
		OffsetsJSON: "[]",
		Content:     content,
		ContentHash: hash,
	}
	for i, emb := range chunks {
		d.Chunks = append(d.Chunks, storage.VectorPushChunk{ChunkIndex: i, Embedding: emb})
	}
	return d
}

func countRows(t *testing.T, pg *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, pg.QueryRowContext(t.Context(), query, args...).Scan(&n), "count: "+query)
	return n
}

// docOrdinal returns the current ordinal of the doc_key's vector_documents row.
func docOrdinal(t *testing.T, pg *sql.DB, docKey string) int {
	t.Helper()
	var ord int
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT ordinal FROM vector_documents WHERE doc_key = $1`, docKey,
	).Scan(&ord), "ordinal of "+docKey)
	return ord
}

// TestVectorPushChangeScoped pins the change-scoped contract end to end: a
// scoped push reads local hashes and PG state only for its changed
// relational sessions, updates exactly those, and leaves vector-only
// changes and PG-only orphan rows for the next generation-wide push.
func TestVectorPushChangeScoped(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-scoped", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha1", "B": "hb1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "ha1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "c2", "hb1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")
	require.Equal(t, 2, res.Vectors.SessionsPushed)

	var genID int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`,
		"fp-scoped",
	).Scan(&genID), "generation id")

	// A PG-only state row no local session backs: eviction fodder that a
	// scoped push must not touch.
	_, err = pg.ExecContext(t.Context(), `
INSERT INTO vector_push_state (generation_id, session_id, doc_agg_hash)
VALUES ($1, 'orphan', 'stale')`, genID)
	require.NoError(t, err, "seed orphan state row")

	// A changes relationally and in the vector source; B changes only in
	// the vector source (e.g. an embeddings build finishing later).
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:               "A",
		Project:          "proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     2,
		UserMessageCount: 2,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}), "reupsert A")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     "A",
		Ordinal:       1,
		Role:          "user",
		Content:       "A follow-up",
		ContentLength: 11,
	}}), "second message A")
	// InsertMessages touches no sync_marker signal, so advance A's marker
	// the way real ingestion does for a relational change; without this A
	// stays below the baseline watermark and the scoped push selects nothing.
	require.NoError(t, localDB.BumpLocalModifiedAt(t.Context(), "A"), "advance A sync marker")
	src.hashes = map[string]string{"A": "ha2", "B": "hb2"}
	src.docs = map[string][]storage.VectorPushDoc{
		"A": {vdoc("A", "A#0", 0, "c1b", "ha2", []float32{0, 0, 1, 0})},
		"B": {vdoc("B", "B#0", 0, "c2b", "hb2", []float32{0, 0, 0, 1})},
	}
	src.hashScopes = nil

	res, err = sync.PushWithOptions(ctx, storage.PushOptions{
		ScopeVectorsToChangedSessions: true,
	}, nil)
	require.NoError(t, err, "scoped Push")
	assert.False(t, res.Vectors.Skipped)
	assert.Equal(t, 1, res.Vectors.SessionsPushed,
		"only the relationally changed session pushes")

	require.Len(t, src.hashScopes, 1, "one scoped hash read")
	assert.Equal(t, []string{"A"}, src.hashScopes[0],
		"local hash read must be scoped to the changed session")

	var aggHash string
	require.NoError(t, pg.QueryRowContext(t.Context(), `
SELECT doc_agg_hash FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'A'`, genID,
	).Scan(&aggHash))
	assert.Equal(t, "ha2", aggHash, "A's state row updates")
	require.NoError(t, pg.QueryRowContext(t.Context(), `
SELECT doc_agg_hash FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'B'`, genID,
	).Scan(&aggHash))
	assert.Equal(t, "hb1", aggHash,
		"B's vector-only change waits for the next generation-wide push")
	assert.Equal(t, 1, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'orphan'`, genID),
		"a scoped push must not evict PG-only rows")

	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "generation-wide Push")
	require.NoError(t, pg.QueryRowContext(t.Context(), `
SELECT doc_agg_hash FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'B'`, genID,
	).Scan(&aggHash))
	assert.Equal(t, "hb2", aggHash,
		"the generation-wide push reconciles the vector-only change")
	assert.Equal(t, 0, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'orphan'`, genID),
		"the generation-wide push evicts the orphan row")
}

// TestVectorPushChangeScopedResumesInterruptedIncrementalPush pins that when a
// change-scoped push (such as automatic watch sync) resumes an interrupted
// incremental push within an established vector generation, sessions already
// committed before the interruption still belong to vectorScope so their
// vectors update instead of staying stale until the next full reconciliation.
func TestVectorPushChangeScopedResumesInterruptedIncrementalPush(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	seedVectorSession(t, localDB, "C")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-resume-scoped", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha1", "B": "hb1", "C": "hc1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "ha1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "c2", "hb1", []float32{0, 1, 0, 0})},
			"C": {vdoc("C", "C#0", 0, "c3", "hc1", []float32{0, 0, 1, 0})},
		},
	}
	sync.vectorSource = src

	baseline, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")
	require.Equal(t, 3, baseline.Vectors.SessionsPushed)

	var genID int64
	require.NoError(t, pg.QueryRowContext(ctx,
		`SELECT id FROM vector_generations WHERE fingerprint = $1`,
		"fp-resume-scoped",
	).Scan(&genID), "generation id")

	// Seed an orphan state row and a vector-only change on C so the test
	// proves the resumed push stays change-scoped within genID.
	_, err = pg.ExecContext(ctx, `
INSERT INTO vector_push_state (generation_id, session_id, doc_agg_hash)
VALUES ($1, 'orphan', 'stale')`, genID)
	require.NoError(t, err, "seed orphan state row")

	for _, id := range []string{"A", "B"} {
		require.NoError(t, localDB.InsertMessages(ctx, []db.Message{{
			SessionID:     id,
			Ordinal:       1,
			Role:          "user",
			Content:       id + " follow-up",
			ContentLength: len(id) + 10,
		}}), "second message "+id)
		require.NoError(t, localDB.BumpLocalModifiedAt(ctx, id), "advance "+id+" sync marker")
	}
	src.hashes = map[string]string{"A": "ha2", "B": "hb2", "C": "hc2"}
	src.docs = map[string][]storage.VectorPushDoc{
		"A": {vdoc("A", "A#0", 0, "c1b", "ha2", []float32{0, 0, 1, 0})},
		"B": {vdoc("B", "B#0", 0, "c2b", "hb2", []float32{0, 0, 0, 1})},
		"C": {vdoc("C", "C#0", 0, "c3b", "hc2", []float32{1, 0, 0, 1})},
	}

	// Simulate an interrupted one-shot incremental push that commits one
	// session and checkpoints progress before reaching pushVectors.
	oneShot := &Sync{
		pg:            pg,
		local:         localDB,
		machine:       sync.machine,
		schema:        sync.schema,
		schemaDone:    true,
		vectorSource:  src,
		pushBatchSize: 1,
	}
	pushCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	oneShot.afterPushBatch = cancel
	_, err = oneShot.Push(pushCtx, false, nil)
	require.ErrorIs(t, err, context.Canceled)

	for id, want := range map[string]string{"A": "ha1", "B": "hb1"} {
		var aggHash string
		require.NoError(t, pg.QueryRowContext(ctx, `
SELECT doc_agg_hash FROM vector_push_state
 WHERE generation_id = $1 AND session_id = $2`, genID, id,
		).Scan(&aggHash))
		require.Equal(t, want, aggHash, "interrupted push must not have updated "+id+" vectors yet")
	}

	// A fresh pusher (as in automatic watch sync) resumes with a change-scoped
	// vector pass against the already-reconciled generation.
	src.hashScopes = nil
	resumed := &Sync{
		pg:           pg,
		local:        localDB,
		machine:      sync.machine,
		schema:       sync.schema,
		schemaDone:   true,
		vectorSource: src,
	}
	res, err := resumed.PushWithOptions(ctx, storage.PushOptions{
		ScopeVectorsToChangedSessions:  true,
		LastReconciledVectorGeneration: genID,
	}, nil)
	require.NoError(t, err, "scoped resume Push")
	assert.Equal(t, 1, res.SkippedResumed, "session committed before interruption is skipped relationally")
	assert.Equal(t, 1, res.SessionsPushed, "remaining session is pushed relationally")
	assert.False(t, res.Vectors.Skipped)
	assert.Equal(t, 2, res.Vectors.SessionsPushed,
		"both the resumed-and-skipped session and remaining session must push vectors")

	require.Len(t, src.hashScopes, 1, "one scoped hash read")
	assert.ElementsMatch(t, []string{"A", "B"}, src.hashScopes[0],
		"vectorScope must include sessions committed before the interruption")

	for id, want := range map[string]string{"A": "ha2", "B": "hb2", "C": "hc1"} {
		var aggHash string
		require.NoError(t, pg.QueryRowContext(ctx, `
SELECT doc_agg_hash FROM vector_push_state
 WHERE generation_id = $1 AND session_id = $2`, genID, id,
		).Scan(&aggHash))
		assert.Equal(t, want, aggHash, "vector_push_state for "+id)
	}
	assert.Equal(t, 1, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'orphan'`, genID),
		"scoped resume must stay change-scoped and leave orphan rows intact")
}

// TestVectorPushGenerationSwitchPromotesScopedPush pins that a scoped push
// whose last-reconciled fingerprint differs from the active generation
// promotes to a generation-wide reconciliation. Without it a re-embed would
// register the new generation and write only the changed session's chunks,
// leaving search reading an incomplete generation until the interval floor.
func TestVectorPushGenerationSwitchPromotesScopedPush(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp1", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")
	require.Equal(t, 2, res.Vectors.SessionsPushed)
	gen1 := res.Vectors.GenerationID
	require.NotZero(t, gen1, "baseline records the reconciled generation id")

	// The embedding generation changes: a new fingerprint with fresh
	// per-session docs across the whole corpus.
	src.gen = storage.VectorGenerationInfo{Fingerprint: "fp2", Model: "m", Dimension: 4}
	src.hashes = map[string]string{"A": "a2", "B": "b2"}
	src.docs = map[string][]storage.VectorPushDoc{
		"A": {vdoc("A", "A#0", 0, "ca2", "a2", []float32{0, 0, 1, 0})},
		"B": {vdoc("B", "B#0", 0, "cb2", "b2", []float32{0, 0, 0, 1})},
	}
	src.hashScopes = nil

	// A scoped push limited to the one relationally changed session, still
	// carrying the old generation id, must promote to generation-wide and
	// fill the whole fp2 generation rather than register it with only A's
	// chunks.
	vres, err := sync.pushVectors(ctx, false, []string{"A"}, gen1, nil, nil)
	require.NoError(t, err, "scoped push across a generation switch")
	assert.Equal(t, 2, vres.SessionsPushed,
		"the whole new generation is reconciled, not just the changed session")

	require.Len(t, src.hashScopes, 1, "one hash read")
	assert.Nil(t, src.hashScopes[0],
		"promotion reads the whole generation, not the changed subset")

	var gen2 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp2",
	).Scan(&gen2), "fp2 generation id")
	assert.NotEqual(t, gen1, gen2, "the new fingerprint got a new generation id")
	assert.Equal(t, gen2, vres.GenerationID, "the push reconciled the new generation")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, gen2),
		"both sessions have state rows under the new generation")
}

// TestVectorPushRecreatedGenerationPromotesScopedPush pins that a scoped push
// promotes to generation-wide when PG has lost the active generation (a reset
// or admin drop) even though the source fingerprint is unchanged, so an
// in-memory fingerprint memo cannot leave the recreated generation populated
// with only the changed session's chunks.
func TestVectorPushRecreatedGenerationPromotesScopedPush(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp1", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")

	var gen1 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp1",
	).Scan(&gen1), "gen1 id")

	// PG loses the generation while the source keeps the same fingerprint, so
	// a fingerprint memo would still match; only the generation id changes.
	for _, q := range []string{
		`DELETE FROM vector_push_state WHERE generation_id = $1`,
		`DELETE FROM vector_generation_machines WHERE generation_id = $1`,
		`DELETE FROM vector_generations WHERE id = $1`,
	} {
		_, err := pg.ExecContext(t.Context(), q, gen1)
		require.NoError(t, err, q)
	}
	src.hashScopes = nil

	// A scoped push still carrying the old generation id must notice the
	// active id changed and reconcile the whole corpus, not just the one
	// changed session.
	vres, err := sync.pushVectors(ctx, false, []string{"A"}, gen1, nil, nil)
	require.NoError(t, err, "scoped push after generation drop")
	assert.Equal(t, 2, vres.SessionsPushed,
		"the recreated generation is fully populated, not just the changed session")
	require.Len(t, src.hashScopes, 1)
	assert.Nil(t, src.hashScopes[0],
		"promotion reads the whole generation, not the changed subset")

	var gen2 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp1",
	).Scan(&gen2), "recreated generation id")
	assert.NotEqual(t, gen1, gen2, "the generation row was recreated with a new id")
	assert.Equal(t, gen2, vres.GenerationID, "the push reconciled the recreated generation")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, gen2),
		"both sessions have state rows under the recreated generation")
}

// TestVectorPushRecreatedTablesReusedIDPromotesScopedPush pins the promotion
// when a reset recreates the vector tables themselves, not just their rows:
// the restarted id sequence hands the recreated generation the memoized id,
// so the id comparison passes and only the machine push record — wiped in
// the same reset — reveals the new incarnation.
func TestVectorPushRecreatedTablesReusedIDPromotesScopedPush(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp1", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")

	var gen1 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp1",
	).Scan(&gen1), "gen1 id")

	// The vector tables are dropped and recreated (the relational sync
	// marker is untouched), restarting the id sequence so the unchanged
	// fingerprint re-registers under the memoized id.
	for _, q := range []string{
		`DROP TABLE IF EXISTS ` + vectorChunkTable(gen1),
		`DROP TABLE IF EXISTS vector_push_state`,
		`DROP TABLE IF EXISTS vector_generation_machines`,
		`DROP TABLE IF EXISTS vector_documents`,
		`DROP TABLE IF EXISTS vector_generations`,
	} {
		_, err := pg.ExecContext(t.Context(), q)
		require.NoError(t, err, q)
	}
	src.hashScopes = nil

	vres, err := sync.pushVectors(ctx, false, []string{"A"}, gen1, nil, nil)
	require.NoError(t, err, "scoped push after table recreation")

	var gen2 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp1",
	).Scan(&gen2), "recreated generation id")
	require.Equal(t, gen1, gen2,
		"the restarted sequence reuses the id, which is the case under test")

	assert.Equal(t, 2, vres.SessionsPushed,
		"the recreated generation is fully populated, not just the changed session")
	require.Len(t, src.hashScopes, 1)
	assert.Nil(t, src.hashScopes[0],
		"promotion reads the whole generation, not the changed subset")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, gen2),
		"both sessions have state rows under the recreated generation")
}

// TestVectorPushPromotionRechecksFullReadiness pins the scoped-to-full
// promotion safety check: if a scoped push is promoted to generation-wide, the
// source must be re-read with full readiness before any hash scan or PG write.
func TestVectorPushPromotionRechecksFullReadiness(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-pr", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")
	genID := res.Vectors.GenerationID
	require.NotZero(t, genID)
	_, err = pg.ExecContext(t.Context(),
		`DELETE FROM vector_generation_machines WHERE generation_id = $1`, genID,
	)
	require.NoError(t, err, "drop machine record")

	src.genCalls = 0
	src.genScopes = nil
	src.hashScopes = nil
	src.genOverride = func(call int, sessionIDs []string) (storage.VectorGenerationInfo, bool, error) {
		if call == 1 {
			assert.Equal(t, []string{"A"}, sessionIDs)
			return src.gen, true, nil
		}
		assert.Nil(t, sessionIDs, "promoted push must recheck full readiness")
		return storage.VectorGenerationInfo{}, false, fmt.Errorf(
			"%w: 1 document(s) pending", storage.ErrVectorSourceNotReady)
	}

	vres, err := sync.pushVectors(ctx, false, []string{"A"}, genID, nil, nil)
	require.NoError(t, err, "promoted scoped push")
	assert.True(t, vres.Skipped)
	assert.Contains(t, vres.SkippedReason, "not fully embedded")
	require.Len(t, src.genScopes, 2)
	assert.Equal(t, []string{"A"}, src.genScopes[0])
	assert.Nil(t, src.genScopes[1])
	assert.Empty(t, src.hashScopes, "skip must happen before the local hash read")
}

// TestVectorPushPromotionDefersRegistrationUntilReady pins the remaining
// promotion-order safety check: a scoped push that must promote because the
// generation is not registered in PostgreSQL must not create that generation
// before the full export proves ready.
func TestVectorPushPromotionDefersRegistrationUntilReady(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-pr0", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	src.genCalls = 0
	src.genScopes = nil
	src.hashScopes = nil
	src.genOverride = func(call int, sessionIDs []string) (storage.VectorGenerationInfo, bool, error) {
		if call == 1 {
			assert.Equal(t, []string{"A"}, sessionIDs)
			return src.gen, true, nil
		}
		assert.Nil(t, sessionIDs, "promotion must re-open the full export")
		return storage.VectorGenerationInfo{}, false, fmt.Errorf(
			"%w: 1 document(s) pending", storage.ErrVectorSourceNotReady)
	}

	vres, err := sync.pushVectors(ctx, false, []string{"A"}, 99, nil, nil)
	require.NoError(t, err, "promoted scoped push on an unregistered generation")
	assert.True(t, vres.Skipped)
	assert.Contains(t, vres.SkippedReason, "not fully embedded")
	require.Len(t, src.genScopes, 2)
	assert.Equal(t, []string{"A"}, src.genScopes[0])
	assert.Nil(t, src.genScopes[1])
	assert.Empty(t, src.hashScopes, "skip must happen before any local hash read")
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_generations WHERE fingerprint = $1`, "fp-pr0"),
		"promotion must not register an unready generation")
}

// TestVectorPushRecreatedGenerationAfterScopedProbePromotesGenerationWide pins
// the race after the first scoped probe: if another process recreates the
// generation before scoped deltas are applied, the push must reopen
// generation-wide and fill the recreated generation instead of scoping into it.
func TestVectorPushRecreatedGenerationAfterScopedProbePromotesGenerationWide(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-race", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")

	var gen1 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp-race",
	).Scan(&gen1), "gen1 id")

	src.hashScopes = nil
	sync.afterVectorGenerationLookup = func() {
		for _, q := range []string{
			`DELETE FROM vector_push_state WHERE generation_id = $1`,
			`DELETE FROM vector_generation_machines WHERE generation_id = $1`,
			`DELETE FROM vector_generations WHERE id = $1`,
		} {
			_, err := pg.ExecContext(t.Context(), q, gen1)
			require.NoError(t, err, q)
		}
		gen2, err := ensureVectorGeneration(
			ctx, pg, src.gen.Fingerprint, src.gen.Model, src.gen.Dimension,
		)
		require.NoError(t, err, "re-register generation")
		require.NotEqual(t, gen1, gen2, "the recreated generation gets a new id")
	}

	vres, err := sync.pushVectors(ctx, false, []string{"A"}, gen1, nil, nil)
	require.NoError(t, err, "scoped push across a post-probe recreation")
	assert.Equal(t, 2, vres.SessionsPushed,
		"the recreated generation is reconciled generation-wide, not just for A")
	require.Len(t, src.hashScopes, 1)
	assert.Nil(t, src.hashScopes[0],
		"recreated-generation race must reopen the full export")

	var gen2 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp-race",
	).Scan(&gen2), "recreated generation id")
	assert.NotEqual(t, gen1, gen2, "the recreated generation replaced the old id")
	assert.Equal(t, gen2, vres.GenerationID, "the push reconciled the recreated generation")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, gen2),
		"both sessions have state rows under the recreated generation")
}

// TestVectorPushRecreatedTablesAfterScopedApplyRetriesGenerationWide pins the
// remaining scoped race: if the vector tables are recreated after the last
// scoped generation probe but before success returns, the push must discard
// the scoped result and repopulate the recreated generation generation-wide.
func TestVectorPushRecreatedTablesAfterScopedApplyRetriesGenerationWide(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-post", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")

	var gen1 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp-post",
	).Scan(&gen1), "gen1 id")

	src.hashScopes = nil
	sync.afterScopedVectorApply = func() {
		for _, q := range []string{
			`DROP TABLE IF EXISTS ` + vectorChunkTable(gen1),
			`DROP TABLE IF EXISTS vector_push_state`,
			`DROP TABLE IF EXISTS vector_generation_machines`,
			`DROP TABLE IF EXISTS vector_documents`,
			`DROP TABLE IF EXISTS vector_generations`,
		} {
			_, err := pg.ExecContext(t.Context(), q)
			require.NoError(t, err, q)
		}
		unavailable, err := ensureVectorBaseSchemaPG(ctx, pg)
		require.NoError(t, err, "recreate vector base schema")
		require.Empty(t, unavailable, "pgvector must stay available in test")
		gen2, err := ensureVectorGeneration(
			ctx, pg, src.gen.Fingerprint, src.gen.Model, src.gen.Dimension,
		)
		require.NoError(t, err, "re-register generation")
		require.Equal(t, gen1, gen2,
			"recreated tables restart the id sequence, which is the case under test")
	}

	vres, err := sync.pushVectors(ctx, false, []string{"A"}, gen1, nil, nil)
	require.NoError(t, err, "scoped push across a post-apply recreation")
	assert.Equal(t, 2, vres.SessionsPushed,
		"the recreated generation is reconciled generation-wide, not just for A")
	require.Len(t, src.hashScopes, 2)
	assert.Equal(t, []string{"A"}, src.hashScopes[0],
		"the first pass starts scoped")
	assert.Nil(t, src.hashScopes[1],
		"the retry must reopen the full generation")
	assert.Equal(t, gen1, vres.GenerationID,
		"the full retry reconciles the recreated generation even when the id is reused")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, gen1),
		"both sessions have state rows under the recreated generation")
}

// TestVectorPushDeferredFullPassDoesNotRecordMachineWitness pins the remaining
// roborev finding: a generation-wide pass that leaves deferred work must not
// write the machine witness, or a later scoped push would trust an incomplete
// baseline and skip the required promotion back to generation-wide.
func TestVectorPushDeferredFullPassDoesNotRecordMachineWitness(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-w", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")
	genID := res.Vectors.GenerationID
	require.NotZero(t, genID)
	witnessKey, err := sync.vectorGenerationWitnessKey(t.Context())
	require.NoError(t, err, "vectorGenerationWitnessKey")
	_, err = pg.ExecContext(t.Context(),
		`DELETE FROM vector_generation_machines WHERE generation_id = $1`, genID,
	)
	require.NoError(t, err, "drop machine record")

	src.hashes = map[string]string{"A": "a2", "B": "b2"}
	src.docs = map[string][]storage.VectorPushDoc{
		"A": {vdoc("A", "A#0", 0, "ca2", "a2", []float32{9, 0, 0, 0})},
		"B": {vdoc("B", "B#0", 0, "cb2", "b2", []float32{0, 9, 0, 0})},
	}
	vres, err := sync.pushVectors(
		ctx, false, nil, 0, map[string]struct{}{"B": {}}, nil,
	)
	require.NoError(t, err, "deferred generation-wide pass")
	assert.Equal(t, 1, vres.SessionsDeferred)
	assert.Equal(t, 1, vres.SessionsPushed)
	assert.Equal(t, 0, countRows(t, pg, `
SELECT COUNT(*) FROM vector_generation_machines
 WHERE generation_id = $1 AND machine = $2`, genID, witnessKey),
		"deferred generation-wide work must not witness the generation")

	src.genScopes = nil
	src.hashScopes = nil
	vres, err = sync.pushVectors(ctx, false, []string{"A"}, genID, nil, nil)
	require.NoError(t, err, "scoped retry after deferred full pass")
	require.Len(t, src.genScopes, 2)
	assert.Equal(t, []string{"A"}, src.genScopes[0])
	assert.Nil(t, src.genScopes[1],
		"missing witness must promote the scoped retry to a full read")
	require.Len(t, src.hashScopes, 1)
	assert.Nil(t, src.hashScopes[0],
		"the promoted retry must read the whole generation, not only A")
	assert.Equal(t, 1, vres.SessionsPushed,
		"the promoted retry repairs B's deferred vector state")
	assert.Equal(t, 1, countRows(t, pg, `
SELECT COUNT(*) FROM vector_generation_machines
 WHERE generation_id = $1 AND machine = $2`, genID, witnessKey),
		"the clean generation-wide retry records the witness")
	assert.Equal(t, 1, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state
 WHERE generation_id = $1 AND session_id = 'B' AND doc_agg_hash = 'b2'`, genID),
		"the promoted retry must repair the deferred out-of-scope session")
}

// TestVectorPushFilteredWitnessDoesNotCrossScopesAfterTableRecreation pins the
// filtered-watcher incarnation bug: after vector tables are recreated on the
// same machine, one filter's generation-wide witness must not let another
// filter trust a reused generation id for a scoped push.
func TestVectorPushFilteredWitnessDoesNotCrossScopesAfterTableRecreation(t *testing.T) {
	t.Parallel()
	_, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSessionProject(t, localDB, "alpha", "alpha")
	seedVectorSessionProject(t, localDB, "beta-1", "beta")
	seedVectorSessionProject(t, localDB, "beta-2", "beta")

	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-filtered", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"alpha": "ha", "beta-1": "hb1", "beta-2": "hb2"},
		docs: map[string][]storage.VectorPushDoc{
			"alpha":  {vdoc("alpha", "alpha#0", 0, "a", "ha", []float32{1, 0, 0, 0})},
			"beta-1": {vdoc("beta-1", "beta-1#0", 0, "b1", "hb1", []float32{0, 1, 0, 0})},
			"beta-2": {vdoc("beta-2", "beta-2#0", 0, "b2", "hb2", []float32{0, 0, 1, 0})},
		},
	}
	filterScopeAlpha := pushSyncStateScope("work", []string{"alpha"}, nil)
	filterScopeBeta := pushSyncStateScope("work", []string{"beta"}, nil)
	targetState := newScopedSyncStateStore(localDB, "work", false)
	syncAlpha := &Sync{
		pg:                 pg,
		local:              localDB,
		syncState:          newScopedSyncStateStore(localDB, filterScopeAlpha, false),
		aliasBackfillState: targetState,
		machine:            "test-machine",
		schema:             vectorPushTestSchema,
		targetFingerprint:  "target-fp",
		syncStateTarget:    filterScopeAlpha,
		projects:           []string{"alpha"},
		vectorSource:       src,
		schemaDone:         true,
	}
	syncBeta := &Sync{
		pg:                 pg,
		local:              localDB,
		syncState:          newScopedSyncStateStore(localDB, filterScopeBeta, false),
		aliasBackfillState: targetState,
		machine:            "test-machine",
		schema:             vectorPushTestSchema,
		targetFingerprint:  "target-fp",
		syncStateTarget:    filterScopeBeta,
		projects:           []string{"beta"},
		vectorSource:       src,
		schemaDone:         true,
	}

	base, err := syncBeta.Push(ctx, false, nil)
	require.NoError(t, err, "baseline beta Push")
	gen1 := base.Vectors.GenerationID
	require.NotZero(t, gen1)

	for _, q := range []string{
		`DROP TABLE IF EXISTS ` + vectorChunkTable(gen1),
		`DROP TABLE IF EXISTS vector_push_state`,
		`DROP TABLE IF EXISTS vector_generation_machines`,
		`DROP TABLE IF EXISTS vector_documents`,
		`DROP TABLE IF EXISTS vector_generations`,
	} {
		_, err := pg.ExecContext(t.Context(), q)
		require.NoError(t, err, q)
	}

	alphaRes, err := syncAlpha.Push(ctx, false, nil)
	require.NoError(t, err, "alpha Push after table recreation")
	require.Equal(t, gen1, alphaRes.Vectors.GenerationID,
		"table recreation reuses the generation id in the case under test")

	src.genScopes = nil
	src.hashScopes = nil
	vres, err := syncBeta.pushVectors(ctx, false, []string{"beta-1"}, gen1, nil, nil)
	require.NoError(t, err, "beta scoped push after alpha witness replay")
	assert.Equal(t, 2, vres.SessionsPushed,
		"beta scope must repopulate every in-scope session generation-wide")
	require.Len(t, src.genScopes, 2)
	assert.Equal(t, []string{"beta-1"}, src.genScopes[0],
		"the first pass starts scoped")
	assert.Nil(t, src.genScopes[1],
		"the beta watcher must reopen generation-wide instead of trusting alpha's witness")
	require.Len(t, src.hashScopes, 1)
	assert.Nil(t, src.hashScopes[0],
		"the replay must read every beta session, not only beta-1")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state
 WHERE generation_id = $1 AND session_id IN ('beta-1', 'beta-2')`, gen1),
		"both beta sessions have state rows under the recreated generation")
}

// TestVectorPushFullRechecksGenerationBeforeRecordingWitness pins the last
// incarnation race: a full reconciliation must verify the generation survived
// intact before it records the durable witness that later scoped pushes trust.
func TestVectorPushFullRechecksGenerationBeforeRecordingWitness(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	src := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-full-race", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "a1", "B": "b1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca1", "a1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb1", "b1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = src

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "baseline Push")

	var gen1 int64
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT id FROM vector_generations WHERE fingerprint = $1`, "fp-full-race",
	).Scan(&gen1), "gen1 id")
	witnessKey, err := sync.vectorGenerationWitnessKey(ctx)
	require.NoError(t, err, "vectorGenerationWitnessKey")

	src.genScopes = nil
	src.hashScopes = nil
	src.hashes = map[string]string{"A": "a2", "B": "b2"}
	src.docs = map[string][]storage.VectorPushDoc{
		"A": {vdoc("A", "A#0", 0, "ca2", "a2", []float32{0, 0, 1, 0})},
		"B": {vdoc("B", "B#0", 0, "cb2", "b2", []float32{0, 0, 0, 1})},
	}
	sync.beforeVectorWitnessRecord = func() {
		for _, q := range []string{
			`DROP TABLE IF EXISTS ` + vectorChunkTable(gen1),
			`DROP TABLE IF EXISTS vector_push_state`,
			`DROP TABLE IF EXISTS vector_generation_machines`,
			`DROP TABLE IF EXISTS vector_documents`,
			`DROP TABLE IF EXISTS vector_generations`,
		} {
			_, err := pg.ExecContext(t.Context(), q)
			require.NoError(t, err, q)
		}
		unavailable, err := ensureVectorBaseSchemaPG(ctx, pg)
		require.NoError(t, err, "recreate vector base schema")
		require.Empty(t, unavailable, "pgvector must stay available in test")
		gen2, err := ensureVectorGeneration(
			ctx, pg, src.gen.Fingerprint, src.gen.Model, src.gen.Dimension,
		)
		require.NoError(t, err, "re-register generation")
		require.Equal(t, gen1, gen2,
			"recreated tables restart the id sequence, which is the case under test")
	}

	vres, err := sync.pushVectors(ctx, false, nil, gen1, nil, nil)
	require.NoError(t, err, "full push across a pre-witness recreation")
	assert.Equal(t, 2, vres.SessionsPushed,
		"the recreated generation is repopulated generation-wide before success returns")
	require.Len(t, src.genScopes, 2)
	assert.Nil(t, src.genScopes[0])
	assert.Nil(t, src.genScopes[1],
		"the retry must reopen the full generation after the recreation")
	require.Len(t, src.hashScopes, 2)
	assert.Nil(t, src.hashScopes[0])
	assert.Nil(t, src.hashScopes[1],
		"both passes are generation-wide reads")
	assert.Equal(t, gen1, vres.GenerationID,
		"the full retry reconciles the recreated generation even when the id is reused")
	assert.Equal(t, 1, countRows(t, pg, `
SELECT COUNT(*) FROM vector_generation_machines
 WHERE generation_id = $1 AND machine = $2`, gen1, witnessKey),
		"the final witness is recorded only after the stable retry")
	assert.Equal(t, 2, countRows(t, pg, `
SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, gen1),
		"both sessions have state rows under the recreated generation")
}

func TestVectorPushRoundTrip(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-rt", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {
				vdoc("A", "A#0", 0, "c1", "h1",
					[]float32{1, 0, 0, 0}, []float32{0, 1, 0, 0}),
				vdoc("A", "A#1", 1, "c2", "h2", []float32{0, 0, 1, 0}),
			},
			"B": {vdoc("B", "B#0", 0, "c3", "h3", []float32{0, 0, 0, 1})},
		},
	}

	var vectorReports, prepareReports []storage.PushProgress
	res, err := sync.Push(ctx, false, func(p storage.PushProgress) {
		switch p.Phase {
		case "vectors":
			vectorReports = append(vectorReports, p)
		case "preparing":
			prepareReports = append(prepareReports, p)
		}
	})
	require.NoError(t, err, "Push")
	assert.False(t, res.Vectors.Skipped)
	assert.Equal(t, 2, res.Vectors.SessionsPushed)
	assert.Equal(t, 3, res.Vectors.DocsPushed)
	assert.Equal(t, 4, res.Vectors.ChunksPushed)

	require.NotEmpty(t, prepareReports, "fingerprint phase must report progress")
	prepared := prepareReports[len(prepareReports)-1]
	assert.Equal(t, 2, prepared.SessionsDone)
	assert.Equal(t, 2, prepared.SessionsTotal)

	require.NotEmpty(t, vectorReports, "vector phase must report progress")
	final := vectorReports[len(vectorReports)-1]
	assert.Equal(t, 2, final.VectorSessionsDone)
	assert.Equal(t, 2, final.VectorSessionsTotal)
	assert.Equal(t, 4, final.VectorChunksPushed)

	genID, dim, ok, err := LookupVectorGeneration(ctx, pg, "fp-rt")
	require.NoError(t, err, "LookupVectorGeneration")
	require.True(t, ok, "generation registered")
	assert.Equal(t, 4, dim)
	witnessKey, err := sync.vectorGenerationWitnessKey(ctx)
	require.NoError(t, err, "vectorGenerationWitnessKey")

	assert.Equal(t, 3,
		countRows(t, pg, `SELECT COUNT(*) FROM vector_documents`))
	assert.Equal(t, 4,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))
	assert.Equal(t, 2, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_push_state WHERE generation_id = $1`, genID))
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_generation_machines
		 WHERE generation_id = $1 AND machine = $2`, genID, witnessKey))
}

func TestVectorPushUsesReadCommitted(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()
	// Kit requires read committed even when the database defaults to repeatable read.
	var database string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT current_database()`).Scan(&database))
	_, err := pg.ExecContext(ctx, `ALTER DATABASE `+pgx.Identifier{database}.Sanitize()+` SET default_transaction_isolation = 'repeatable read'`)
	require.NoError(t, err)
	sync.pg, err = Open(ctx, testPGURL(t), vectorPushTestSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sync.pg.Close()) })

	seedVectorSession(t, localDB, "A")
	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-isolation", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha"},
		docs:   map[string][]storage.VectorPushDoc{"A": {vdoc("A", "A#0", 0, "content", "hash", []float32{1, 0, 0, 0})}},
	}
	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Vectors.ChunksPushed)
}

func TestVectorPushInvalidStoredVectorReportsRepair(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		vector []float32
		repair bool
	}{
		{"zero", []float32{0, 0, 0, 0}, true},
		{"rounds to zero", []float32{1e-10, 0, 0, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sync, localDB, _ := newVectorPushTestSync(t)
			seedVectorSession(t, localDB, "A")
			sync.vectorSource = &fakeVectorSource{
				gen:    storage.VectorGenerationInfo{Fingerprint: "fp-invalid", Model: "m", Dimension: 4},
				hasGen: true,
				hashes: map[string]string{"A": "ha"},
				docs: map[string][]storage.VectorPushDoc{
					"A": {vdoc("A", "A#0", 0, "content", "hash", tc.vector)},
				},
			}
			_, err := sync.Push(t.Context(), false, nil)
			require.Error(t, err)
			if tc.repair {
				assert.ErrorContains(t, err, "agentsview index embeddings build --repair-invalid")
			} else {
				assert.NotContains(t, err.Error(), "--repair-invalid")
			}
		})
	}
}

func TestVectorPushDeltaNoop(t *testing.T) {
	t.Parallel()
	sync, localDB, _ := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-noop", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "c3", "h3", []float32{0, 0, 0, 1})},
		},
	}

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Equal(t, 2, res.Vectors.SessionsUnchanged)
	assert.Equal(t, 0, res.Vectors.SessionsPushed)
	assert.Equal(t, 0, res.Vectors.DocsPushed)
}

func TestVectorPushLazyChunkAttachment(t *testing.T) {
	t.Parallel()
	t.Run("missing session after chunk table drop", func(t *testing.T) {
		sync, localDB, pg := newVectorPushTestSync(t)
		ctx := t.Context()
		seedVectorSession(t, localDB, "A")
		src := &fakeVectorSource{
			gen:    storage.VectorGenerationInfo{Fingerprint: "race-drop", Model: "model", Dimension: 4},
			hasGen: true,
			hashes: map[string]string{"A": "ha"},
			docs: map[string][]storage.VectorPushDoc{
				"A": {vdoc("A", "A#0", 0, "a", "a1", []float32{1, 0, 0, 0})},
			},
		}
		sync.vectorSource = src
		_, err := sync.Push(ctx, false, nil)
		require.NoError(t, err)
		id, _, ok, err := LookupVectorGeneration(ctx, pg, "race-drop")
		require.NoError(t, err)
		require.True(t, ok)
		src.hashes["A"] = "changed"
		src.hashScopes = nil
		sync.afterVectorGenerationLookup = func() {
			for _, q := range []string{
				`DELETE FROM sessions WHERE id = 'A'`,
				`DROP TABLE ` + vectorChunkTable(id),
			} {
				_, err := pg.ExecContext(ctx, q)
				require.NoError(t, err)
			}
		}
		result, err := sync.pushVectors(ctx, false, []string{"A"}, id, nil, nil)
		require.NoError(t, err)
		require.Equal(t, [][]string{{"A"}}, src.hashScopes)
		assert.Zero(t, result.SessionsPushed)
		assert.Zero(t, countRows(t, pg, `SELECT COUNT(*) FROM vector_documents WHERE session_id = 'A'`))
	})
}

// TestVectorPushFullRepairsSilentCorruption pins --full's repair contract for
// the vector phase: a chunk row missing from PG while vector_push_state still
// reports the session current is invisible to a normal delta push, but a full
// push bypasses the unchanged-hash skip and restores it.
func TestVectorPushFullRepairsSilentCorruption(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")

	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-full", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{1, 0, 0, 0})},
		},
	}

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "seed Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-full")
	require.NoError(t, err)
	require.True(t, ok)

	// Silently lose the chunk while push state still says "current".
	_, err = pg.ExecContext(t.Context(), `DELETE FROM `+vectorChunkTable(genID))
	require.NoError(t, err, "corrupting chunk table")

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "delta pushVectors")
	assert.Equal(t, 1, res.SessionsUnchanged, "delta push cannot see the loss")
	assert.Equal(t, 0,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))

	res, err = sync.pushVectors(ctx, true, nil, 0, nil, nil)
	require.NoError(t, err, "full pushVectors")
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, 0, res.SessionsUnchanged)
	assert.Equal(t, 1,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)),
		"full push restores the missing chunk")

	_, err = pg.ExecContext(t.Context(), `DELETE FROM `+vectorChunkTable(genID))
	require.NoError(t, err)
	repair, err := sync.PushWithOptions(ctx, storage.PushOptions{
		FullVectors: true, ScopeVectorsToChangedSessions: true,
	}, nil)
	require.NoError(t, err)
	assert.False(t, repair.Full)
	assert.Zero(t, repair.SessionsPushed, "vector repair keeps unchanged sessions incremental")
	assert.Zero(t, repair.MessagesPushed)
	assert.Equal(t, 1, repair.Vectors.SessionsPushed)
	assert.Zero(t, repair.Vectors.SessionsUnchanged)
	assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)), "FullVectors restores unchanged chunks even with no changed sessions")
}

// TestVectorPushRepairsNamedSessions pins FullVectorSessions: a named
// session's chunks are restored although its push state reports it current,
// while other sessions keep the unchanged-hash skip.
func TestVectorPushRepairsNamedSessions(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()
	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")
	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-repair", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "ca", "h1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb", "h2", []float32{0, 1, 0, 0})},
		},
	}
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "seed Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-repair")
	require.NoError(t, err)
	require.True(t, ok)
	_, err = pg.ExecContext(t.Context(), `DELETE FROM `+vectorChunkTable(genID))
	require.NoError(t, err, "corrupting chunk table")

	res, err := sync.PushWithOptions(ctx, storage.PushOptions{
		FullVectorSessions: []string{"A"},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Equal(t, 1, res.Vectors.SessionsUnchanged, "B keeps the unchanged-hash skip")
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genID)+` c
		 JOIN vector_documents d ON d.doc_key = c.doc_key WHERE d.session_id = 'A'`))
	assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))
}

// TestVectorPushDeferredOnSessionError pins that a changed session named in
// failedSessions is deferred — its newer local vectors must not land ahead of
// sessions/messages rows its session-phase push failed to write — and that
// the untouched delta state sends it on the next successful push.
func TestVectorPushDeferredOnSessionError(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-def", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha1", "B": "hb1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "old", "h-old", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "cb", "hb", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "seed Push")

	// A's docs change locally, but its session push failed this run.
	fake.hashes["A"] = "ha2"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "A#0", 0, "new", "h-new", []float32{0, 1, 0, 0}),
	}
	res, err := sync.pushVectors(
		ctx, false, nil, 0, map[string]struct{}{"A": {}}, nil,
	)
	require.NoError(t, err, "deferred pushVectors")
	assert.Equal(t, 1, res.SessionsDeferred)
	assert.Equal(t, []string{"A"}, res.DeferredSessionIDs)
	assert.Equal(t, 0, res.SessionsPushed)
	assert.Equal(t, 1, res.SessionsUnchanged, "B is unchanged")

	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "A#0",
	).Scan(&content))
	assert.Equal(t, "old", content, "deferred session keeps its prior vectors")

	// Next push with no failures sends the deferred session.
	res, err = sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "healing pushVectors")
	assert.Equal(t, 0, res.SessionsDeferred)
	assert.Equal(t, 1, res.SessionsPushed)
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "A#0",
	).Scan(&content))
	assert.Equal(t, "new", content)
}

func TestVectorPushContentChange(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-cc", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "c3", "h3", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	fake.hashes["A"] = "ha2"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "A#0", 0, "c1-updated", "h1b", []float32{0, 1, 0, 0}),
	}

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Equal(t, 1, res.Vectors.SessionsUnchanged)

	var content, hash string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content, content_hash FROM vector_documents WHERE doc_key = $1`,
		"A#0").Scan(&content, &hash), "read updated doc")
	assert.Equal(t, "c1-updated", content)
	assert.Equal(t, "h1b", hash)
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-cc")
	require.NoError(t, err)
	require.True(t, ok)
	var updatedVector string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT embedding::text FROM `+vectorChunkTable(genID)+` WHERE doc_key=$1 AND chunk_index=0`, "A#0").Scan(&updatedVector))
	assert.Equal(t, "[0,1,0,0]", updatedVector)
}

func TestVectorPushEviction(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-ev", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "c3", "h3", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-ev")
	require.NoError(t, err)
	require.True(t, ok)

	delete(fake.hashes, "B")
	delete(fake.docs, "B")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Equal(t, 1, res.Vectors.SessionsEvicted)
	assert.Equal(t, 1, res.Vectors.DocsDeleted)

	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genID)+` WHERE doc_key = $1`,
		"B#0"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = $2`, genID, "B"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "B"))
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "A"))
}

func TestVectorPushNoActiveGeneration(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	sync.vectorSource = &fakeVectorSource{hasGen: false}

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")
	assert.True(t, res.Vectors.Skipped)
	assert.NotEmpty(t, res.Vectors.SkippedReason)
	assert.Equal(t, 0,
		countRows(t, pg, `SELECT COUNT(*) FROM vector_generations`))
}

func TestVectorPushSharedDocAcrossGenerations(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "X")
	seedVectorSession(t, localDB, "Y")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-a", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"X": "hx", "Y": "hy"},
		docs: map[string][]storage.VectorPushDoc{
			"X": {vdoc("X", "X#0", 0, "cx", "hx1", []float32{1, 0, 0, 0})},
			"Y": {vdoc("Y", "Y#0", 0, "cy", "hy1", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = fake

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "push gen A")
	genA, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-a")
	require.NoError(t, err)
	require.True(t, ok)

	// Switch to a second generation (new fingerprint) sharing the same docs.
	fake.gen.Fingerprint = "fp-b"
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "push gen B")
	genB, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-b")
	require.NoError(t, err)
	require.True(t, ok)

	// Drop Y from gen B's source, triggering a gen-B eviction of Y.
	delete(fake.hashes, "Y")
	delete(fake.docs, "Y")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "push gen B without Y")
	assert.Equal(t, 1, res.Vectors.SessionsEvicted)
	assert.Equal(t, 0, res.Vectors.DocsDeleted,
		"Y's doc is still referenced by gen A, so it must survive")

	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genA)+` WHERE doc_key = $1`,
		"Y#0"), "gen A chunks for Y survive")
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genB)+` WHERE doc_key = $1`,
		"Y#0"), "gen B chunks for Y evicted")
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE doc_key = $1`, "Y#0"),
		"shared doc row survives")
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = $2`, genB, "Y"))
}

// TestVectorPushOrdinalShift pins the slot-safe replacement: stable doc_keys
// whose ordinals shift up (0/1 -> 1/2 with a new doc taking slot 0) re-push
// without a UNIQUE (session_id, ordinal) violation and land on their final
// ordinals.
func TestVectorPushOrdinalShift(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-sh", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "h1"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {
				vdoc("A", "k0", 0, "c0", "hc0", []float32{1, 0, 0, 0}),
				vdoc("A", "k1", 1, "c1", "hc1", []float32{0, 1, 0, 0}),
			},
		},
	}
	sync.vectorSource = fake

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	// Shift k0/k1 up to ordinals 1/2 and insert kNew at ordinal 0.
	fake.hashes["A"] = "h2"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "kNew", 0, "cn", "hcn", []float32{0, 0, 1, 0}),
		vdoc("A", "k0", 1, "c0", "hc0", []float32{1, 0, 0, 0}),
		vdoc("A", "k1", 2, "c1", "hc1", []float32{0, 1, 0, 0}),
	}

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "shift Push")
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Equal(t, 0, res.Vectors.DocsDeleted)

	assert.Equal(t, 0, docOrdinal(t, pg, "kNew"))
	assert.Equal(t, 1, docOrdinal(t, pg, "k0"))
	assert.Equal(t, 2, docOrdinal(t, pg, "k1"))
	assert.Equal(t, 3,
		countRows(t, pg, `SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "A"))
}

// TestVectorPushDocRemovedAndShared pins that a doc removed from a re-pushed
// session disappears from vector_documents in the same push, cascading its
// chunks out of every generation — including one that still embedded it.
// Regression: preserving the shared row parked at a negative ordinal left the
// older generation with chunks the read path could never hydrate (the
// ordinal >= 0 tombstone guard), silently shrinking its results. Local kit
// removal deletes a vanished doc's vectors from all generations, and PG must
// match.
func TestVectorPushDocRemovedAndShared(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")

	// Gen A embeds kShared + kDropShared (not kDropSolo).
	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-ga", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {
				vdoc("A", "kShared", 0, "cs", "hcs", []float32{1, 0, 0, 0}),
				vdoc("A", "kDropShared", 1, "cds", "hcds", []float32{0, 1, 0, 0}),
			},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "push gen A")
	genA, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-ga")
	require.NoError(t, err)
	require.True(t, ok)

	// Gen B embeds all three docs for A.
	fake.gen.Fingerprint = "fp-gb"
	fake.hashes["A"] = "hb1"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "kShared", 0, "cs", "hcs", []float32{1, 0, 0, 0}),
		vdoc("A", "kDropShared", 1, "cds", "hcds", []float32{0, 1, 0, 0}),
		vdoc("A", "kDropSolo", 2, "cdo", "hcdo", []float32{0, 0, 1, 0}),
	}
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "push gen B")
	genB, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-gb")
	require.NoError(t, err)
	require.True(t, ok)

	// Shrink gen B's A to only kShared: kDropShared + kDropSolo vanish locally.
	fake.hashes["A"] = "hb2"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "kShared", 0, "cs", "hcs", []float32{1, 0, 0, 0}),
	}
	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "shrink push gen B")
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Equal(t, 2, res.Vectors.DocsDeleted,
		"kDropSolo and kDropShared both vanished locally")

	// Both vanished docs are gone, whether or not another generation embedded
	// them.
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE doc_key = $1`, "kDropSolo"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE doc_key = $1`, "kDropShared"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genA)+` WHERE doc_key = $1`,
		"kDropShared"), "gen A chunks for kDropShared cascade-deleted")
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genB)+` WHERE doc_key = $1`,
		"kDropShared"), "gen B chunks for kDropShared cleared")
	// No parked tombstones survive the push, and every remaining gen A chunk
	// hydrates: the older generation must not retain chunks pointing at rows
	// the read path's ordinal >= 0 guard hides.
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE ordinal < 0`))
	assert.Equal(t, 0, countRows(t, pg, `
		SELECT COUNT(*) FROM `+vectorChunkTable(genA)+` c
		LEFT JOIN vector_documents d
		  ON d.doc_key = c.doc_key AND d.ordinal >= 0
		WHERE d.doc_key IS NULL`),
		"gen A has no chunks that cannot hydrate")
	// kShared stays live at its positive ordinal in both generations.
	assert.Equal(t, 0, docOrdinal(t, pg, "kShared"))
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genA)+` WHERE doc_key = $1`,
		"kShared"), "gen A keeps its chunks for the still-present doc")
}

// TestVectorPushConflictSkipped pins finding 3: a session whose PG owner marker
// names another machine is skipped on push (counted in Conflicts) and left
// untouched on evict (also counted).
func TestVectorPushConflictSkipped(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-cf", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "cA0", 0, "ca", "hca", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "cB0", 0, "cb", "hcb", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	// Hand A to another machine on the PG side.
	_, err = pg.ExecContext(t.Context(),
		`UPDATE sessions SET owner_marker = 'other-machine' WHERE id = $1`, "A")
	require.NoError(t, err, "reassign owner")

	// A changed locally: the vector phase must skip it as a conflict, leaving
	// its pushed content intact.
	fake.hashes["A"] = "ha2"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "cA0", 0, "ca-new", "hca2", []float32{0, 1, 0, 0}),
	}
	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "push conflict")
	assert.Equal(t, 1, res.Conflicts)
	assert.Equal(t, 0, res.SessionsPushed)
	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "cA0",
	).Scan(&content))
	assert.Equal(t, "ca", content, "conflicted doc left untouched")

	// A now vanishes from local: the evict path must leave the other machine's
	// session in place and count the conflict.
	delete(fake.hashes, "A")
	delete(fake.docs, "A")
	res, err = sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "evict conflict")
	assert.Equal(t, 1, res.Conflicts)
	assert.Equal(t, 0, res.SessionsEvicted)
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-cf")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = $2`, genID, "A"))
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "A"))
}

// TestVectorPushLegacyMachineOwnership pins machine-aware ownership for
// legacy PG rows whose owner_marker is empty: a foreign machine name blocks
// both the push and evict paths (counted as conflicts), while this pusher's
// own machine name self-heals — its vectors push and evict normally.
func TestVectorPushLegacyMachineOwnership(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-lg", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "lA0", 0, "ca", "hca", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "lB0", 0, "cb", "hcb", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	// Rewrite both PG rows as legacy (empty marker): A owned by a foreign
	// machine, B carrying this pusher's own machine name.
	_, err = pg.ExecContext(t.Context(), `UPDATE sessions
	   SET owner_marker = '', machine = 'other-machine' WHERE id = $1`, "A")
	require.NoError(t, err, "make A a foreign legacy row")
	_, err = pg.ExecContext(t.Context(), `UPDATE sessions
	   SET owner_marker = '', machine = 'test-machine' WHERE id = $1`, "B")
	require.NoError(t, err, "make B an owned legacy row")

	// Both change locally: only B may push.
	fake.hashes["A"], fake.hashes["B"] = "ha2", "hb2"
	fake.docs["A"] = []storage.VectorPushDoc{
		vdoc("A", "lA0", 0, "ca-new", "hca2", []float32{0, 1, 0, 0}),
	}
	fake.docs["B"] = []storage.VectorPushDoc{
		vdoc("B", "lB0", 0, "cb-new", "hcb2", []float32{0, 0, 1, 0}),
	}
	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "legacy push")
	assert.Equal(t, 1, res.Conflicts, "foreign legacy row is a conflict")
	assert.Equal(t, 1, res.SessionsPushed, "owned legacy row self-heals")
	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "lA0",
	).Scan(&content))
	assert.Equal(t, "ca", content, "foreign legacy doc left untouched")
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "lB0",
	).Scan(&content))
	assert.Equal(t, "cb-new", content)

	// Both vanish locally: only B may be evicted.
	fake.hashes = map[string]string{}
	fake.docs = map[string][]storage.VectorPushDoc{}
	res, err = sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "legacy evict")
	assert.Equal(t, 1, res.Conflicts, "foreign legacy row is not evicted")
	assert.Equal(t, 1, res.SessionsEvicted)
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "A"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "B"))
}

// TestVectorPushForeignMachineSessionsNotConflicts pins that vector state
// owned by another machine, for a session this archive does not hold, is
// neither evicted nor counted as a conflict. With several machines pushing
// into one generation, PG state spans all of them, so counting these rows
// reported every other machine's sessions as ownership conflicts.
func TestVectorPushForeignMachineSessionsNotConflicts(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "mine")
	seedVectorSession(t, localDB, "theirs")
	seedVectorSession(t, localDB, "shared")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-fm", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"mine": "hm", "theirs": "ht", "shared": "hs"},
		docs: map[string][]storage.VectorPushDoc{
			"mine":   {vdoc("mine", "fM0", 0, "cm", "hcm", []float32{1, 0, 0, 0})},
			"theirs": {vdoc("theirs", "fT0", 0, "ct", "hct", []float32{0, 1, 0, 0})},
			"shared": {vdoc("shared", "fS0", 0, "cs", "hcs", []float32{0, 0, 1, 0})},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	// Hand "theirs" and "shared" to another machine on the PG side.
	_, err = pg.ExecContext(t.Context(), `UPDATE sessions SET owner_marker = 'other-machine'
	   WHERE id IN ('theirs', 'shared')`)
	require.NoError(t, err, "reassign owners")

	// "theirs" was never this archive's: it is gone from the local sessions
	// table entirely. "shared" stays in the local archive but has no
	// embedded docs, so this pusher would evict it if it owned the row.
	require.NoError(t, localDB.DeleteSession(ctx, "theirs"))
	delete(fake.hashes, "theirs")
	delete(fake.docs, "theirs")
	delete(fake.hashes, "shared")
	delete(fake.docs, "shared")

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "push")
	assert.Equal(t, 1, res.Conflicts,
		"only the locally held foreign session is a conflict")
	assert.Equal(t, 0, res.SessionsEvicted)
	assert.Equal(t, 1, res.SessionsUnchanged, "own session unchanged")

	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-fm")
	require.NoError(t, err)
	require.True(t, ok)
	for _, id := range []string{"theirs", "shared"} {
		assert.Equal(t, 1, countRows(t, pg,
			`SELECT COUNT(*) FROM vector_push_state
			 WHERE generation_id = $1 AND session_id = $2`, genID, id),
			id+" push state left in place")
		assert.Equal(t, 1, countRows(t, pg,
			`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, id),
			id+" docs left in place")
	}
}

// TestVectorPushEvictionUsesStableExportSnapshot pins the new snapshot
// contract: once BeginExport succeeds, the phase keeps using that export even
// if a later BeginExport would report the source as unready. The export still
// sees B as absent, so the eviction proceeds from the stable snapshot.
func TestVectorPushEvictionUsesStableExportSnapshot(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-ur", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "uA0", 0, "ca", "hca", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "uB0", 0, "cb", "hcb", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	// B vanishes locally. A later BeginExport would now report the source
	// unready, but this push never re-opens the export.
	delete(fake.hashes, "B")
	delete(fake.docs, "B")
	fake.genCalls = 0
	fake.genScopes = nil
	fake.genOverride = func(call int, _ []string) (storage.VectorGenerationInfo, bool, error) {
		if call == 1 {
			return fake.gen, true, nil
		}
		return storage.VectorGenerationInfo{}, false, fmt.Errorf(
			"%w: rebuild started", storage.ErrVectorSourceNotReady)
	}
	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "push with stable export")
	assert.Equal(t, 1, res.SessionsEvicted, "stable export still evicts B")
	assert.Equal(t, 0, res.SessionsDeferred)
	require.Len(t, fake.genScopes, 1, "push should open one export snapshot")
	assert.Nil(t, fake.genScopes[0])
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "B"))
}

// TestVectorPushSkipsWhenSourceUnreadyAtBeginExport pins the unavailable-source
// path under the snapshot protocol: if the initial BeginExport refuses because
// a rebuild is in progress, the whole phase skips without applying evictions,
// and the next healthy push re-derives them from a fresh export.
func TestVectorPushSkipsWhenSourceUnreadyAtBeginExport(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-ur", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "uA0", 0, "ca", "hca", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "uB0", 0, "cb", "hcb", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")

	delete(fake.hashes, "B")
	delete(fake.docs, "B")
	fake.genCalls = 0
	fake.genScopes = nil
	fake.genOverride = func(call int, _ []string) (storage.VectorGenerationInfo, bool, error) {
		return storage.VectorGenerationInfo{}, false, fmt.Errorf(
			"%w: rebuild started", storage.ErrVectorSourceNotReady)
	}

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "push with unavailable export")
	assert.True(t, res.Skipped)
	assert.Contains(t, res.SkippedReason, "rebuild started")
	assert.Equal(t, 0, res.SessionsEvicted)
	assert.Equal(t, 0, res.SessionsDeferred)
	require.Len(t, fake.genScopes, 1, "phase should stop at the first export probe")
	assert.Equal(t, 1, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "B"),
		"B's docs survive a skipped push")

	fake.genOverride = nil
	res, err = sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "healthy push")
	assert.Equal(t, 1, res.SessionsEvicted)
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "B"))
}

// TestVectorPushProjectScope pins the project-scope gate: a filtered push
// (projects=[alpha]) must leave vector state for an out-of-scope beta session
// already in PG untouched, while still pushing the in-scope alpha session's
// changes. The vectors.db source carries every session regardless of scope, so
// without the gate the beta doc would be re-pushed under a filtered push.
func TestVectorPushProjectScope(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSessionProject(t, localDB, "alpha", "alpha")
	seedVectorSessionProject(t, localDB, "beta", "beta")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-scope", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"alpha": "ha", "beta": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"alpha": {vdoc("alpha", "alpha#0", 0, "a-orig", "ha1", []float32{1, 0, 0, 0})},
			"beta":  {vdoc("beta", "beta#0", 0, "b-orig", "hb1", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake

	// Unfiltered push lands both alpha and beta vectors in PG.
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "unfiltered push")

	// Restrict the push to project alpha and change both sessions locally.
	sync.projects = []string{"alpha"}
	fake.hashes["alpha"] = "ha2"
	fake.docs["alpha"] = []storage.VectorPushDoc{
		vdoc("alpha", "alpha#0", 0, "a-updated", "ha2", []float32{0, 1, 0, 0}),
	}
	fake.hashes["beta"] = "hb2"
	fake.docs["beta"] = []storage.VectorPushDoc{
		vdoc("beta", "beta#0", 0, "b-updated", "hb2", []float32{0, 1, 0, 0}),
	}

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "filtered vector push")
	assert.Equal(t, 1, res.SessionsPushed, "only in-scope alpha pushed")
	assert.Equal(t, 0, res.Conflicts, "beta is out of scope, not a conflict")
	assert.Equal(t, 0, res.SessionsEvicted, "beta must not be evicted")

	var alphaContent, betaContent string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "alpha#0",
	).Scan(&alphaContent))
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "beta#0",
	).Scan(&betaContent))
	assert.Equal(t, "a-updated", alphaContent, "in-scope alpha updated")
	assert.Equal(t, "b-orig", betaContent, "out-of-scope beta untouched")

	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-scope")
	require.NoError(t, err)
	require.True(t, ok)
	var betaHash string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT doc_agg_hash FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = $2`, genID, "beta",
	).Scan(&betaHash))
	assert.Equal(t, "hb", betaHash, "beta push state left at its original hash")
}

func TestPushRemovesVectorsOfSessionMovedOutOfScope(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	seedVectorSessionProject(t, localDB, "mover", "alpha")
	seedVectorSessionProject(t, localDB, "stays", "alpha")
	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-scope", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"mover": "h1", "stays": "h2"},
		docs: map[string][]storage.VectorPushDoc{
			"mover": {vdoc("mover", "mover#0", 0, "moved text", "hc1", []float32{1, 0, 0, 0})},
			"stays": {vdoc("stays", "stays#0", 0, "kept text", "hc2", []float32{0, 1, 0, 0})},
		},
	}
	sync.projects = []string{"alpha"}
	_, err := sync.Push(t.Context(), true, nil)
	require.NoError(t, err)
	genID, _, ok, err := LookupVectorGeneration(t.Context(), pg, "fp-scope")
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, localDB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET project = 'beta', local_modified_at = ? WHERE id = 'mover'`,
			time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		return err
	}))
	_, err = sync.Push(t.Context(), false, nil)
	require.NoError(t, err)

	for _, table := range []string{"vector_documents", "vector_push_state"} {
		assert.Zero(t, countRows(t, pg, `SELECT COUNT(*) FROM `+table+` WHERE session_id = 'mover'`), table)
		assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM `+table+` WHERE session_id = 'stays'`), table)
	}
	assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))
}

// A role that may write sessions but not the vector tables still removes
// sessions that left the filter or the archive, and the result says that their
// vectors stayed. A later full push by a role that can write them removes them.
func TestPushWithoutVectorRightsRemovesSessions(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	source := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-rights", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{},
		docs:   map[string][]storage.VectorPushDoc{},
	}
	for _, id := range []string{"moved", "deleted", "dropped", "stays"} {
		seedVectorSessionProject(t, localDB, id, "alpha")
		source.hashes[id] = "h-" + id
		source.docs[id] = []storage.VectorPushDoc{vdoc(id, id+"#0", 0, id, "hc-"+id, []float32{1, 0, 0, 0})}
	}
	sync.vectorSource = source
	sync.projects = []string{"alpha"}
	_, err := sync.Push(t.Context(), true, nil)
	require.NoError(t, err)

	sync.pg = openWithoutVectorRights(t, pg)
	sync.vectorSource = nil
	pushLeavesVectors := func(full bool, id string) {
		t.Helper()
		res, err := sync.Push(t.Context(), full, nil)
		require.NoError(t, err, id)
		assert.Equal(t, 1, res.Vectors.SessionsUncleared, id)
		assert.Zero(t, countRows(t, pg, `SELECT COUNT(*) FROM sessions WHERE id = $1`, id), id)
		assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, id), id)
	}

	require.NoError(t, localDB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET project = 'beta', local_modified_at = ? WHERE id = 'moved'`,
			time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		return err
	}))
	pushLeavesVectors(false, "moved")

	require.NoError(t, localDB.DeleteSession(t.Context(), "deleted"))
	pushLeavesVectors(false, "deleted")

	// A parser drop is not a user deletion, so only a full push finds it.
	_, err = localDB.DeleteParserExcludedSessions(t.Context(), []string{"dropped"})
	require.NoError(t, err)
	pushLeavesVectors(true, "dropped")

	sync.pg = pg
	sync.vectorSource = source
	// The local index can still hold a session the archive deleted.
	delete(source.hashes, "dropped")
	delete(source.docs, "dropped")
	res, err := sync.Push(t.Context(), true, nil)
	require.NoError(t, err)
	assert.Zero(t, res.Vectors.SessionsUncleared)
	assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM vector_documents`))
	assert.Equal(t, 1, countRows(t, pg, `SELECT COUNT(*) FROM vector_documents WHERE session_id = 'stays'`))
}

// openWithoutVectorRights opens the vector push test schema as a new role that
// may write every table except the vector tables.
func openWithoutVectorRights(t *testing.T, admin *sql.DB) *sql.DB {
	t.Helper()
	const role = "agentsview_no_vector_rights"
	const password = "agentsview_no_vector_rights_pw"
	exec := func(statement string) {
		_, err := admin.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	_, _ = admin.ExecContext(t.Context(), `DROP OWNED BY `+role) // clear grants from an earlier run
	_, _ = admin.ExecContext(t.Context(), `DROP ROLE IF EXISTS `+role)
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD '` + password + `'`)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = admin.ExecContext(ctx, `DROP OWNED BY `+role)
		_, _ = admin.ExecContext(ctx, `DROP ROLE IF EXISTS `+role)
	})
	exec(`GRANT USAGE ON SCHEMA ` + vectorPushTestSchema + ` TO ` + role)
	exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + vectorPushTestSchema + ` TO ` + role)
	exec(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ` + vectorPushTestSchema + ` TO ` + role)
	exec(`REVOKE ALL ON vector_generations, vector_generation_machines, vector_documents, vector_push_state FROM ` + role)

	restrictedURL, err := url.Parse(testPGSchemaURL(t, vectorPushTestSchema))
	require.NoError(t, err)
	restrictedURL.User = url.UserPassword(role, password)
	restricted, err := Open(t.Context(), restrictedURL.String(), vectorPushTestSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = restricted.Close() })
	return restricted
}

// Vectors whose PostgreSQL session is already gone are stale even when the
// local session is outside the filter, with or without local embeddings.
func TestVectorPushFilteredEvictsVectorsWithoutSession(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-left", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{},
		docs:   map[string][]storage.VectorPushDoc{},
	}
	for id, project := range map[string]string{
		"embedded": "beta", "unembedded": "beta", "present": "beta", "stays": "alpha",
	} {
		seedVectorSessionProject(t, localDB, id, project)
		fake.hashes[id] = "h-" + id
		fake.docs[id] = []storage.VectorPushDoc{vdoc(id, id+"#0", 0, id, "hc-"+id, []float32{1, 0, 0, 0})}
	}
	sync.vectorSource = fake
	_, err := sync.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = pg.ExecContext(t.Context(), `DELETE FROM sessions WHERE id IN ('embedded', 'unembedded')`)
	require.NoError(t, err)
	delete(fake.hashes, "unembedded")
	delete(fake.docs, "unembedded")

	sync.projects = []string{"alpha"}
	res, err := sync.Push(t.Context(), true, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Vectors.SessionsEvicted)

	genID, _, ok, err := LookupVectorGeneration(t.Context(), pg, "fp-left")
	require.NoError(t, err)
	require.True(t, ok)
	for id, want := range map[string]int{"embedded": 0, "unembedded": 0, "present": 1, "stays": 1} {
		assert.Equal(t, want, countRows(t, pg, `SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, id), id)
		assert.Equal(t, want, countRows(t, pg, `SELECT COUNT(*) FROM vector_push_state WHERE session_id = $1`, id), id)
		assert.Equal(t, want, countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)+` WHERE doc_key = $1`, id+"#0"), id)
	}
}

// TestVectorPushLocalProjectMoveOutOfScope pins that filtered pushes scope
// local candidates by their LIVE local project, not the (possibly stale) PG
// project. A session pushed in scope (project alpha) then moved out of scope
// locally (alpha->beta) keeps its old PG project because the filtered session
// push skips it; scoping by PG would let the next `pg push --projects alpha`
// re-push or evict its vectors. Scoping by the local project must leave them
// untouched.
func TestVectorPushLocalProjectMoveOutOfScope(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSessionProject(t, localDB, "mover", "alpha")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-move", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"mover": "h1"},
		docs: map[string][]storage.VectorPushDoc{
			"mover": {vdoc("mover", "mover#0", 0, "orig", "hc1", []float32{1, 0, 0, 0})},
		},
	}
	sync.vectorSource = fake

	// Unfiltered push lands the alpha vector in PG (PG project = alpha).
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "unfiltered push")

	// The session moves to beta locally, but its PG sessions.project stays alpha
	// (a filtered session push skips it). The local doc content also changes.
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:               "mover",
		Project:          "beta",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}), "move mover to beta")
	fake.hashes["mover"] = "h2"
	fake.docs["mover"] = []storage.VectorPushDoc{
		vdoc("mover", "mover#0", 0, "updated", "hc2", []float32{0, 1, 0, 0}),
	}

	var pgProject string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT project FROM sessions WHERE id = $1`, "mover",
	).Scan(&pgProject))
	require.Equal(t, "alpha", pgProject, "PG project is still stale alpha")

	// A push filtered to alpha must treat mover (now local beta) as out of scope.
	sync.projects = []string{"alpha"}
	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "filtered vector push after local move")
	assert.Equal(t, 0, res.SessionsPushed, "moved-out session not pushed")
	assert.Equal(t, 0, res.SessionsEvicted, "moved-out session not evicted")
	assert.Equal(t, 0, res.Conflicts, "moved-out session is not a conflict")

	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT content FROM vector_documents WHERE doc_key = $1`, "mover#0",
	).Scan(&content))
	assert.Equal(t, "orig", content, "out-of-scope vector left untouched")

	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-move")
	require.NoError(t, err)
	require.True(t, ok)
	var stateHash string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT doc_agg_hash FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = $2`, genID, "mover",
	).Scan(&stateHash))
	assert.Equal(t, "h1", stateHash, "push state left at its original hash")
}

// TestVectorPushSkipsDocExportForMissingSession pins that a local-only session
// with no PG sessions row is skipped without exporting its docs. Doc export
// (content + chunk decode) must run only after the in-tx existence probe
// passes, so a session that always skips never re-exports docs each push.
func TestVectorPushSkipsDocExportForMissingSession(t *testing.T) {
	t.Parallel()
	sync, localDB, _ := newVectorPushTestSync(t)
	ctx := t.Context()

	// "A" is a real session (pushed to PG). "ghost" is local-only: it never gets
	// a PG sessions row, so the vector push must skip it.
	seedVectorSession(t, localDB, "A")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-skip", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "ghost": "hg"},
		docs: map[string][]storage.VectorPushDoc{
			"A":     {vdoc("A", "A#0", 0, "ca", "hca", []float32{1, 0, 0, 0})},
			"ghost": {vdoc("ghost", "g#0", 0, "cg", "hcg", []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = fake

	// Push seeds A's PG sessions row (session phase) then runs the vector phase.
	// ghost is absent from localDB, so it never gets a PG sessions row.
	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")
	assert.Equal(t, 1, res.Vectors.SessionsPushed, "only A lands")
	assert.Equal(t, 0, res.Vectors.Conflicts, "missing session is not a conflict")

	assert.Equal(t, 1, fake.docsCalls["A"], "A's docs exported once")
	assert.Zero(t, fake.docsCalls["ghost"],
		"missing session's docs never exported")
}

// TestVectorPushOrphanStateEvicted pins finding-3 rule d: a vector_push_state
// row whose sessions row has vanished is evicted regardless of owner marker.
func TestVectorPushOrphanStateEvicted(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-or", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "oA0", 0, "ca", "hca", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "oB0", 0, "cb", "hcb", []float32{0, 0, 0, 1})},
		},
	}
	sync.vectorSource = fake
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-or")
	require.NoError(t, err)
	require.True(t, ok)

	// Session A's row disappears (e.g. deleted) but its vector state lingers,
	// and A leaves local so it is an eviction candidate.
	_, err = pg.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = $1`, "A")
	require.NoError(t, err, "delete session row")
	delete(fake.hashes, "A")
	delete(fake.docs, "A")

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "evict orphan")
	assert.Equal(t, 1, res.SessionsEvicted)
	assert.Equal(t, 0, res.Conflicts, "orphaned state is not a conflict")

	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = $2`, genID, "A"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM `+vectorChunkTable(genID)+` WHERE doc_key = $1`, "oA0"))
	assert.Equal(t, 0, countRows(t, pg,
		`SELECT COUNT(*) FROM vector_documents WHERE session_id = $1`, "A"))
}

// TestVectorPushDefersSessionWhenExportDiverges pins the replacement-path
// guard against concurrent local rebuilds: when a session's export hash no
// longer matches the hash the delta scan read (an embeddings build rewrote
// the local index between the two reads), the session is deferred with
// nothing written — the previously pushed PG chunks and push state survive
// untouched. Without the guard, the push would replace valid PG vectors with
// the partial view and record the stale scan hash as current, which a
// same-fingerprint rebuild (same content, same hash) would never repair.
func TestVectorPushDefersSessionWhenExportDiverges(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")

	source := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-div", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1",
				[]float32{1, 0, 0, 0}, []float32{0, 1, 0, 0})},
		},
	}
	sync.vectorSource = source

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "seed Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-div")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 2,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))

	// The delta scan sees a changed session, but by export time the local
	// index has moved again: SessionDocs returns a shrunken doc set whose
	// hash differs from the scan's.
	source.hashes = map[string]string{"A": "ha-changed"}
	source.exportHashes = map[string]string{"A": "ha-mid-rebuild"}
	source.docs = map[string][]storage.VectorPushDoc{
		"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{9, 9, 9, 9})},
	}

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "diverged pushVectors")
	assert.Equal(t, 1, res.SessionsDeferred, "diverged session must defer")
	assert.Equal(t, 0, res.SessionsPushed)

	assert.Equal(t, 2,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)),
		"previously pushed chunks must survive the deferral")
	assert.Equal(t, 1, countRows(t, pg, `
		SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = 'A' AND doc_agg_hash = 'ha'`,
		genID), "push state must keep the last successfully exported hash")

	// Once the local index settles (export hash matches the scan again), the
	// deferred session is re-derived and pushed.
	source.exportHashes = nil
	res, err = sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "settled pushVectors")
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, 1,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))
}

// TestVectorEvictionRechecksOwnershipInTx pins the eviction-path TOCTOU
// guard: ownership read by the delta scan can be minutes stale, so each
// eviction transaction re-probes the sessions row FOR UPDATE. A session
// another pusher claimed after the scan is skipped as a conflict — its new
// owner's chunks and push state survive — while a session whose row vanished
// is still evicted.
func TestVectorEvictionRechecksOwnershipInTx(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")
	seedVectorSession(t, localDB, "B")

	sync.vectorSource = &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-ev", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha", "B": "hb"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{1, 0, 0, 0})},
			"B": {vdoc("B", "B#0", 0, "c2", "h2", []float32{0, 1, 0, 0})},
		},
	}

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "seed Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-ev")
	require.NoError(t, err)
	require.True(t, ok)

	// Simulate a concurrent pusher claiming A after this push's delta scan
	// (which would have seen it as ours), and B's session row vanishing.
	_, err = pg.ExecContext(ctx, `
		UPDATE sessions SET owner_marker = 'other-marker', machine = 'other-machine'
		 WHERE id = 'A'`)
	require.NoError(t, err, "reassign A")
	_, err = pg.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'B'`)
	require.NoError(t, err, "delete B")

	owner, err := sync.vectorOwnerIdentity(ctx)
	require.NoError(t, err)
	allGenIDs, err := sync.allVectorGenerationIDs(ctx)
	require.NoError(t, err)
	genIDs, err := sync.existingChunkGenerations(ctx, allGenIDs)
	require.NoError(t, err)
	scope := vectorPushScope{
		gen:    vectorGeneration{id: genID},
		genIDs: genIDs,
		owner:  owner,
	}

	var res storage.VectorPushResult
	require.NoError(t,
		sync.evictVectorSessions(ctx, scope, []string{"A", "B"}, &res))

	assert.Equal(t, 1, res.Conflicts, "reclaimed session is a conflict")
	assert.Equal(t, 1, res.SessionsEvicted, "vanished session is evicted")
	assert.Equal(t, 1, countRows(t, pg, `
		SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = 'A'`, genID),
		"the new owner's push state survives")
	assert.Equal(t, 1, countRows(t, pg, `
		SELECT COUNT(*) FROM `+vectorChunkTable(genID)+` c
		 WHERE c.doc_key IN (
			SELECT doc_key FROM vector_documents WHERE session_id = 'A')`),
		"the new owner's chunks survive")
	assert.Equal(t, 0, countRows(t, pg, `
		SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = 'B'`, genID))
}

// TestVectorPushEvictionDefersFailedSession pins that failedSessions gates
// eviction, not just replacement: a failed session with zero embedded docs is
// absent from the local hash map and would otherwise be evicted — vector
// state running ahead of the sessions/messages rows its session-phase push
// failed to write. It must defer instead, and evict on the next clean push.
func TestVectorPushEvictionDefersFailedSession(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSession(t, localDB, "A")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-evf", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"A": "ha"},
		docs: map[string][]storage.VectorPushDoc{
			"A": {vdoc("A", "A#0", 0, "c1", "h1", []float32{1, 0, 0, 0})},
		},
	}
	sync.vectorSource = fake

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "seed Push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-evf")
	require.NoError(t, err)
	require.True(t, ok)

	// A's embedded docs all vanish locally while its session push fails.
	fake.hashes = map[string]string{}
	fake.docs = map[string][]storage.VectorPushDoc{}

	res, err := sync.pushVectors(
		ctx, false, nil, 0, map[string]struct{}{"A": {}}, nil,
	)
	require.NoError(t, err, "failed-session pushVectors")
	assert.Equal(t, 0, res.SessionsEvicted, "failed session must not be evicted")
	assert.Equal(t, 1, res.SessionsDeferred)
	assert.Equal(t, 1,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)),
		"failed session keeps its vectors")
	assert.Equal(t, 1, countRows(t, pg, `
		SELECT COUNT(*) FROM vector_push_state
		 WHERE generation_id = $1 AND session_id = 'A'`, genID))

	res, err = sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "clean pushVectors")
	assert.Equal(t, 1, res.SessionsEvicted, "next clean push evicts")
	assert.Equal(t, 0,
		countRows(t, pg, `SELECT COUNT(*) FROM `+vectorChunkTable(genID)))
}

// TestVectorPushFilteredEvictionScopesByLocalProject pins the eviction-scope
// partition for filtered pushes: an eviction candidate absent from the vector
// hash map can still have a live local sessions row (zero embedded docs), and
// that row's LIVE project — not the stale PG project — decides scope. Only
// candidates genuinely absent from the local sessions table fall back to PG
// project scoping.
func TestVectorPushFilteredEvictionScopesByLocalProject(t *testing.T) {
	t.Parallel()
	sync, localDB, pg := newVectorPushTestSync(t)
	ctx := t.Context()

	seedVectorSessionProject(t, localDB, "moved", "alpha")
	seedVectorSessionProject(t, localDB, "gone-out", "beta")
	seedVectorSessionProject(t, localDB, "gone-in", "alpha")

	fake := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "fp-evs", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"moved": "hm", "gone-out": "ho", "gone-in": "hi"},
		docs: map[string][]storage.VectorPushDoc{
			"moved":    {vdoc("moved", "m#0", 0, "cm", "hm1", []float32{1, 0, 0, 0})},
			"gone-out": {vdoc("gone-out", "o#0", 0, "co", "ho1", []float32{0, 1, 0, 0})},
			"gone-in":  {vdoc("gone-in", "i#0", 0, "ci", "hi1", []float32{0, 0, 1, 0})},
		},
	}
	sync.vectorSource = fake

	// Unfiltered push lands all three sessions' vectors and PG rows.
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "unfiltered push")
	genID, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-evs")
	require.NoError(t, err)
	require.True(t, ok)

	// "moved" changes project locally (alpha -> beta) — its PG project stays
	// alpha because a filtered session push skips it. The others vanish from
	// the local archive entirely. All three drop out of the embedded set.
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID: "moved", Project: "beta", Machine: "test-machine",
		Agent: "claude", MessageCount: 1, UserMessageCount: 1,
		CreatedAt: "2026-01-01T00:00:00Z",
	}), "move session to beta")
	require.NoError(t, localDB.DeleteSession(t.Context(), "gone-out"))
	require.NoError(t, localDB.DeleteSession(t.Context(), "gone-in"))
	fake.hashes = map[string]string{}
	fake.docs = map[string][]storage.VectorPushDoc{}

	sync.projects = []string{"alpha"}
	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "filtered pushVectors")

	assert.Equal(t, 1, res.SessionsEvicted,
		"only the locally-absent alpha session is evicted")
	chunkCount := func(sessionID string) int {
		return countRows(t, pg, `
			SELECT COUNT(*) FROM `+vectorChunkTable(genID)+` c
			 WHERE c.doc_key IN (
				SELECT doc_key FROM vector_documents WHERE session_id = $1)`,
			sessionID)
	}
	assert.Equal(t, 1, chunkCount("moved"),
		"session that moved out of the filter locally is untouched")
	assert.Equal(t, 1, chunkCount("gone-out"),
		"locally-absent session with out-of-filter PG project is untouched")
	assert.Equal(t, 0, chunkCount("gone-in"),
		"locally-absent session with in-filter PG project is evicted")
}

// TestVectorPushSkipsOnInsufficientPrivilege pins the restricted-role degrade
// path: a schema provisioned by a privileged role (core tables exist) whose
// push role cannot CREATE means the vector base DDL fails with SQLSTATE
// 42501. That must skip the vector phase with a reason — matching a database
// without pgvector — not fail a push whose session phase succeeded.
func TestVectorPushSkipsOnInsufficientPrivilege(t *testing.T) {
	t.Parallel()
	pgURL := testPGURL(t)
	const schema = "agentsview_vector_privilege_test"
	const role = "agentsview_vector_restricted"
	const rolePassword = "agentsview_vector_restricted_pw"

	admin, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open admin")
	t.Cleanup(func() { _ = admin.Close() })

	ctx := t.Context()
	_, err = admin.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	require.NoError(t, err, "drop schema")
	require.NoError(t, EnsureSchema(ctx, admin, schema))
	unavailable, err := ensureVectorBaseSchemaPG(ctx, admin)
	require.NoError(t, err)
	if unavailable != "" {
		t.Skip(unavailable)
	}

	// Simulate a schema provisioned by an older, pre-vector agentsview:
	// core tables exist but the vector tables do not, so the restricted
	// role's own setup must CREATE them — and cannot.
	for _, tbl := range []string{
		"vector_push_state", "vector_documents",
		"vector_generation_machines", "vector_generations",
	} {
		_, err = admin.ExecContext(t.Context(), `DROP TABLE IF EXISTS `+tbl+` CASCADE`)
		require.NoError(t, err, tbl)
	}

	_, _ = admin.ExecContext(t.Context(), `DROP OWNED BY `+role) // clear grants from prior runs
	_, _ = admin.ExecContext(t.Context(), `DROP ROLE IF EXISTS `+role)
	_, err = admin.ExecContext(t.Context(),
		`CREATE ROLE `+role+` LOGIN PASSWORD '`+rolePassword+`'`)
	require.NoError(t, err, "create restricted role")
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(t.Context()), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		_, _ = admin.ExecContext(context.WithoutCancel(t.Context()), `DROP OWNED BY `+role)
		_, _ = admin.ExecContext(context.WithoutCancel(t.Context()), `DROP ROLE IF EXISTS `+role)
	})
	for _, grant := range []string{
		`GRANT USAGE ON SCHEMA ` + schema + ` TO ` + role,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` +
			schema + ` TO ` + role,
	} {
		_, err = admin.ExecContext(t.Context(), grant)
		require.NoError(t, err, grant)
	}

	restrictedURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	restrictedURL.User = url.UserPassword(role, rolePassword)
	restricted, err := Open(t.Context(), restrictedURL.String(), schema, true)
	require.NoError(t, err, "Open restricted")
	t.Cleanup(func() { _ = restricted.Close() })

	localDB, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err, "db.Open")
	t.Cleanup(func() { _ = localDB.Close() })

	sync := &Sync{
		pg:         restricted,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}
	sync.vectorSource = &fakeVectorSource{
		gen: storage.VectorGenerationInfo{
			Fingerprint: "fp-priv", Model: "m", Dimension: 4,
		},
		hasGen: true,
		hashes: map[string]string{},
	}

	res, err := sync.pushVectors(ctx, false, nil, 0, nil, nil)
	require.NoError(t, err, "privilege failure must skip, not fail the push")
	assert.True(t, res.Skipped)
	assert.Contains(t, res.SkippedReason, "privileges")
}

func TestUsageOnlyPushClearsVectors(t *testing.T) {
	t.Parallel()
	sync, local, pg := newVectorPushTestSync(t)
	seedVectorSession(t, local, "usage-session")
	src := &fakeVectorSource{
		gen: storage.VectorGenerationInfo{Fingerprint: "usage-gen", Model: "model-a", Dimension: 4}, hasGen: true,
		hashes: map[string]string{"usage-session": "hash-a"},
		docs:   map[string][]storage.VectorPushDoc{"usage-session": {vdoc("usage-session", "usage-session#0", 0, "stored transcript text", "hash-a", []float32{1, 0, 0, 0})}},
	}
	sync.vectorSource = src
	_, err := sync.Push(t.Context(), true, nil)
	require.NoError(t, err)
	var count int
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_documents`).Scan(&count))
	require.Equal(t, 1, count)
	// A different archive's indexed document must survive this policy change.
	_, err = pg.ExecContext(t.Context(), `INSERT INTO vector_documents (doc_key, session_id, ordinal, ordinal_end, content, content_hash) VALUES ('other#0', 'other-session', 0, 0, 'other archive text', 'other-hash')`)
	require.NoError(t, err)
	local.SetArchiveContent(config.ArchiveContentUsage)
	seedVectorSession(t, local, "usage-session")
	// Keep the stale vector source attached: the storage boundary must reject it.
	for _, full := range []bool{false, true} {
		result, err := sync.Push(t.Context(), full, nil)
		require.NoError(t, err)
		assert.True(t, result.Vectors.Skipped)
		require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_documents WHERE session_id = 'usage-session'`).Scan(&count))
		assert.Zero(t, count)
		require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_documents WHERE session_id = 'other-session'`).Scan(&count))
		assert.Equal(t, 1, count)
		require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_push_state`).Scan(&count))
		assert.Zero(t, count)
	}
}

func TestUsageOnlyPushEvictsDeletedSessionVectors(t *testing.T) {
	t.Parallel()
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			sync, local, pg := newVectorPushTestSync(t)
			src := &fakeVectorSource{
				gen: storage.VectorGenerationInfo{Fingerprint: "generation-a", Model: "model-a", Dimension: 4}, hasGen: true,
				hashes: map[string]string{}, docs: map[string][]storage.VectorPushDoc{},
			}
			for _, id := range []string{"removed", "other-owner"} {
				seedVectorSession(t, local, id)
				src.hashes[id] = "hash-" + id
				src.docs[id] = []storage.VectorPushDoc{vdoc(id, id+"#0", 0, id+" transcript", "hash-"+id, []float32{1, 0, 0, 0})}
			}
			sync.vectorSource = src
			var generations []int64
			for _, fingerprint := range []string{"generation-a", "generation-b"} {
				src.gen.Fingerprint = fingerprint
				result, err := sync.Push(t.Context(), true, nil)
				require.NoError(t, err)
				require.Equal(t, 2, result.Vectors.DocsPushed)
				generations = append(generations, result.Vectors.GenerationID)
			}
			// Another archive owns this session now, even though its machine matches.
			_, err := pg.ExecContext(t.Context(), `UPDATE sessions SET owner_marker = 'another-archive' WHERE id = 'other-owner'`)
			require.NoError(t, err)
			for _, id := range []string{"removed", "other-owner"} {
				require.NoError(t, local.DeleteSession(t.Context(), id))
			}
			local.SetArchiveContent(config.ArchiveContentUsage)
			sync.vectorSource = nil // Usage-only CLI pushes do not open the local vector index.
			_, err = sync.Push(t.Context(), full, nil)
			require.NoError(t, err)
			for _, generation := range generations {
				searcher := NewVectorSearcher(pg, generation, 4, 100, fixedEncoder([]float32{1, 0, 0, 0}))
				hits, err := dbtest.SemanticSearch(t.Context(), searcher, "transcript", 10)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				assert.Equal(t, "other-owner", hits[0].SessionID)
				assert.Equal(t, "other-owner transcript", hits[0].Snippet)
			}

			for _, tc := range []struct {
				id           string
				docs, states int
			}{
				{"removed", 0, 0}, {"other-owner", 1, 2},
			} {
				var count int
				require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_documents WHERE session_id = $1`, tc.id).Scan(&count))
				assert.Equal(t, tc.docs, count, tc.id)
				require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_push_state WHERE session_id = $1`, tc.id).Scan(&count))
				assert.Equal(t, tc.states, count, tc.id)
				for _, generation := range generations {
					require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT count(*) FROM `+vectorChunkTable(generation)+` WHERE doc_key = $1`, tc.id+"#0").Scan(&count))
					assert.Equal(t, tc.docs, count, "generation %d, session %s", generation, tc.id)
				}
			}
		})
	}
}

func TestVectorPushOtherGenerationInvalidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		docs       []storage.VectorPushDoc
		mutate     func(*fakeVectorSource)
		staleScope bool
		wantChunks map[string]int
		wantState  int
		recover    bool
		ordinal    bool
	}{
		{
			name: "changed content and recovery",
			docs: []storage.VectorPushDoc{
				vdoc("X", "X#0", 0, "old text", "old", []float32{1, 0, 0, 0}),
				vdoc("X", "X#1", 1, "unchanged", "same", []float32{0, 1, 0, 0}),
			},
			mutate: func(fake *fakeVectorSource) {
				fake.docs["X"][0] = vdoc("X", "X#0", 0, "new text", "new", []float32{1, 0, 0, 0})
			},
			wantChunks: map[string]int{"X#0": 0, "X#1": 1}, wantState: 0, recover: true,
		},
		{
			name: "generation created after scope was captured",
			docs: []storage.VectorPushDoc{
				vdoc("X", "X#0", 0, "old", "old", []float32{1, 0, 0, 0}),
				vdoc("X", "X#1", 1, "removed", "removed", []float32{0, 1, 0, 0}),
			},
			mutate: func(fake *fakeVectorSource) {
				fake.docs["X"] = []storage.VectorPushDoc{vdoc("X", "X#0", 0, "new", "new", []float32{1, 0, 0, 0})}
			},
			staleScope: true, wantChunks: map[string]int{"X#0": 0, "X#1": 0}, wantState: 0,
		},
		{
			name: "append preserves existing vectors but clears state",
			docs: []storage.VectorPushDoc{vdoc("X", "X#0", 0, "first", "first", []float32{1, 0, 0, 0})},
			mutate: func(fake *fakeVectorSource) {
				fake.docs["X"] = append(fake.docs["X"], vdoc("X", "X#1", 1, "second", "second", []float32{0, 1, 0, 0}))
			},
			wantChunks: map[string]int{"X#0": 1}, wantState: 0,
		},
		{
			name:       "ordinal change preserves existing vectors and state",
			docs:       []storage.VectorPushDoc{vdoc("X", "X#0", 0, "same text", "same", []float32{1, 0, 0, 0})},
			mutate:     func(fake *fakeVectorSource) { fake.docs["X"][0].Ordinal = 2 },
			wantChunks: map[string]int{"X#0": 1}, wantState: 1, ordinal: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sync, localDB, pg := newVectorPushTestSync(t)
			ctx := t.Context()
			seedVectorSession(t, localDB, "X")
			fake := &fakeVectorSource{
				gen: storage.VectorGenerationInfo{Fingerprint: "fp-a", Model: "m", Dimension: 4}, hasGen: true,
				hashes: map[string]string{"X": "old"}, docs: map[string][]storage.VectorPushDoc{"X": tt.docs},
			}
			sync.vectorSource = fake
			_, err := sync.Push(ctx, false, nil)
			require.NoError(t, err)
			genA, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-a")
			require.NoError(t, err)
			require.True(t, ok)

			var scope vectorPushScope
			if tt.staleScope {
				owner, err := sync.vectorOwnerIdentity(ctx)
				require.NoError(t, err)
				// This hand-built stale list traps a regression that reuses the scope's generation list.
				scope = vectorPushScope{gen: vectorGeneration{id: genA}, genIDs: []int64{genA}, owner: owner}
			}
			fake.gen.Fingerprint = "fp-b"
			if tt.staleScope {
				_, err = sync.Push(ctx, false, nil)
				require.NoError(t, err)
			}
			fake.hashes["X"] = "new"
			tt.mutate(fake)
			if tt.staleScope {
				_, err = sync.pushVectorSession(ctx, &scope, &fakeVectorExport{source: fake}, "X", "new")
			} else {
				_, err = sync.Push(ctx, false, nil)
			}
			require.NoError(t, err)
			genB, _, ok, err := LookupVectorGeneration(ctx, pg, "fp-b")
			require.NoError(t, err)
			require.True(t, ok)
			otherGen := genA
			if tt.staleScope {
				otherGen = genB
			}
			if tt.ordinal {
				// Confirm the metadata change was applied before checking the other generation.
				require.Equal(t, 1, countRows(t, pg, `SELECT count(*) FROM vector_documents WHERE doc_key='X#0' AND ordinal=2`))
			}
			for key, want := range tt.wantChunks {
				assert.Equal(t, want, countRows(t, pg, `SELECT count(*) FROM `+vectorChunkTable(otherGen)+` WHERE doc_key=$1`, key), key)
			}
			assert.Equal(t, tt.wantState, countRows(t, pg, `SELECT count(*) FROM vector_push_state WHERE generation_id=$1 AND session_id=$2`, otherGen, "X"))
			if tt.recover {
				assert.Equal(t, 1, countRows(t, pg, `SELECT count(*) FROM `+vectorChunkTable(genB)+` WHERE doc_key=$1`, "X#0"))
				searcher := NewVectorSearcher(pg, genA, 4, searchMaxInputChars, fixedEncoder([]float32{1, 0, 0, 0}))
				hits, err := dbtest.SemanticSearch(ctx, searcher, "query", 10)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				assert.Equal(t, "unchanged", hits[0].Snippet)
				fake.gen.Fingerprint = "fp-a"
				_, err = sync.Push(ctx, false, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, countRows(t, pg, `SELECT count(*) FROM `+vectorChunkTable(genA)+` WHERE doc_key=$1`, "X#0"))
				assert.Equal(t, 1, countRows(t, pg, `SELECT count(*) FROM vector_push_state WHERE generation_id=$1 AND session_id=$2`, genA, "X"))
			}
		})
	}
}
