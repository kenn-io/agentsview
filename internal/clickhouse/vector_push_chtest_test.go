//go:build chtest

package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/vector"
)

const (
	vectorFixtureFP  = "fp-test-gen"
	vectorFixtureDim = 4
)

var (
	vecAlpha0a = []float32{1, 0, 0, 0}
	vecAlpha0b = []float32{0.9, 0.1, 0, 0}
	vecAlpha1  = []float32{0, 1, 0, 0}
	vecBeta0   = []float32{0, 0, 1, 0}
	vecChild0  = []float32{0, 0, 0, 1}
)

// fakeVectorSource is an in-memory storage.VectorPushSource whose hashes and
// docs are mutated between pushes to drive the delta and eviction cases.
type fakeVectorSource struct {
	gen        storage.VectorGenerationInfo
	hasGen     bool
	hashes     map[string]string
	docs       map[string][]storage.VectorPushDoc
	genScopes  [][]string
	hashScopes [][]string
	// notReadyUnscoped makes a generation-wide export report the local index
	// as not ready, the state a promoted scoped push can run into.
	notReadyUnscoped bool
	// onSessionDocs, when set, runs before a session's docs are exported and
	// can fail the export.
	onSessionDocs func(sessionID string) error
}

func (f *fakeVectorSource) BeginExport(
	_ context.Context, sessionIDs []string,
) (storage.VectorExport, bool, error) {
	f.genScopes = append(f.genScopes, append([]string(nil), sessionIDs...))
	if sessionIDs == nil && f.notReadyUnscoped {
		return nil, false, storage.ErrVectorSourceNotReady
	}
	if !f.hasGen {
		return nil, false, nil
	}
	return &fakeVectorExport{source: f}, true, nil
}

type fakeVectorExport struct{ source *fakeVectorSource }

func (e *fakeVectorExport) Generation() storage.VectorGenerationInfo { return e.source.gen }

func (e *fakeVectorExport) SessionDocHashes(
	_ context.Context, sessionIDs []string,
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
	_ context.Context, id string,
) ([]storage.VectorPushDoc, string, error) {
	if e.source.onSessionDocs != nil {
		if err := e.source.onSessionDocs(id); err != nil {
			return nil, "", err
		}
	}
	return e.source.docs[id], e.source.hashes[id], nil
}

func (e *fakeVectorExport) Close() error { return nil }

// fixtureDocKey is the key the local mirror gives session's document with
// source UUID uuid. The push narrows its vector-table statements to the
// doc_key prefixes of their sessions, so fixture keys need the shape
// vector.DocKey builds.
func fixtureDocKey(sessionID, uuid string) string {
	return vector.DocKey("user", sessionID, uuid, 0, 1)
}

func vdoc(sessionID, docKey string, ordinal int, content, hash string, chunks ...[]float32) storage.VectorPushDoc {
	d := storage.VectorPushDoc{
		DocKey: docKey, SessionID: sessionID, Ordinal: ordinal, OrdinalEnd: ordinal,
		OffsetsJSON: "[]", Content: content, ContentHash: hash,
	}
	for i, emb := range chunks {
		d.Chunks = append(d.Chunks, storage.VectorPushChunk{ChunkIndex: i, Embedding: emb})
	}
	return d
}

// newFixtureVectorSource embeds the fixture's alpha (two docs, three chunks)
// and beta (one doc, one chunk) sessions.
func newFixtureVectorSource() *fakeVectorSource {
	return &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: vectorFixtureFP, Model: "test-model", Dimension: vectorFixtureDim},
		hasGen: true,
		hashes: map[string]string{fixtureAlphaID: "alpha-v1", fixtureBetaID: "beta-v1"},
		docs: map[string][]storage.VectorPushDoc{
			fixtureAlphaID: {
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "d0"), 0, "alpha first", "h-a0", vecAlpha0a, vecAlpha0b),
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "d1"), 1, fixtureSecret, "h-a1", vecAlpha1),
			},
			fixtureBetaID: {
				vdoc(fixtureBetaID, fixtureDocKey(fixtureBetaID, "d0"), 0, "beta first", "h-b0", vecBeta0),
			},
		},
	}
}

func TestVectorPushRoundTripDeltaAndEviction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	conn := chtest.Open(t, target.URL, target.Database)

	first, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, first.Errors)
	assert.False(t, first.Vectors.Skipped)
	assert.Equal(t, 2, first.Vectors.SessionsPushed)
	assert.Equal(t, 3, first.Vectors.DocsPushed)
	assert.Equal(t, 4, first.Vectors.ChunksPushed)
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_generations", "fingerprint = ?", vectorFixtureFP))
	assert.Equal(t, 3, chtest.Count(t, conn, "vector_documents", ""))
	assert.Equal(t, 4, chtest.Count(t, conn, "vector_chunks", "generation_fingerprint = ?", vectorFixtureFP))
	assert.Equal(t, 2, chtest.Count(t, conn, "vector_push_state",
		"source_archive_id = ? AND session_id <> ''", s.archiveID))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
		"source_archive_id = ? AND session_id = ''", s.archiveID),
		"a clean generation-wide pass records its completion marker")
	assert.NotZero(t, first.Vectors.GenerationID)

	second, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, first.Vectors.GenerationID, second.Vectors.GenerationID,
		"the generation id is stable for one fingerprint")
	assert.Zero(t, second.Vectors.SessionsPushed)
	assert.Equal(t, 2, second.Vectors.SessionsUnchanged, "unchanged hashes are not re-pushed")

	// beta's content changes: one doc replaced by two, and the old chunk row
	// must not survive alongside the new ones.
	source.hashes[fixtureBetaID] = "beta-v2"
	source.docs[fixtureBetaID] = []storage.VectorPushDoc{
		vdoc(fixtureBetaID, fixtureDocKey(fixtureBetaID, "d0"), 0, "beta first", "h-b0b", vecBeta0),
		vdoc(fixtureBetaID, fixtureDocKey(fixtureBetaID, "d1"), 1, "beta second", "h-b1", vecAlpha1),
	}
	third, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, third.Vectors.SessionsPushed)
	assert.Equal(t, 1, third.Vectors.SessionsUnchanged)
	assert.Equal(t, 2, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 2, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureBetaID))
	var hash string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT doc_agg_hash FROM vector_push_state WHERE session_id = ?`, fixtureBetaID).Scan(&hash))
	assert.Equal(t, "beta-v2", hash)

	// A doc vanishes from beta: its chunks and row go, the sibling stays.
	source.hashes[fixtureBetaID] = "beta-v3"
	source.docs[fixtureBetaID] = source.docs[fixtureBetaID][:1]
	fourth, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, fourth.Vectors.SessionsPushed)
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "doc_key = ?", fixtureDocKey(fixtureBetaID, "d1")))

	// beta leaves the local index entirely: its state, chunks, and docs are
	// evicted while alpha is untouched.
	delete(source.hashes, fixtureBetaID)
	delete(source.docs, fixtureBetaID)
	fifth, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, fifth.Vectors.SessionsEvicted)
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_push_state", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))

	// --full re-sends every session regardless of the recorded hash.
	full, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, full.Vectors.SessionsPushed)
	assert.Zero(t, full.Vectors.SessionsUnchanged)
	assert.Equal(t, 2, full.Vectors.DocsPushed, "a full push sends unchanged documents")
	assert.Equal(t, 3, full.Vectors.ChunksPushed, "a full push sends unchanged chunks")
	assert.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID),
		"a full re-push replaces rows instead of duplicating them")
}

// TestVectorPushBatchReplacesEachSessionsRows pins that one flush covering
// several sessions removes each session's stale rows without touching what
// the other sessions still hold, whether the sessions share a flush or not.
func TestVectorPushBatchReplacesEachSessionsRows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		batchSessions int
	}{
		{name: "one flush", batchSessions: 0},
		{name: "one flush per session", batchSessions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			local, target := seedFixture(t)
			source := newFixtureVectorSource()
			s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
			s.vectorBatchSessions = tc.batchSessions
			conn := chtest.Open(t, target.URL, target.Database)

			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			// Another generation embedded both alpha docs. Its chunks for a
			// doc alpha still holds survive; those for a vanished doc go.
			require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{
				{"fp-other-gen", fixtureDocKey(fixtureAlphaID, "d0"), int64(0), fixtureAlphaID, vecAlpha0a, uint64(1)},
				{"fp-other-gen", fixtureDocKey(fixtureAlphaID, "d1"), int64(0), fixtureAlphaID, vecAlpha1, uint64(1)},
			}))

			// alpha drops a doc and re-embeds the survivor with one chunk;
			// beta gains a doc.
			source.hashes[fixtureAlphaID] = "alpha-v2"
			source.docs[fixtureAlphaID] = []storage.VectorPushDoc{
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "d0"), 0, "alpha first", "h-a0b", vecAlpha0a),
			}
			source.hashes[fixtureBetaID] = "beta-v2"
			source.docs[fixtureBetaID] = []storage.VectorPushDoc{
				vdoc(fixtureBetaID, fixtureDocKey(fixtureBetaID, "d0"), 0, "beta first", "h-b0", vecBeta0),
				vdoc(fixtureBetaID, fixtureDocKey(fixtureBetaID, "d1"), 1, "beta second", "h-b1", vecChild0),
			}
			res, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Equal(t, 2, res.Vectors.SessionsPushed)
			assert.Equal(t, 2, res.Vectors.DocsPushed, "beta's first document is unchanged")
			assert.Equal(t, 1, res.Vectors.ChunksPushed, "both first documents keep their embeddings")

			assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID))
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "doc_key = ?", fixtureDocKey(fixtureAlphaID, "d1")))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks",
				"session_id = ? AND generation_fingerprint = ?", fixtureAlphaID, vectorFixtureFP))
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "doc_key = ?", fixtureDocKey(fixtureAlphaID, "d1")))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks",
				"doc_key = ? AND generation_fingerprint = ?", fixtureDocKey(fixtureAlphaID, "d0"), "fp-other-gen"))
			assert.Equal(t, 2, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureBetaID))
			assert.Equal(t, 2, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureBetaID))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
				"session_id = ? AND doc_agg_hash = ?", fixtureAlphaID, "alpha-v2"))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
				"session_id = ? AND doc_agg_hash = ?", fixtureBetaID, "beta-v2"))
		})
	}
}

// newestVersion returns the newest push version in a vector table.
func newestVersion(t *testing.T, conn *sql.DB, table string) uint64 {
	t.Helper()
	var version uint64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		"SELECT max(push_version) FROM "+table).Scan(&version))
	return version
}

// TestVectorPushSendsOnlyChangedRows pins that a changed session sends the
// documents and chunks that differ from the mirror and no others, that a
// change to any stored column counts as a difference, and that the rows it
// does not send survive the flush's deletes. The steps run in order on one
// mirror.
func TestVectorPushSendsOnlyChangedRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	key := func(uuid string) string { return fixtureDocKey(fixtureAlphaID, uuid) }
	docs := make([]storage.VectorPushDoc, 6)
	for i := range docs {
		docs[i] = vdoc(fixtureAlphaID, key(fmt.Sprintf("d%d", i)), i,
			fmt.Sprintf("text %d", i), fmt.Sprintf("h%d", i), vecAlpha0a, vecAlpha0b)
	}
	source.docs[fixtureAlphaID] = docs
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	conn := chtest.Open(t, target.URL, target.Database)
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	for i, step := range []struct {
		name                  string
		change                func(docs []storage.VectorPushDoc) []storage.VectorPushDoc
		sentDocs, sentChunks  int
		totalDocs, totalChunk int
	}{
		{"added document", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			return append(d, vdoc(fixtureAlphaID, key("d6"), 6, "text 6", "h6", vecAlpha1, vecBeta0))
		}, 1, 2, 7, 14},
		{"grown last document", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[6] = vdoc(fixtureAlphaID, key("d6"), 6, "text 6 grown", "h6b", vecAlpha1, vecChild0, vecBeta0)
			return d
		}, 1, 2, 7, 15},
		{"source uuid", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[0].SourceUUID = "moved"
			return d
		}, 1, 0, 7, 15},
		{"ordinal", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[1].Ordinal = 40
			return d
		}, 1, 0, 7, 15},
		{"ordinal end", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[1].OrdinalEnd = 41
			return d
		}, 1, 0, 7, 15},
		{"subordinate", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[2].Subordinate = true
			return d
		}, 1, 0, 7, 15},
		{"offsets", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[3].OffsetsJSON = "[0,4]"
			return d
		}, 1, 0, 7, 15},
		{"embedding", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[4].Chunks[1].Embedding = vecChild0
			return d
		}, 0, 1, 7, 15},
		{"dropped chunk", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			d[6].Chunks = d[6].Chunks[:2]
			return d
		}, 0, 0, 7, 14},
		{"dropped document", func(d []storage.VectorPushDoc) []storage.VectorPushDoc {
			return d[1:]
		}, 0, 0, 6, 12},
	} {
		docsBefore, chunksBefore := newestVersion(t, conn, "vector_documents"), newestVersion(t, conn, "vector_chunks")
		source.docs[fixtureAlphaID] = step.change(source.docs[fixtureAlphaID])
		source.hashes[fixtureAlphaID] = fmt.Sprintf("alpha-step-%d", i)
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err, step.name)
		assert.Equal(t, 1, res.Vectors.SessionsPushed, step.name)
		assert.Equal(t, step.sentDocs, res.Vectors.DocsPushed, step.name)
		assert.Equal(t, step.sentChunks, res.Vectors.ChunksPushed, step.name)
		assert.Equal(t, step.sentDocs, chtest.Count(t, conn, "vector_documents", "push_version > ?", docsBefore), step.name)
		assert.Equal(t, step.sentChunks, chtest.Count(t, conn, "vector_chunks", "push_version > ?", chunksBefore), step.name)
		assert.Equal(t, step.totalDocs, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID), step.name)
		assert.Equal(t, step.totalChunk, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID), step.name)
	}

	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents",
		"doc_key = ? AND ordinal = 40 AND ordinal_end = 41", key("d1")))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "doc_key = ? AND subordinate", key("d2")))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "doc_key = ? AND offsets = '[0,4]'", key("d3")))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "doc_key = ? AND content = 'text 6 grown'", key("d6")))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "doc_key = ?", key("d0")))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks",
		"doc_key = ? AND chunk_index = 1 AND embedding = [0, 0, 0, 1]", key("d4")))
}

// TestVectorPushReplacesChunksBehindACurrentDocument pins that a document row
// that already matches does not vouch for its chunks. A flush that stopped
// between its two inserts, or another archive pushing the session under a
// different generation, leaves the new document next to this generation's
// chunks of its old text.
func TestVectorPushReplacesChunksBehindACurrentDocument(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	conn := chtest.Open(t, target.URL, target.Database)
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	betaKey := fixtureDocKey(fixtureBetaID, "d0")
	require.NoError(t, insertRows(ctx, conn, "vector_documents", [][]any{{
		betaKey, fixtureBetaID, "", int64(0), int64(0), false, "[]", "beta edited", "h-b0-edited", newPushVersion(),
	}}))
	source.hashes[fixtureBetaID] = "beta-v2"
	source.docs[fixtureBetaID] = []storage.VectorPushDoc{
		vdoc(fixtureBetaID, betaKey, 0, "beta edited", "h-b0-edited", vecChild0),
	}
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	assert.Zero(t, res.Vectors.DocsPushed)
	assert.Equal(t, 1, res.Vectors.ChunksPushed)
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks",
		"doc_key = ? AND embedding = [0, 0, 0, 1]", betaKey))
}

// TestVectorPushNewGenerationSendsEveryChunk pins that a new generation
// receives all of its chunks although the mirror already holds the documents
// and another generation's chunks for them.
func TestVectorPushNewGenerationSendsEveryChunk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	conn := chtest.Open(t, target.URL, target.Database)
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	source.gen.Fingerprint = "fp-next-gen"
	source.docs[fixtureBetaID][0].Chunks[0].Embedding = vecChild0
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Vectors.SessionsPushed)
	assert.Equal(t, 4, res.Vectors.ChunksPushed)

	// A later change under the new generation compares against its own
	// chunks and leaves the old generation's alone: beta's first document
	// takes the embedding the old generation holds, which is still a change.
	source.hashes[fixtureBetaID] = "beta-v2"
	source.docs[fixtureBetaID][0].Chunks[0].Embedding = vecBeta0
	source.docs[fixtureBetaID] = append(source.docs[fixtureBetaID],
		vdoc(fixtureBetaID, fixtureDocKey(fixtureBetaID, "d1"), 1, "beta second", "h-b1", vecAlpha1))
	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Vectors.DocsPushed)
	assert.Equal(t, 2, res.Vectors.ChunksPushed)
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks",
		"generation_fingerprint = ? AND doc_key = ? AND embedding = [0, 0, 1, 0]",
		"fp-next-gen", fixtureDocKey(fixtureBetaID, "d0")))
	assert.Equal(t, 5, chtest.Count(t, conn, "vector_chunks", "generation_fingerprint = ?", "fp-next-gen"))
	assert.Equal(t, 4, chtest.Count(t, conn, "vector_chunks", "generation_fingerprint = ?", vectorFixtureFP))
}

func seedOwnedMirrorSessions(t *testing.T, ctx context.Context, conn *sql.DB, archiveID string, sessionIDs ...string) {
	t.Helper()
	if len(sessionIDs) == 0 {
		return
	}
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO sessions (id, project, source_archive_id, push_version) VALUES (?, ?, ?, ?)")
	require.NoError(t, err)
	defer func() { _ = stmt.Close() }()
	for _, id := range sessionIDs {
		_, err := stmt.ExecContext(ctx, id, "p", archiveID, uint64(1))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

// TestVectorStatementsFindSessionsWithUnusualIDs pins that the flush and
// eviction statements still reach every row of a session whose id holds
// characters DocKey escapes or a query parameter value would decode
// (backslash, tab, quote, ':', '%'), and leave a session whose id is a raw
// prefix of it alone.
func TestVectorStatementsFindSessionsWithUnusualIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	conn := chtest.Open(t, target.URL, target.Database)
	odd := `a\b` + "\t" + `'c:%3A#`
	neighbor := `a\b`
	seedOwnedMirrorSessions(t, ctx, conn, s.archiveID, odd, neighbor)
	flush := func(sessionID string, docs ...storage.VectorPushDoc) {
		t.Helper()
		state, err := s.readVectorPushState(ctx, vectorFixtureFP, []string{sessionID})
		require.NoError(t, err)
		b := s.newVectorBatch(vectorFixtureFP)
		b.add(sessionID, "hash", docs)
		if st, ok := state[sessionID]; ok {
			b.recordPrevStateVersion(sessionID, st.version)
		}
		require.NoError(t, s.flushVectorBatch(ctx, b))
	}
	flush(odd,
		vdoc(odd, fixtureDocKey(odd, "d0"), 0, "odd first", "h-o0", vecAlpha0a),
		vdoc(odd, fixtureDocKey(odd, "d1"), 1, "odd second", "h-o1", vecAlpha1))
	flush(neighbor, vdoc(neighbor, fixtureDocKey(neighbor, "d0"), 0, "neighbor", "h-n0", vecBeta0))

	flush(odd, vdoc(odd, fixtureDocKey(odd, "d0"), 0, "odd first", "h-o0", vecAlpha0a))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ?", odd),
		"a re-flush removes the document the session no longer holds")
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "session_id = ?", odd))

	require.NoError(t, s.evictVectorSessions(ctx, vectorFixtureFP, []string{odd}))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "session_id = ?", odd))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "session_id = ?", odd))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ?", neighbor))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "session_id = ?", neighbor))
}

// TestVectorStatementsHandleBatchSizes pins that the flush and eviction
// statements run within the server's limits and remove exactly the batch's rows
// at the largest batch with a doc_key condition, the smallest without one, and
// the largest batch a push sends.
func TestVectorStatementsHandleBatchSizes(t *testing.T) {
	t.Parallel()
	for _, size := range []int{vectorKeyConditionSessions, vectorKeyConditionSessions + 1, idBatchSize} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			s := newTestSync(t, local, target, storage.PusherOptions{})
			conn := chtest.Open(t, target.URL, target.Database)
			ids := make([]string, size)
			batch := s.newVectorBatch(vectorFixtureFP)
			for i := range ids {
				ids[i] = fmt.Sprintf("batch-%03d", i)
				batch.add(ids[i], "hash", []storage.VectorPushDoc{
					vdoc(ids[i], fixtureDocKey(ids[i], "kept"), 0, "kept", "h0", vecAlpha0a),
				})
			}
			survivor := "batch-survivor"
			batch.add(survivor, "hash", []storage.VectorPushDoc{
				vdoc(survivor, fixtureDocKey(survivor, "kept"), 0, "kept", "h0", vecAlpha0a),
			})
			seedOwnedMirrorSessions(t, ctx, conn, s.archiveID, append(slices.Clone(ids), survivor)...)
			require.NoError(t, s.flushVectorBatch(ctx, batch))
			require.Equal(t, size+1, chtest.Count(t, conn, "vector_chunks", ""))

			require.NoError(t, s.evictVectorSessions(ctx, vectorFixtureFP, ids))

			assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", ""))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", ""))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "session_id = ?", survivor))
		})
	}
}

// TestVectorFlushHandlesKeysOverOneStatementsLimit pins that a flush whose
// rewritten keys exceed what one statement may carry over HTTP still removes
// exactly the rows the batch no longer holds. One session holds 4,000
// documents, and one of them holds 6,000 chunks, so the keys of the session,
// and of that one document, each span several statements. The test applies the
// HTTP limit over the native protocol too, so either transport covers the
// split.
func TestVectorFlushHandlesKeysOverOneStatementsLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	s.vectorFlushKeysBytes = vectorFlushKeysBytes
	conn := chtest.Open(t, target.URL, target.Database)
	const (
		session  = "long-session"
		docCount = 4000
		bigDoc   = 2000
	)
	seedOwnedMirrorSessions(t, ctx, conn, s.archiveID, session)
	docKey := func(i int) string { return fixtureDocKey(session, fmt.Sprintf("d%04d", i)) }
	docs := func(dropped func(int) bool, bigChunks int) []storage.VectorPushDoc {
		var out []storage.VectorPushDoc
		for i := range docCount {
			if dropped(i) {
				continue
			}
			chunks := [][]float32{vecAlpha0a}
			if i == bigDoc {
				chunks = make([][]float32, bigChunks)
				for c := range chunks {
					chunks[c] = vecAlpha1
				}
			}
			out = append(out, vdoc(session, docKey(i), i, "content", "h", chunks...))
		}
		return out
	}
	flush := func(docs []storage.VectorPushDoc) {
		t.Helper()
		state, err := s.readVectorPushState(ctx, vectorFixtureFP, []string{session})
		require.NoError(t, err)
		b := s.newVectorBatch(vectorFixtureFP)
		b.add(session, "hash", docs)
		if st, ok := state[session]; ok {
			b.recordPrevStateVersion(session, st.version)
		}
		require.NoError(t, s.flushVectorBatch(ctx, b))
	}

	flush(docs(func(int) bool { return false }, 6000))
	require.Equal(t, docCount, chtest.Count(t, conn, "vector_documents", ""))
	// Another generation embedded the big document, a document that stays,
	// and one that vanishes. Its chunks go only with a vanished document.
	require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{
		{"fp-other-gen", docKey(bigDoc), int64(0), session, vecAlpha0a, uint64(1)},
		{"fp-other-gen", docKey(bigDoc), int64(3000), session, vecAlpha0a, uint64(1)},
		{"fp-other-gen", docKey(bigDoc), int64(5999), session, vecAlpha0a, uint64(1)},
		{"fp-other-gen", docKey(3999), int64(0), session, vecAlpha0a, uint64(1)},
		{"fp-other-gen", docKey(1), int64(0), session, vecAlpha0a, uint64(1)},
	}))

	// Every document ending in 1 vanishes, and the big document keeps its
	// first 4,500 chunks.
	flush(docs(func(i int) bool { return i%10 == 1 }, 4500))

	assert.Equal(t, 3600, chtest.Count(t, conn, "vector_documents", ""))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "doc_key = ?", docKey(1)))
	assert.Equal(t, 3599+4500, chtest.Count(t, conn, "vector_chunks",
		"generation_fingerprint = ?", vectorFixtureFP))
	assert.Equal(t, 4500, chtest.Count(t, conn, "vector_chunks",
		"generation_fingerprint = ? AND doc_key = ? AND chunk_index < 4500", vectorFixtureFP, docKey(bigDoc)))
	assert.Equal(t, 4, chtest.Count(t, conn, "vector_chunks", "generation_fingerprint = ?", "fp-other-gen"))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "doc_key = ?", docKey(1)))
}

// TestVectorEvictionReadsOnlyTheSessionsKeyRanges pins that reading a session's
// chunks skips the key ranges other sessions hold, the reason the vector
// statements carry a doc_key condition on top of their session_id filter.
func TestVectorEvictionReadsOnlyTheSessionsKeyRanges(t *testing.T) {
	t.Parallel()
	// Four-row granules let one part of 64 rows hold 16 granules, so pruning
	// shows without the 8192-row default granularity.
	const rows, granularity = 64, 4
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	conn := chtest.Open(t, target.URL, target.Database)
	spec, ok := tableByName("vector_chunks")
	require.True(t, ok)
	// ClickHouse cannot alter index_granularity in place, so recreate the table.
	_, err := conn.ExecContext(t.Context(), "DROP TABLE vector_chunks SYNC")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		spec.createSQL()+fmt.Sprintf(" SETTINGS index_granularity = %d", granularity))
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO vector_chunks (generation_fingerprint, doc_key, chunk_index, session_id, embedding, push_version)
		SELECT ?, concat('u:', sid, ':d'), 0, sid, [0.5], 1
		FROM (SELECT concat('session-', leftPad(toString(number), 8, '0')) AS sid FROM numbers(?))`,
		vectorFixtureFP, rows)
	require.NoError(t, err)
	comment := "vector-eviction-pruning-" + target.Database
	ctx := chdriver.Context(t.Context(), chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
	evicted := fmt.Sprintf("session-%08d", rows/2)

	bounds, err := s.vectorEvictionBounds(ctx, vectorFixtureFP, []string{evicted})
	require.NoError(t, err)
	require.Equal(t, map[string]uint64{evicted: 1}, bounds)

	_, err = conn.ExecContext(t.Context(), `SYSTEM FLUSH LOGS query_log`)
	require.NoError(t, err)
	var read uint64
	require.NoError(t, conn.QueryRowContext(t.Context(), `
		SELECT read_rows FROM system.query_log
		WHERE type = 'QueryFinish' AND log_comment = ?`, comment).Scan(&read))
	assert.Less(t, read, uint64(rows/2))
}

// TestVectorPushFailedFlushKeepsSessionsStale pins that a flush failing
// after its rows land records no push state for any of its sessions, so the
// next push repeats them instead of trusting the half-finished write.
func TestVectorPushFailedFlushKeepsSessionsStale(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	conn := chtest.Open(t, target.URL, target.Database)

	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	source.hashes[fixtureAlphaID] = "alpha-v2"
	source.hashes[fixtureBetaID] = "beta-v2"
	var flushed []string
	boom := errors.New("injected vector state failure")
	s.hooks = &pushHooks{beforeVectorState: func(ids []string) error {
		flushed = append(flushed, ids...)
		return boom
	}}
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, boom)
	assert.ElementsMatch(t, []string{fixtureAlphaID, fixtureBetaID}, flushed,
		"both changed sessions share one flush")
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
		"session_id = ? AND doc_agg_hash = ?", fixtureAlphaID, "alpha-v1"))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
		"session_id = ? AND doc_agg_hash = ?", fixtureBetaID, "beta-v1"))

	s.hooks = nil
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Vectors.SessionsPushed, "the failed flush's sessions are repeated")
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
		"session_id = ? AND doc_agg_hash = ?", fixtureAlphaID, "alpha-v2"))
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
		"session_id = ? AND doc_agg_hash = ?", fixtureBetaID, "beta-v2"))
}

func TestVectorPushSkipsWithoutSourceOrGeneration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)

	plain := newTestSync(t, local, target, storage.PusherOptions{})
	res, err := plain.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, res.Vectors.Skipped)
	assert.Equal(t, "no vector source configured", res.Vectors.SkippedReason)

	noGen := newTestSync(t, local, target, storage.PusherOptions{
		VectorSource: &fakeVectorSource{hasGen: false},
	})
	res, err = noGen.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, res.Vectors.Skipped)
	assert.Equal(t, "no active local generation", res.Vectors.SkippedReason)
	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_generations", ""))
}

// TestVectorPushFollowsMirrorResidency pins ownership by archive: a session
// the local index embeds but the session phase did not mirror (out of the
// project scope) gets no vectors, and a mirrored session that later leaves
// the scope has its vectors evicted with it.
func TestVectorPushFollowsMirrorResidency(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	source.hashes["ghost"] = "g-v1"
	source.docs["ghost"] = []storage.VectorPushDoc{vdoc("ghost", fixtureDocKey("ghost", "d0"), 0, "ghost", "h-g", vecBeta0)}
	conn := chtest.Open(t, target.URL, target.Database)

	all := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	res, err := all.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Vectors.SessionsPushed, "the ghost session has no mirror row and is skipped")
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "session_id = ?", "ghost"))

	scoped := newTestSync(t, local, target, storage.PusherOptions{
		Projects: []string{"alpha"}, VectorSource: source,
	})
	res, err = scoped.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID),
		"the session phase removed beta from the mirror")
	assert.Equal(t, 1, res.Vectors.SessionsEvicted)
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 0, chtest.Count(t, conn, "vector_push_state", "session_id = ?", fixtureBetaID))
	assert.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))
}

// TestVectorPushStaleStateReplacedAfterForeignPublishAndExclude pins that a
// pre-upgrade stale vector_push_state row left behind by archive A does not
// cause A to skip uploading its own vectors after archive B published and
// excluded the session with different vector text.
func TestVectorPushStaleStateReplacedAfterForeignPublishAndExclude(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	localB := seedFixtureArchive(t)
	_, err := localB.RawWriter().ExecContext(ctx,
		"UPDATE archive_metadata SET value = ? WHERE key = ?",
		"archive-b-stale-vec-test", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)

	sourceA := newFixtureVectorSource()
	sourceB := newFixtureVectorSource()
	sourceB.hashes[fixtureAlphaID] = "b-alpha-v1"
	sourceB.docs[fixtureAlphaID] = []storage.VectorPushDoc{
		vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "b0"), 0, "archive B private text", "h-b0", vecBeta0),
	}

	syncA := newTestSync(t, localA, target, storage.PusherOptions{VectorSource: sourceA})
	syncB := newTestSync(t, localB, target, storage.PusherOptions{VectorSource: sourceB})
	require.NotEqual(t, syncA.archiveID, syncB.archiveID)

	// Initial push by A records A's vectors and vector_push_state.
	_, err = syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	var savedHash string
	var savedVer uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT doc_agg_hash, push_version FROM vector_push_state FINAL WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id = ?",
		syncA.archiveID, vectorFixtureFP, fixtureAlphaID,
	).Scan(&savedHash, &savedVer))

	// A excludes alpha with vectors disabled, then simulate a pre-upgrade
	// mirror where A's stale vector_push_state row remained behind.
	narrowA := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"beta"}})
	_, err = narrowA.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, insertRows(ctx, conn, "vector_push_state", [][]any{
		{syncA.archiveID, vectorFixtureFP, fixtureAlphaID, savedHash, savedVer},
	}))

	// B publishes alpha with B's text, then excludes alpha. Current push code
	// already clears A's pre-upgrade stale vector_push_state on ownership
	// acquisition and deletes B's unshared vector_documents on exclusion.
	_, err = syncB.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, chtest.Count(t, conn, "vector_push_state", "source_archive_id = ? AND session_id = ?", syncA.archiveID, fixtureAlphaID))
	narrowB := newTestSync(t, localB, target, storage.PusherOptions{Projects: []string{"beta"}, VectorSource: sourceB})
	_, err = narrowB.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "archive B private text"))

	// Now seed the exact pre-upgrade mirror residue (A's stale state row plus
	// B's orphaned vector_documents/vector_chunks left behind before upgrade).
	require.NoError(t, insertRows(ctx, conn, "vector_push_state", [][]any{
		{syncA.archiveID, vectorFixtureFP, fixtureAlphaID, savedHash, savedVer},
	}))
	require.NoError(t, insertRows(ctx, conn, "vector_documents", [][]any{
		{fixtureDocKey(fixtureAlphaID, "b0"), fixtureAlphaID, "b0", int32(0), int32(0), false, "[]", "archive B private text", "h-b0", savedVer + 1},
	}))
	require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{
		{vectorFixtureFP, fixtureDocKey(fixtureAlphaID, "b0"), int64(0), fixtureAlphaID, vecBeta0, savedVer + 1},
	}))
	require.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "archive B private text"))

	// A restores alpha: newly acquiring mirror ownership must invalidate A's
	// stale vector_push_state so A re-uploads its own vectors and replaces B's.
	restoreA := newTestSync(t, localA, target, storage.PusherOptions{VectorSource: sourceA})
	res, err := restoreA.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "archive B private text"),
		"restoring session must replace foreign archive vector document text")
	assert.Equal(t, 2, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID))

	// Also verify restoration clears unshared foreign vectors when vectors are
	// disabled or when A has no local vector documents for alpha.
	for _, tc := range []struct {
		name           string
		disableVectors bool
	}{
		{name: "vectors disabled", disableVectors: true},
		{name: "no local vector documents", disableVectors: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			subCtx := t.Context()
			subLocalA, subTarget := seedFixture(t)
			subLocalB := seedFixtureArchive(t)
			_, err := subLocalB.RawWriter().ExecContext(subCtx,
				"UPDATE archive_metadata SET value = ? WHERE key = ?",
				"archive-b-stale-vec-"+tc.name, db.ArchiveMetadataArchiveIDKey)
			require.NoError(t, err)
			subConn := chtest.Open(t, subTarget.URL, subTarget.Database)

			subSrcA := newFixtureVectorSource()
			subSrcB := newFixtureVectorSource()
			subSrcB.hashes[fixtureAlphaID] = "b-alpha-v1"
			subSrcB.docs[fixtureAlphaID] = []storage.VectorPushDoc{
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "b0"), 0, "archive B private text", "h-b0", vecBeta0),
			}

			subSyncA := newTestSync(t, subLocalA, subTarget, storage.PusherOptions{VectorSource: subSrcA})
			subSyncB := newTestSync(t, subLocalB, subTarget, storage.PusherOptions{VectorSource: subSrcB})
			_, err = subSyncA.Push(subCtx, false, nil)
			require.NoError(t, err)
			var subHash string
			var subVer uint64
			require.NoError(t, subConn.QueryRowContext(subCtx,
				"SELECT doc_agg_hash, push_version FROM vector_push_state FINAL WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id = ?",
				subSyncA.archiveID, vectorFixtureFP, fixtureAlphaID,
			).Scan(&subHash, &subVer))

			_, err = newTestSync(t, subLocalA, subTarget, storage.PusherOptions{Projects: []string{"beta"}}).Push(subCtx, false, nil)
			require.NoError(t, err)
			require.NoError(t, insertRows(subCtx, subConn, "vector_push_state", [][]any{
				{subSyncA.archiveID, vectorFixtureFP, fixtureAlphaID, subHash, subVer},
			}))

			_, err = subSyncB.PushWithOptions(subCtx, storage.PushOptions{Full: true}, nil)
			require.NoError(t, err)
			_, err = newTestSync(t, subLocalB, subTarget, storage.PusherOptions{Projects: []string{"beta"}, VectorSource: subSrcB}).Push(subCtx, false, nil)
			require.NoError(t, err)
			require.Zero(t, chtest.Count(t, subConn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "archive B private text"))

			// Seed the pre-upgrade residue (A's stale state + B's orphaned docs/chunks)
			// and verify A clears it even when vectors are disabled or empty.
			require.NoError(t, insertRows(subCtx, subConn, "vector_push_state", [][]any{
				{subSyncA.archiveID, vectorFixtureFP, fixtureAlphaID, subHash, subVer},
			}))
			require.NoError(t, insertRows(subCtx, subConn, "vector_documents", [][]any{
				{fixtureDocKey(fixtureAlphaID, "b0"), fixtureAlphaID, "b0", int32(0), int32(0), false, "[]", "archive B private text", "h-b0", subVer + 1},
			}))
			require.NoError(t, insertRows(subCtx, subConn, "vector_chunks", [][]any{
				{vectorFixtureFP, fixtureDocKey(fixtureAlphaID, "b0"), int64(0), fixtureAlphaID, vecBeta0, subVer + 1},
			}))
			require.Equal(t, 1, chtest.Count(t, subConn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "archive B private text"))

			var opts storage.PusherOptions
			if !tc.disableVectors {
				delete(subSrcA.hashes, fixtureAlphaID)
				delete(subSrcA.docs, fixtureAlphaID)
				opts.VectorSource = subSrcA
			}
			_, err = newTestSync(t, subLocalA, subTarget, opts).Push(subCtx, false, nil)
			require.NoError(t, err)
			assert.Zero(t, chtest.Count(t, subConn, "vector_documents", "session_id = ?", fixtureAlphaID),
				"foreign vector documents must be removed when restoring without local vectors")
			assert.Zero(t, chtest.Count(t, subConn, "vector_chunks", "session_id = ?", fixtureAlphaID),
				"foreign vector chunks must be removed when restoring without local vectors")
		})
	}
}

func TestVectorPushDeletionOnlyScopedPushReportsEvictions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)
	source := newFixtureVectorSource()

	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Greater(t, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureBetaID), 0)

	require.NoError(t, local.SoftDeleteSession(ctx, fixtureBetaID))
	_, err = local.DeleteSessionIfTrashed(ctx, fixtureBetaID)
	require.NoError(t, err)

	res, err := s.PushWithOptions(ctx, storage.PushOptions{ScopeVectorsToChangedSessions: true}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Vectors.SessionsEvicted, "deletion-only scoped watch push must count deleted session vector evictions")
	assert.Zero(t, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureBetaID))
	assert.Zero(t, chtest.Count(t, conn, "vector_push_state", "source_archive_id = ? AND session_id = ?", s.archiveID, fixtureBetaID))
}

// TestArchiveResidentSessionIDsMatchesFinalRows pins the residency answer for
// a candidate list that fits one id batch and one that needs several, which
// reads the archive's sessions instead of listing the ids. Only ids whose
// current row names this archive are resident: a row another archive pushed
// later wins under FINAL.
func TestArchiveResidentSessionIDsMatchesFinalRows(t *testing.T) {
	t.Parallel()
	for _, size := range []int{6, idBatchSize + 5} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			s := newTestSync(t, local, target, storage.PusherOptions{})
			conn := chtest.Open(t, target.URL, target.Database)
			insert := func(id, archive string, version uint64) {
				t.Helper()
				_, err := conn.ExecContext(ctx,
					`INSERT INTO sessions (id, project, source_archive_id, push_version) VALUES (?, ?, ?, ?)`,
					id, "p", archive, version)
				require.NoError(t, err)
			}
			insert("mine", s.archiveID, 1)
			insert("unlisted-mine", s.archiveID, 1)
			insert("theirs", "other-archive", 1)
			insert("moved", s.archiveID, 1)
			insert("moved", "other-archive", 2)
			insert("claimed-foreign", s.archiveID, 1)
			_, err := conn.ExecContext(ctx,
				`INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)`,
				sessionClaimKey("claimed-foreign"), encodeSessionClaim("other-archive", "host-b"), 2)
			require.NoError(t, err)
			insert("snapshot-foreign", s.archiveID, 1)
			_, err = conn.ExecContext(ctx,
				`INSERT INTO `+usageSessionSnapshotTable+` (id, source_archive_id, push_version) VALUES (?, ?, ?)`,
				"snapshot-foreign", "other-archive", 2)
			require.NoError(t, err)

			ids := []string{"mine", "theirs", "moved", "claimed-foreign", "snapshot-foreign", "absent"}
			expected := map[string]bool{"mine": true}
			var padIDs []string
			for i := len(ids); i < size; i++ {
				if size > idBatchSize {
					id := fmt.Sprintf("pad-%03d", i)
					padIDs = append(padIDs, id)
					ids = append(ids, id)
					expected[id] = true
				} else {
					ids = append(ids, fmt.Sprintf("absent-%03d", i))
				}
			}
			seedOwnedMirrorSessions(t, ctx, conn, s.archiveID, padIDs...)
			require.Len(t, ids, size)

			resident, err := s.archiveResidentSessionIDs(ctx, ids)
			require.NoError(t, err)
			assert.Equal(t, expected, resident)
		})
	}
}

// TestVectorPushScopedPromotesUntilArchiveCompletes pins the watch-mode
// contract: a change-scoped push reconciles generation-wide until this
// archive has recorded a clean generation-wide pass, then reads only its
// changed sessions. The first push is full, so it ignores the scope. Losing
// the marker (an interrupted pass) promotes a scoped push again even though
// the generation row itself is registered.
func TestVectorPushScopedPromotesUntilArchiveCompletes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	conn := chtest.Open(t, target.URL, target.Database)

	res, err := s.PushWithOptions(ctx, storage.PushOptions{ScopeVectorsToChangedSessions: true}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Vectors.SessionsPushed)
	require.Len(t, source.genScopes, 1, "a full push exports generation-wide")
	assert.Nil(t, source.genScopes[0])
	assert.Nil(t, source.hashScopes[len(source.hashScopes)-1])

	appendMessage(t, local, fixtureBetaID, "beta again", "2026-01-11T00:10:00.000Z")
	source.hashes[fixtureBetaID] = "beta-v2"
	res, err = s.PushWithOptions(ctx, storage.PushOptions{ScopeVectorsToChangedSessions: true}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsPushed, "only beta changed relationally")
	assert.Equal(t, 1, res.Vectors.SessionsPushed)
	assert.Equal(t, []string{fixtureBetaID}, source.hashScopes[len(source.hashScopes)-1],
		"a scoped push reads local hashes only for the changed sessions")

	_, err = conn.ExecContext(ctx,
		`DELETE FROM vector_push_state WHERE source_archive_id = ? AND session_id = ''`, s.archiveID)
	require.NoError(t, err)
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_generations", "fingerprint = ?", vectorFixtureFP))
	appendMessage(t, local, fixtureBetaID, "beta third", "2026-01-11T00:20:00.000Z")
	source.hashes[fixtureBetaID] = "beta-v3"
	res, err = s.PushWithOptions(ctx, storage.PushOptions{ScopeVectorsToChangedSessions: true}, nil)
	require.NoError(t, err)
	assert.Nil(t, source.hashScopes[len(source.hashScopes)-1],
		"a registered generation without this archive's completion marker still promotes")
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state",
		"source_archive_id = ? AND session_id = ''", s.archiveID))
}

// TestVectorPushPromotedExportNotReady pins that a scoped push whose
// promotion to generation-wide finds the local index not ready reports the
// phase skipped instead of failing or panicking on the unopened export.
func TestVectorPushPromotedExportNotReady(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	// Dropping the completion marker makes the next scoped push promote.
	conn := chtest.Open(t, target.URL, target.Database)
	_, err = conn.ExecContext(ctx,
		`DELETE FROM vector_push_state WHERE source_archive_id = ? AND session_id = ''`, s.archiveID)
	require.NoError(t, err)
	appendMessage(t, local, fixtureBetaID, "beta again", "2026-01-11T00:10:00.000Z")
	source.hashes[fixtureBetaID] = "beta-v2"
	source.notReadyUnscoped = true
	source.genScopes = nil

	res, err := s.PushWithOptions(ctx, storage.PushOptions{ScopeVectorsToChangedSessions: true}, nil)
	require.NoError(t, err)
	assert.True(t, res.Vectors.Skipped)
	assert.Equal(t, storage.ErrVectorSourceNotReady.Error(), res.Vectors.SkippedReason)
	require.Len(t, source.genScopes, 2, "scoped export, then the promoted export that was not ready")
}

// TestVectorPushEvictionKeepsOtherArchiveVectors pins the handoff: once
// another archive owns a session, the former owner's eviction drops only
// its own state row. Ownership is a state row, or the session mirrored
// under the other archive with its chunks in place and no state row yet (a
// push mirrors sessions before chunks, and chunks before its state row).
func TestVectorPushEvictionKeepsOtherArchiveVectors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		claim func(t *testing.T, conn *sql.DB, version uint64)
	}{
		{"state row", func(t *testing.T, conn *sql.DB, version uint64) {
			require.NoError(t, insertRows(t.Context(), conn, "vector_push_state", [][]any{{
				"other-archive", vectorFixtureFP, fixtureBetaID, "beta-other-v1", version,
			}}))
		}},
		{"mirrored residency", func(t *testing.T, conn *sql.DB, version uint64) {
			_, err := conn.ExecContext(t.Context(),
				`INSERT INTO sessions (id, project, source_archive_id, push_version) VALUES (?, ?, ?, ?)`,
				fixtureBetaID, "beta", "other-archive", version)
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			local, target := seedFixture(t)
			source := newFixtureVectorSource()
			s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
			conn := chtest.Open(t, target.URL, target.Database)
			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)

			version := newPushVersion()
			require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{{
				vectorFixtureFP, fixtureDocKey(fixtureBetaID, "other"), int64(0), fixtureBetaID, vecBeta0, version,
			}}))
			tc.claim(t, conn, version)

			delete(source.hashes, fixtureBetaID)
			delete(source.docs, fixtureBetaID)
			res, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Vectors.SessionsEvicted)
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_push_state",
				"source_archive_id = ? AND session_id = ?", s.archiveID, fixtureBetaID))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "doc_key = ?", fixtureDocKey(fixtureBetaID, "other")),
				"the other archive's chunk survives the former owner's eviction")
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureBetaID),
				"documents stay while any generation still holds chunks for the session")

			// An eviction deletes only through the chunk version it observed
			// with the owner check, so chunks inserted between that read and
			// the delete survive.
			bounds, err := s.vectorEvictionBounds(ctx, vectorFixtureFP, []string{fixtureAlphaID, fixtureBetaID})
			require.NoError(t, err)
			require.NotContains(t, bounds, fixtureBetaID, "beta has another owner")
			newest := bounds[fixtureAlphaID]
			require.NotZero(t, newest)
			require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{{
				vectorFixtureFP, fixtureDocKey(fixtureAlphaID, "concurrent"), int64(0), fixtureAlphaID, vecAlpha0a, newest + 1,
			}}))
			require.NoError(t, s.deleteVectorChunksThrough(ctx, vectorFixtureFP, bounds, nil))
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "session_id = ? AND push_version <= ?", fixtureAlphaID, newest))
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "doc_key = ?", fixtureDocKey(fixtureAlphaID, "concurrent")),
				"chunks newer than the observed version survive the bounded delete")
		})
	}
}

// TestVectorPushUsageOnlyClearsArchiveVectors pins the archive policy: once
// the local archive keeps usage only, a push evicts every vector row this
// archive recorded, whether or not a vector source is still attached, and
// leaves another archive's rows for the same session alone.
func TestVectorPushUsageOnlyClearsArchiveVectors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		detach bool
	}{
		{"attached", false},
		{"detached", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			local, target := seedFixture(t)
			source := newFixtureVectorSource()
			s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
			conn := chtest.Open(t, target.URL, target.Database)
			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			require.Equal(t, 4, chtest.Count(t, conn, "vector_chunks", ""))

			version := newPushVersion()
			require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{{
				vectorFixtureFP, fixtureDocKey(fixtureBetaID, "other"), int64(0), fixtureBetaID, vecBeta0, version,
			}}))
			require.NoError(t, insertRows(ctx, conn, "vector_push_state", [][]any{{
				"other-archive", vectorFixtureFP, fixtureBetaID, "beta-other-v1", version,
			}}))

			// A push under a second generation that stopped after its chunks landed
			// but before its state row: nothing but the session's archive leads back
			// to those chunks, and alpha's ordinary eviction under the fixture
			// generation does not touch them.
			const otherGen = "fp-second-gen"
			require.NoError(t, insertRows(ctx, conn, "vector_chunks", [][]any{{
				otherGen, fixtureDocKey(fixtureAlphaID, "d0"), int64(0), fixtureAlphaID, vecAlpha0a, version,
			}}))
			require.Equal(t, 0, chtest.Count(t, conn, "vector_push_state", "generation_fingerprint = ?", otherGen))
			// A push that stopped right after inserting documents, on a session with
			// no chunks and no state row in any generation: only transcript text is
			// left, and only the archive-wide document sweep can remove it.
			require.NoError(t, insertRows(ctx, conn, "vector_documents", [][]any{{
				fixtureDocKey(fixtureChildID, "orphan"), fixtureChildID, "child-uuid", int64(0), int64(0), false,
				"[]", "child first", "h-c0", version,
			}}))
			require.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureChildID))
			require.Equal(t, 0, chtest.Count(t, conn, "vector_push_state", "session_id = ?", fixtureChildID))

			local.SetArchiveContent(config.ArchiveContentUsage)
			if tc.detach {
				s.vectorSource = nil
			}
			res, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.True(t, res.Vectors.Skipped)
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_push_state", "source_archive_id = ?", s.archiveID))
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID))
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_chunks", "generation_fingerprint = ?", otherGen),
				"chunks with no state row are swept through the session's archive")
			assert.Equal(t, 0, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureChildID),
				"a document with neither chunks nor a state row is swept by archive")
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "doc_key = ?", fixtureDocKey(fixtureBetaID, "other")),
				"the other archive's beta chunk survives")
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_push_state", "source_archive_id = 'other-archive'"))
		})
	}
}

func fixedEncoder(vec []float32) storage.VectorQueryEncoder {
	return func(context.Context, string) ([]float32, error) { return vec, nil }
}

func TestVectorSearcherServesSemanticAndHybrid(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	source.hashes[fixtureChildID] = "child-v1"
	source.docs[fixtureChildID] = []storage.VectorPushDoc{
		vdoc(fixtureChildID, fixtureDocKey(fixtureChildID, "d0"), 0, "child first", "h-c0", vecChild0),
	}
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	assert.False(t, store.HasSemantic())

	dim, found, err := LookupVectorGeneration(ctx, store.DB(), vectorFixtureFP)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, vectorFixtureDim, dim)
	gens, err := ListVectorGenerationInfo(ctx, store.DB())
	require.NoError(t, err)
	assert.Equal(t, []storage.VectorGenerationInfo{
		{Fingerprint: vectorFixtureFP, Model: "test-model", Dimension: vectorFixtureDim},
	}, gens)

	searcher := NewVectorSearcher(store.DB(), vectorFixtureFP, vectorFixtureDim, 20, fixedEncoder(vecAlpha0a))
	hits, err := dbtest.SemanticSearch(ctx, searcher, "alpha", 10)
	require.NoError(t, err)
	require.Len(t, hits, 4, "one hit per document: both alpha chunks roll up to alpha-d0")
	assert.Equal(t, fixtureAlphaID, hits[0].SessionID)
	assert.Equal(t, 0, hits[0].Ordinal)
	assert.InDelta(t, 1.0, hits[0].Score, 1e-5)
	assert.Equal(t, "alpha first", hits[0].Snippet)
	assert.Greater(t, hits[0].Score, hits[1].Score)

	t.Run("prepared expansion and exhaustion", func(t *testing.T) {
		encodes := 0
		prepared := NewVectorSearcher(store.DB(), vectorFixtureFP, vectorFixtureDim, 20, func(_ context.Context, query string) ([]float32, error) {
			encodes++
			assert.Equal(t, "alpha", query)
			return vecAlpha0a, nil
		})
		search, _, err := prepared.PrepareSemanticSearch(ctx, "alpha")
		require.NoError(t, err)
		for _, tc := range []struct {
			k         int
			exhausted bool
		}{{1, false}, {200, true}} {
			_, exhausted, err := search(ctx, tc.k)
			require.NoError(t, err)
			assert.Equal(t, tc.exhausted, exhausted)
			assert.Equal(t, 1, encodes)
		}
	})

	units, err := searcher.ResolveMessageUnits(ctx, []db.MessageRef{
		{SessionID: fixtureAlphaID, Ordinal: 1},
		{SessionID: fixtureBetaID, Ordinal: 7},
	})
	require.NoError(t, err)
	assert.Equal(t, fixtureDocKey(fixtureAlphaID, "d1"), units[0].DocKey)
	assert.Equal(t, fixtureAlphaID, units[0].SessionID)
	assert.Empty(t, units[1].DocKey, "a ref outside every unit resolves to zero")

	store.SetVectorSearcher(searcher)
	assert.True(t, store.HasSemantic())
	// Every fixture root session carries one user message, so the default
	// one-shot exclusion would hide them all; the searches opt them in.
	page, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "alpha", Mode: "semantic", Limit: 10, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, page.Matches)
	top := page.Matches[0]
	assert.Equal(t, fixtureAlphaID, top.SessionID)
	assert.Equal(t, 0, top.Ordinal)
	assert.Equal(t, [2]int{0, 0}, top.OrdinalRange)
	assert.Equal(t, "message", top.Location)
	assert.Equal(t, "alpha", top.Project)
	assert.Equal(t, fixtureMachine, top.Machine)
	require.NotNil(t, top.DisplayName)
	assert.Equal(t, "Alpha Saved Title", *top.DisplayName)
	require.NotNil(t, top.Score)
	assert.Contains(t, top.Snippet, "alpha first")

	// Child visibility belongs to Scope, not the sidebar's IncludeChildren:
	// the child session's own hit must survive with IncludeChildren off.
	childSearcher := NewVectorSearcher(store.DB(), vectorFixtureFP, vectorFixtureDim, 20, fixedEncoder(vecChild0))
	store.SetVectorSearcher(childSearcher)
	for _, mode := range []string{"semantic", "hybrid"} {
		childPage, err := store.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: "child first", Mode: mode, Limit: 10, IncludeOneShot: true,
		})
		require.NoError(t, err)
		require.NotEmpty(t, childPage.Matches, mode)
		assert.Equal(t, fixtureChildID, childPage.Matches[0].SessionID, mode)
	}
	store.SetVectorSearcher(searcher)

	scoped, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "alpha", Mode: "semantic", Limit: 10, Project: "beta", IncludeOneShot: true,
	})
	require.NoError(t, err)
	for _, m := range scoped.Matches {
		assert.Equal(t, fixtureBetaID, m.SessionID, "the session scope filters vector hits")
	}

	hybrid, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "beta first", Mode: "hybrid", Limit: 10, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, hybrid.Matches)
	var sawBeta bool
	for _, m := range hybrid.Matches {
		assert.Equal(t, fixtureMachine, m.Machine)
		if m.SessionID == fixtureAlphaID {
			require.NotNil(t, m.DisplayName)
			assert.Equal(t, "Alpha Saved Title", *m.DisplayName)
		} else {
			assert.Nil(t, m.DisplayName)
		}
		if m.SessionID == fixtureBetaID && m.Ordinal == 0 {
			sawBeta = true
			assert.Contains(t, m.Snippet, "beta first")
		}
	}
	assert.True(t, sawBeta, "the keyword leg surfaces the exact-phrase session")

	store.SetVectorSearcher(nil)
	store.SetSemanticUnavailableReason("semantic search: test reason")
	_, err = store.SearchContent(ctx, db.ContentSearchFilter{Pattern: "x", Mode: "semantic", Limit: 5})
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "test reason")
}

func TestVectorPushRepairsNamedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	source := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})

	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	repair, err := s.PushWithOptions(ctx, storage.PushOptions{
		FullVectorSessions: []string{fixtureAlphaID},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, repair.Vectors.SessionsPushed, "the named session is re-sent")
	assert.Equal(t, 2, repair.Vectors.DocsPushed, "a repair sends unchanged documents")
	assert.Equal(t, 3, repair.Vectors.ChunksPushed, "a repair sends unchanged chunks")
	assert.Equal(t, 1, repair.Vectors.SessionsUnchanged, "other sessions keep the hash skip")
}

func TestVectorPushRespectsEffectiveForeignOwnership(t *testing.T) {
	t.Parallel()
	for _, scoped := range []bool{false, true} {
		name := "all-sessions"
		if scoped {
			name = "changed-sessions"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			source := newFixtureVectorSource()
			s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
			conn := chtest.Open(t, target.URL, target.Database)

			// Initial push publishes both sessions and their vectors.
			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			require.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))

			// Another archive takes effective ownership of fixtureAlphaID via a
			// newer usage snapshot while our older sessions row is still present.
			transferOwnership := func() error {
				futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
				_, execErr := conn.ExecContext(ctx,
					"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
					fixtureAlphaID, "other-archive", futureVer)
				return execErr
			}

			// Update local vector hashes and trigger either a full-generation or
			// changed-session vector upload. In the changed-sessions case, the
			// ownership transfer happens after the relational phase so alpha stays
			// in vectorScope when pushVectors checks effective ownership.
			source.hashes[fixtureAlphaID] = "alpha-local-update"
			if scoped {
				appendMessage(t, local, fixtureAlphaID, "alpha local change", "2026-01-12T00:00:00.000Z")
				s.hooks = &pushHooks{beforeCuration: transferOwnership}
			} else {
				require.NoError(t, transferOwnership())
			}
			appendMessage(t, local, fixtureBetaID, "beta changed", "2026-01-12T00:00:00.000Z")
			source.hashes[fixtureBetaID] = "beta-v2"

			opts := storage.PushOptions{
				FullVectors:                   !scoped,
				ScopeVectorsToChangedSessions: scoped,
			}
			res, err := s.PushWithOptions(ctx, opts, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Vectors.SessionsPushed, "only beta (still owned by this archive) must be pushed")
			assert.Equal(t, 1, res.Vectors.SessionsEvicted, "alpha's local vector push state must be evicted without deleting foreign chunks")
			assert.Zero(t, chtest.Count(t, conn, "vector_push_state",
				"source_archive_id = ? AND session_id = ?", s.archiveID, fixtureAlphaID))
			assert.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID),
				"eviction must preserve vector chunks once another archive holds effective ownership")
		})
	}
}

func TestVectorPushSequentialHandoffAndMidExportOwnershipTransfer(t *testing.T) {
	t.Parallel()

	t.Run("sequential ownership transfer after exclusion with vectors disabled replaces other archive vectors", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		sourceA := newFixtureVectorSource()
		syncA := newTestSync(t, localA, target, storage.PusherOptions{VectorSource: sourceA})

		// 1. Archive A publishes alpha with A's vectors.
		_, err := syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))

		// 2. Archive A excludes alpha with vectors disabled.
		syncANoVec := newTestSync(t, localA, target, storage.PusherOptions{
			Projects: []string{"beta"},
		})
		_, err = syncANoVec.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "vector_push_state",
			"source_archive_id = ? AND session_id = ?", syncA.archiveID, fixtureAlphaID),
			"excluding a session with vectors disabled must drop this archive's vector_push_state")

		// 3. Archive B publishes different content and vectors for alpha, then deletes alpha
		// (simulating B's vector text surviving in ClickHouse if B's deletion left docs behind).
		localB := seedFixtureArchive(t)
		_, err = localB.RawWriter().ExecContext(ctx,
			`UPDATE archive_metadata SET value = ? WHERE key = ?`,
			"archive-b-sequential", db.ArchiveMetadataArchiveIDKey)
		require.NoError(t, err)
		sourceB := newFixtureVectorSource()
		sourceB.hashes[fixtureAlphaID] = "hash-b"
		sourceB.docs[fixtureAlphaID] = []storage.VectorPushDoc{{
			DocKey:      fixtureDocKey(fixtureAlphaID, "b-doc-0"),
			SessionID:   fixtureAlphaID,
			SourceUUID:  "b-doc-0",
			Ordinal:     0,
			OrdinalEnd:  0,
			Content:     "archive B exclusive vector text",
			ContentHash: "bh0",
			Chunks:      []storage.VectorPushChunk{{ChunkIndex: 0, Embedding: vecBeta0}},
		}}
		syncB, err := New(ctx, target, localB, "machine-b", storage.PusherOptions{
			Projects:     []string{"alpha"},
			VectorSource: sourceB,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = syncB.Close() })
		require.NotEqual(t, syncA.archiveID, syncB.archiveID)
		_, err = syncB.Push(ctx, false, nil)
		require.NoError(t, err)
		syncBExclude, err := New(ctx, target, localB, "machine-b", storage.PusherOptions{
			Projects: []string{"beta"},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = syncBExclude.Close() })
		_, err = syncBExclude.Push(ctx, false, nil)
		require.NoError(t, err)
		// Re-inject a leftover B vector document to ensure A actively replaces it.
		_, err = conn.ExecContext(ctx,
			"INSERT INTO vector_documents (doc_key, session_id, source_uuid, ordinal, ordinal_end, subordinate, offsets, content, content_hash, push_version) VALUES (?, ?, 'b-doc-0', 0, 0, 0, '[]', 'archive B exclusive vector text', 'bh0', 1)",
			fixtureDocKey(fixtureAlphaID, "b-doc-0"), fixtureAlphaID)
		require.NoError(t, err)

		// 4. Archive A restores its scope with vectors enabled; A must upload its
		// vectors and purge B's leftover vector document rather than skipping via stale hash.
		_, err = syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "vector_documents",
			"session_id = ? AND content = ?", fixtureAlphaID, "archive B exclusive vector text"),
			"restoring scope after sequential ownership handoff must replace foreign vector documents")
		assert.Equal(t, 2, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID))
		assert.Equal(t, 3, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))
	})

	t.Run("ownership transfer during SessionDocs prevents overwriting or deleting winner vectors", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		sourceA := newFixtureVectorSource()
		syncA := newTestSync(t, localA, target, storage.PusherOptions{VectorSource: sourceA})

		// Initial push by A.
		_, err := syncA.Push(ctx, false, nil)
		require.NoError(t, err)

		// Prepare Archive B with different vectors for fixtureAlphaID.
		localB := seedFixtureArchive(t)
		_, err = localB.RawWriter().ExecContext(ctx,
			`UPDATE archive_metadata SET value = ? WHERE key = ?`,
			"archive-b-winner", db.ArchiveMetadataArchiveIDKey)
		require.NoError(t, err)
		sourceB := newFixtureVectorSource()
		sourceB.hashes[fixtureAlphaID] = "hash-b-winner"
		sourceB.docs[fixtureAlphaID] = []storage.VectorPushDoc{{
			DocKey:      fixtureDocKey(fixtureAlphaID, "winner-doc-0"),
			SessionID:   fixtureAlphaID,
			SourceUUID:  "winner-doc-0",
			Ordinal:     0,
			OrdinalEnd:  0,
			Content:     "winner B vector text",
			ContentHash: "wb0",
			Chunks:      []storage.VectorPushChunk{{ChunkIndex: 0, Embedding: vecBeta0}},
		}}
		syncB, err := New(ctx, target, localB, "machine-b", storage.PusherOptions{
			Projects:     []string{"alpha"},
			VectorSource: sourceB,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = syncB.Close() })
		require.NotEqual(t, syncA.archiveID, syncB.archiveID)

		// Trigger A's vector push, and transfer ownership of fixtureAlphaID to B
		// via an incremental deletion push (leaving A's full_push_run marker
		// unchanged so flushVectorBatch's ownership recheck is actually exercised)
		// inside A's SessionDocs callback before A flushes.
		sourceA.hashes[fixtureAlphaID] = "alpha-v2-stale"
		transferred := false
		var resB storage.PushResult
		runKey := syncA.archiveKey(fullPushRunKeyBase)
		runBeforeVal, runBeforeVer, runBeforeFound, err := readMetadataKey(ctx, conn, runKey)
		require.NoError(t, err)
		syncAInc := newTestSync(t, localA, target, storage.PusherOptions{})
		sourceA.onSessionDocs = func(sessionID string) error {
			if sessionID != fixtureAlphaID || transferred {
				return nil
			}
			transferred = true
			if err := localA.SoftDeleteSession(ctx, fixtureAlphaID); err != nil {
				return err
			}
			if _, err := localA.DeleteSessionIfTrashed(ctx, fixtureAlphaID); err != nil {
				return err
			}
			if _, delErr := syncAInc.Push(ctx, false, nil); delErr != nil {
				return delErr
			}
			var pushErr error
			resB, pushErr = syncB.Push(ctx, false, nil)
			return pushErr
		}
		_, err = syncA.PushWithOptions(ctx, storage.PushOptions{FullVectors: true}, nil)
		require.NoError(t, err)
		require.True(t, transferred)
		runAfterVal, runAfterVer, runAfterFound, err := readMetadataKey(ctx, conn, runKey)
		require.NoError(t, err)
		assert.Equal(t, runBeforeFound, runAfterFound, "incremental ownership transfer must leave A's full_push_run unchanged")
		assert.Equal(t, runBeforeVal, runAfterVal)
		assert.Equal(t, runBeforeVer, runAfterVer)
		require.GreaterOrEqual(t, resB.SessionsPushed, 1, "winner B must claim and push fixtureAlphaID")
		require.GreaterOrEqual(t, resB.Vectors.SessionsPushed, 1, "winner B must publish its vectors")
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = ?", fixtureAlphaID, syncB.archiveID),
			"winner B must own fixtureAlphaID in sessions")

		// Winner B's vector document and chunk must remain intact, untouched by A.
		assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents",
			"session_id = ? AND content = ?", fixtureAlphaID, "winner B vector text"),
			"stale vector flush after mid-SessionDocs ownership transfer must not overwrite or delete winner's documents")
		assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID),
			"winner B's chunk must survive A's stale vector flush")
		assert.Zero(t, chtest.Count(t, conn, "vector_push_state",
			"source_archive_id = ? AND session_id = ?", syncA.archiveID, fixtureAlphaID),
			"former owner must not record vector_push_state after losing ownership during export")
	})
}

func TestVectorPushGenerationScopedDeletionAndForeignStateCleanup(t *testing.T) {
	t.Parallel()

	t.Run("deletion removes unshared generation chunks and docs despite foreign state on another generation", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		srcA := newFixtureVectorSource()
		syncA := newTestSync(t, localA, target, storage.PusherOptions{VectorSource: srcA})
		_, err := syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Greater(t, chtest.Count(t, conn, "vector_chunks", "session_id = ? AND generation_fingerprint = ?", fixtureAlphaID, vectorFixtureFP), 0)
		require.Greater(t, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID), 0)

		// Another archive holds vector_push_state only for a different generation
		// fingerprint with no surviving chunks.
		require.NoError(t, insertRows(ctx, conn, "vector_push_state", [][]any{
			{"archive-foreign-other-gen", "fp-other-gen", fixtureAlphaID, "other-hash", uint64(1)},
		}))

		// Excluding alpha must still remove archive A's unshared chunks for
		// vectorFixtureFP and the now-unreferenced vector_documents.
		narrowA := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"beta"}, VectorSource: srcA})
		_, err = narrowA.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "vector_chunks", "session_id = ? AND generation_fingerprint = ?", fixtureAlphaID, vectorFixtureFP),
			"unshared generation chunks must be deleted even if another archive has state for another generation")
		assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID),
			"vector_documents with no surviving shared chunks must be deleted")
	})

	t.Run("ownership acquisition with vectors disabled clears stale foreign vector state and handles future-dated vector rows", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		localB := seedFixtureArchive(t)
		_, err := localB.RawWriter().ExecContext(ctx,
			"UPDATE archive_metadata SET value = ? WHERE key = ?",
			"archive-b-acquire-vec-disabled", db.ArchiveMetadataArchiveIDKey)
		require.NoError(t, err)
		conn := chtest.Open(t, target.URL, target.Database)

		// Archive A pushes alpha with vectors, then excludes alpha, leaving a
		// simulated pre-upgrade stale vector_push_state + orphaned future-dated
		// vector document behind.
		srcA := newFixtureVectorSource()
		syncA := newTestSync(t, localA, target, storage.PusherOptions{VectorSource: srcA})
		_, err = syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		_, err = newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"beta"}}).Push(ctx, false, nil)
		require.NoError(t, err)

		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		require.NoError(t, insertRows(ctx, conn, "vector_push_state", [][]any{
			{syncA.archiveID, vectorFixtureFP, fixtureAlphaID, "stale-a-hash", futureVer},
		}))
		require.NoError(t, insertRows(ctx, conn, "vector_documents", [][]any{
			{fixtureDocKey(fixtureAlphaID, "stale-a"), fixtureAlphaID, "stale-a", int32(0), int32(0), false, "[]", "stale future doc", "hs", futureVer},
		}))

		// First push by B (vectors disabled) sees future-dated vector rows at
		// version < futureVer, fails retryably, and persists the version floor.
		syncB := newTestSync(t, localB, target, storage.PusherOptions{Projects: []string{"alpha"}})
		res1, err := syncB.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Greater(t, res1.Errors, 0, "future-dated stale vector rows must fail retryably instead of leaving residue behind")

		// Next push by a brand-new B pusher after clearing the in-memory version
		// floor (simulating a process restart) loads the persisted floor above
		// futureVer and cleans up both A's stale state and stale documents.
		archiveVersionFloors.Delete(syncB.versionFloorMapKey())
		syncB2 := newTestSync(t, localB, target, storage.PusherOptions{Projects: []string{"alpha"}})
		res2, err := syncB2.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res2.Errors)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = ?", fixtureAlphaID, syncB2.archiveID))
		assert.Zero(t, chtest.Count(t, conn, "vector_push_state", "session_id = ?", fixtureAlphaID),
			"stale foreign vector_push_state must be deleted on ownership acquisition")
		assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID),
			"stale future-dated vector_documents must be deleted once version floor advances")
	})
}

func TestVectorPushSupersessionProtectsNewerVectors(t *testing.T) {
	t.Parallel()

	for _, stage := range []string{"beforeVectorFlush", "afterVectorInsert"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			conn := chtest.Open(t, target.URL, target.Database)

			// Initial push seeds v1 vectors.
			srcV1 := newFixtureVectorSource()
			srcV1.hashes[fixtureAlphaID] = "alpha-v1"
			srcV1.docs[fixtureAlphaID] = []storage.VectorPushDoc{
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "v1"), 0, "v1 stale text", "hv1", vecAlpha1),
			}
			base := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcV1})
			_, err := base.Push(ctx, false, nil)
			require.NoError(t, err)

			// Stale run tries to push v2 vectors, while a newer full push
			// concurrently pushes v3 vectors during the hook.
			srcV2 := newFixtureVectorSource()
			srcV2.hashes[fixtureAlphaID] = "alpha-v2-stale"
			srcV2.docs[fixtureAlphaID] = []storage.VectorPushDoc{
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "v2"), 0, "v2 stale text", "hv2", vecAlpha1),
			}
			srcV3 := newFixtureVectorSource()
			srcV3.hashes[fixtureAlphaID] = "alpha-v3-winner"
			srcV3.docs[fixtureAlphaID] = []storage.VectorPushDoc{
				vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "v3"), 0, "v3 winner text", "hv3", vecBeta0),
			}

			triggered := false
			runNewerFull := func(sessionIDs []string) error {
				if triggered {
					return nil
				}
				triggered = true
				newer := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcV3})
				_, err := newer.PushWithOptions(ctx, storage.PushOptions{Full: true, FullVectors: true}, nil)
				return err
			}

			stale := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcV2})
			stale.hooks = &pushHooks{}
			if stage == "beforeVectorFlush" {
				stale.hooks.beforeVectorFlush = runNewerFull
			} else {
				stale.hooks.afterVectorInsert = runNewerFull
			}

			res, err := stale.PushWithOptions(ctx, storage.PushOptions{FullVectors: true}, nil)
			require.NoError(t, err)
			require.True(t, triggered)
			assert.True(t, res.Vectors.Skipped, "superseded vector push must report Skipped")
			assert.Contains(t, res.Vectors.SkippedReason, "superseded")

			// Winner v3 document and hash must remain intact; stale v2 must be gone.
			assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "v3 winner text"))
			assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "v2 stale text"))
			var hash string
			require.NoError(t, conn.QueryRowContext(ctx,
				"SELECT doc_agg_hash FROM vector_push_state FINAL WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id = ?",
				stale.archiveID, vectorFixtureFP, fixtureAlphaID,
			).Scan(&hash))
			assert.Equal(t, "alpha-v3-winner", hash)
		})
	}
}

func TestVectorPushIdenticalConcurrentUploadDoesNotReuseUncommittedRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)

	// Seed v1 vectors for fixtureAlphaID.
	src := newFixtureVectorSource()
	base := newTestSync(t, local, target, storage.PusherOptions{VectorSource: src})
	_, err := base.Push(ctx, false, nil)
	require.NoError(t, err)

	// Add a new document and run two overlapping incremental vector pushes with
	// IDENTICAL input: the newer push runs while the older push is paused at
	// afterVectorInsert. The newer push must not drop/reuse the older push's
	// uncommitted rows, so when the older push retracts its push_version, the
	// newer push's document and chunk survive.
	newDoc := vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "added"), 2, "identical concurrent doc", "h-added", vecBeta0)
	src.docs[fixtureAlphaID] = append(slices.Clone(src.docs[fixtureAlphaID]), newDoc)
	src.hashes[fixtureAlphaID] = "alpha-v2-identical"

	triggered := false
	older := newTestSync(t, local, target, storage.PusherOptions{VectorSource: src})
	older.hooks = &pushHooks{
		afterVectorInsert: func(sessionIDs []string) error {
			if triggered {
				return nil
			}
			triggered = true
			newer := newTestSync(t, local, target, storage.PusherOptions{VectorSource: src})
			_, err := newer.Push(ctx, false, nil)
			return err
		},
	}

	res, err := older.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, triggered)
	assert.True(t, res.Vectors.Skipped)

	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ? AND doc_key = ?", fixtureAlphaID, newDoc.DocKey),
		"retracting older uncommitted upload must not delete newer push's identical document")
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "session_id = ? AND doc_key = ?", fixtureAlphaID, newDoc.DocKey),
		"retracting older uncommitted upload must not delete newer push's identical chunk")

	// Subsequent reconciliation reports unchanged and keeps the document intact.
	resIdle, err := newTestSync(t, local, target, storage.PusherOptions{VectorSource: src}).Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, resIdle.Vectors.SessionsPushed)
	assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ? AND doc_key = ?", fixtureAlphaID, newDoc.DocKey))
}

func TestVectorPushConcurrentEvictionAndUploadRaces(t *testing.T) {
	t.Parallel()

	t.Run("eviction during older export beforeVectorFlush blocks stale restoration", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		srcInitial := newFixtureVectorSource()
		_, err := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcInitial}).Push(ctx, false, nil)
		require.NoError(t, err)
		require.Greater(t, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID), 0)

		// Older export observes v1 state and prepares to push v2, but pauses at
		// beforeVectorFlush while a newer push with empty local vectors evicts
		// fixtureAlphaID.
		srcStale := newFixtureVectorSource()
		srcStale.hashes[fixtureAlphaID] = "alpha-v2-stale"
		srcStale.docs[fixtureAlphaID] = []storage.VectorPushDoc{
			vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "stale"), 0, "stale restored doc", "h-stale", vecAlpha1),
		}
		srcEmpty := newFixtureVectorSource()
		delete(srcEmpty.hashes, fixtureAlphaID)
		delete(srcEmpty.docs, fixtureAlphaID)

		triggered := false
		older := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcStale})
		older.hooks = &pushHooks{
			beforeVectorFlush: func(sessionIDs []string) error {
				if triggered {
					return nil
				}
				triggered = true
				evictor := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcEmpty})
				_, err := evictor.Push(ctx, false, nil)
				return err
			},
		}

		res, err := older.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.True(t, res.Vectors.Skipped)
		assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID),
			"older export must not restore documents after concurrent eviction removed vector_push_state")
		assert.Zero(t, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))
		assert.Zero(t, chtest.Count(t, conn, "vector_push_state", "source_archive_id = ? AND session_id = ?", older.archiveID, fixtureAlphaID))
	})

	t.Run("newer upload after older eviction delta scan survives eviction", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		srcV1 := newFixtureVectorSource()
		_, err := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcV1}).Push(ctx, false, nil)
		require.NoError(t, err)

		// Older push sees fixtureAlphaID missing locally and queues it for
		// eviction, pausing at beforeVectorEvict while a newer upload publishes
		// fresh v2 vectors for fixtureAlphaID.
		srcEmpty := newFixtureVectorSource()
		delete(srcEmpty.hashes, fixtureAlphaID)
		delete(srcEmpty.docs, fixtureAlphaID)

		srcV2 := newFixtureVectorSource()
		srcV2.hashes[fixtureAlphaID] = "alpha-v2-rebuilt"
		srcV2.docs[fixtureAlphaID] = []storage.VectorPushDoc{
			vdoc(fixtureAlphaID, fixtureDocKey(fixtureAlphaID, "rebuilt"), 0, "rebuilt vector doc", "h-rebuilt", vecBeta0),
		}

		triggered := false
		older := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcEmpty})
		older.hooks = &pushHooks{
			beforeVectorEvict: func(sessionIDs []string) error {
				if triggered {
					return nil
				}
				triggered = true
				newer := newTestSync(t, local, target, storage.PusherOptions{VectorSource: srcV2})
				_, err := newer.Push(ctx, false, nil)
				return err
			},
		}

		res, err := older.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.True(t, res.Vectors.Skipped)
		assert.Equal(t, 1, chtest.Count(t, conn, "vector_documents", "session_id = ? AND content = ?", fixtureAlphaID, "rebuilt vector doc"),
			"stale eviction must not delete documents written by a newer upload")
		assert.Equal(t, 1, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID),
			"stale eviction must not delete chunks written by a newer upload")
		var hash string
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT doc_agg_hash FROM vector_push_state FINAL WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id = ?",
			older.archiveID, vectorFixtureFP, fixtureAlphaID,
		).Scan(&hash))
		assert.Equal(t, "alpha-v2-rebuilt", hash)
	})
}

func TestUsageOnlyCleanupDeletesDocumentsDespiteStaleForeignOtherGenState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)

	src := newFixtureVectorSource()
	s := newTestSync(t, local, target, storage.PusherOptions{VectorSource: src})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Greater(t, chtest.Count(t, conn, "vector_documents", "session_id IN (?, ?)", fixtureAlphaID, fixtureBetaID), 0)

	// Seed stale foreign vector_push_state rows for another generation with NO
	// surviving chunks while this archive still owns both sessions.
	require.NoError(t, insertRows(ctx, conn, "vector_push_state", [][]any{
		{"archive-stale-other", "fp-other-gen", fixtureAlphaID, "other-a", uint64(1)},
		{"archive-stale-other", "fp-other-gen", fixtureBetaID, "other-b", uint64(1)},
	}))

	// Switch the local archive to usage-only storage and push.
	local.SetArchiveContent(config.ArchiveContentUsage)
	sUsage := newTestSync(t, local, target, storage.PusherOptions{VectorSource: src})
	_, err = sUsage.Push(ctx, false, nil)
	require.NoError(t, err)

	assert.Zero(t, chtest.Count(t, conn, "vector_chunks", "session_id IN (?, ?)", fixtureAlphaID, fixtureBetaID))
	assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id IN (?, ?)", fixtureAlphaID, fixtureBetaID),
		"usage-only cleanup must delete owned vector_documents with zero surviving chunks despite stale foreign other-generation state")
}
