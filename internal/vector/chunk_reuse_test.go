package vector

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	kitvec "go.kenn.io/kit/vector"
)

func TestRecallBuildDoesNotUseChunkReuse(t *testing.T) {
	ctx := t.Context()
	ix := openSpecT(t, filepath.Join(t.TempDir(), "vectors.db"), RecallIndexSpec(), false)
	var count int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, ix.spec.reuseTable()).Scan(&count))
	assert.Zero(t, count)

	gen := fakeGeneration("recall")
	_, err := ix.Build(ctx, twoDocSource(), fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	_, err = ix.Build(ctx, twoDocSource(), fakeBuildEncoder(), gen, BuildOptions{FullRebuild: true})
	require.NoError(t, err)
}

func TestBuildSettleAfter(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vectors.db")
	open := func() *Index {
		ix := openSpecT(t, path, MessageIndexSpec(), false)
		ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
		return ix
	}
	ix := open()
	src := twoDocSource()
	src.rows = src.rows[:1]
	src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
	gen := fakeGeneration("settle")
	opts := BuildOptions{SettleAfter: time.Hour, Backstop: true}
	build := func(missing, chunks int64, want ...string) {
		t.Helper()
		var inputs []string
		var progress BuildProgress
		opts.Progress = func(p BuildProgress) { progress = p }
		_, err := ix.Build(ctx, src, recordingEncoder(&inputs), gen, opts)
		require.NoError(t, err)
		assert.Equal(t, want, inputs)
		assert.Equal(t, chunks, progress.Total)
		assert.Equal(t, chunks, progress.Done)
		got, err := ix.MissingEmbeddedDocs(ctx, gen.Fingerprint(), nil)
		require.NoError(t, err)
		assert.Equal(t, missing, got)
	}
	backdate := func() {
		t.Helper()
		_, err := ix.db.ExecContext(ctx, "UPDATE vector_messages SET edited_at_ns = ?", time.Now().Add(-2*time.Hour).UnixNano())
		require.NoError(t, err)
	}
	build(0, 3, "abcdefghij", "ijklmnopqr", "qrstuv")
	src.rows[0].unit.Content += "wx"
	build(1, 0)
	backdate()
	src.rows[0].unit.Content += "yz"
	build(1, 0) // The second edit restarts the wait.
	require.NoError(t, ix.Close())
	ix = open()
	src.rows[0].unit.Ordinal++
	src.rows[0].unit.OrdinalEnd++
	build(1, 0) // Moving the document cannot clear its wait.
	backdate()
	src.rows[0].unit.Ordinal++
	src.rows[0].unit.OrdinalEnd++
	build(0, 3, "qrstuvwxyz") // Moving it again cannot restart the wait.
	build(0, 0)
	src.rows[0].unit.Content += "A"
	opts.SettleAfter = 0
	build(0, 4, "yzA")
}

func TestBuildSettleAfterSkipsDeferredPage(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("pages")
	fp := gen.Fingerprint()
	_, err := ix.Build(ctx, &fakeUnitSource{rows: src.rows[:1]}, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)

	// The first page contains just the edit. The new document follows it.
	src.rows[0].unit.Content = "edited"
	_, err = ix.Refresh(ctx, src, true, false, nil)
	require.NoError(t, err)
	_, deferred, err := ix.scanPending(ctx, fp, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	ordinal, err := ix.ordinalForFingerprint(ctx, fp)
	require.NoError(t, err)
	fillStore := &repairQueueCompletingStore{Store: ix.store, db: ix.db, spec: ix.spec}
	store := &reuseCompletingStore{
		repairQueueCompletingStore: fillStore, ix: ix, ordinal: ordinal, deferred: deferred,
	}
	var inputs []string
	_, err = kitvec.Fill[string, string](ctx, store, fp, recordingEncoder(&inputs),
		kitvec.WithFillScanBatch[string](1), kitvec.WithFillSplit[string](ix.split))
	require.NoError(t, err)
	assert.Equal(t, []string{"world"}, inputs)
	pending, err := ix.store.PendingForGeneration(ctx, fp, nil, 2)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "edited", pending[0].Content)
}

func TestBuildChunkReuse(t *testing.T) {
	for _, mode := range []string{"retry", "grows twice", "full rebuild", "mismatched chunks", "legacy active"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			ix := openTestIndex(t)
			ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
			src := twoDocSource()
			src.rows = src.rows[:1]
			src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
			gen := fakeGeneration("reuse")
			other := fakeGeneration("other")
			if mode == "legacy active" {
				_, err := ix.Build(ctx, src, fakeBuildEncoder(), other, BuildOptions{})
				require.NoError(t, err)
			}
			_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
			require.NoError(t, err)
			if mode == "mismatched chunks" {
				_, err = ix.db.ExecContext(ctx, `DELETE FROM message_vectors_chunks WHERE chunk_index = 1`)
				require.NoError(t, err)
			}
			src.rows[0].unit.Content += "wxyz"
			src.rows[0].endedAt = "2025-01-01T00:00:00Z"
			opts := BuildOptions{}
			buildGen := gen
			if mode == "legacy active" {
				opts.Space = legacySpace(gen.Fingerprint())
				buildGen = other
			}
			fail := func(context.Context, []string) ([][]float32, error) { return nil, errors.New("offline") }
			if mode == "full rebuild" {
				opts.SettleAfter = time.Hour
				_, err = ix.Build(ctx, src, fail, buildGen, opts)
				require.NoError(t, err, "ordinary build defers the edit")
				_, err = ix.Build(ctx, src, fail, gen, BuildOptions{FullRebuild: true, SettleAfter: time.Hour})
				require.ErrorContains(t, err, "offline")
			} else if mode != "mismatched chunks" {
				_, err = ix.Build(ctx, src, fail, buildGen, opts)
				require.Error(t, err)
			}
			if mode == "legacy active" {
				var count int
				require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_vectors_reuse`).Scan(&count))
				assert.Positive(t, count)
			}
			if mode == "grows twice" || mode == "mismatched chunks" {
				src.rows[0].unit.Content += "ABCDEFGH"
				src.rows[0].endedAt = "2026-01-01T00:00:00Z"
			}
			var inputs []string
			enc := func(ctx context.Context, texts []string) ([][]float32, error) {
				inputs = append(inputs, texts...)
				return fakeBuildEncoder()(ctx, texts)
			}
			var progress []BuildProgress
			opts.Progress = func(p BuildProgress) { progress = append(progress, p) }
			result, err := ix.Build(ctx, src, enc, buildGen, opts)
			require.NoError(t, err)
			require.NotEmpty(t, progress)
			assert.EqualValues(t, result.Fill.Chunks, progress[len(progress)-1].Done)
			assert.EqualValues(t, result.Fill.Chunks, progress[len(progress)-1].Total)
			chunks := kitvec.Split(src.rows[0].unit.Content, ix.split)
			var expected []string
			for i, chunk := range chunks {
				if i >= 2 || mode == "full rebuild" || (mode == "mismatched chunks" && i == 1) {
					expected = append(expected, chunk.Text)
				}
			}
			assert.Equal(t, expected, inputs)
			if mode == "legacy active" {
				assert.Equal(t, gen.Fingerprint(), result.Fingerprint)
			}
			var count int
			require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_vectors_reuse`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestBuildReusesChunksAfterSkippedGrowth(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
	src := twoDocSource()
	src.rows = src.rows[:1]
	src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
	gen := fakeGeneration("skipped-growth")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.Content += "wxyz"
	src.rows[0].endedAt = "2025-01-01T00:00:00Z"
	reject := func(context.Context, []string) ([][]float32, error) {
		return nil, &embedclient.APIError{StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonInputTooLong}
	}
	result, err := ix.Build(ctx, src, reject, gen, BuildOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Fill.Skipped)
	_, err = ix.Build(ctx, src, reject, gen, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.Content += "ABCDEFGH"
	src.rows[0].endedAt = "2026-01-01T00:00:00Z"
	var inputs []string
	enc := func(ctx context.Context, texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		return fakeBuildEncoder()(ctx, texts)
	}
	_, err = ix.Build(ctx, src, enc, gen, BuildOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"qrstuvwxyz", "yzABCDEFGH"}, inputs)
	var count int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_vectors_reuse`).Scan(&count))
	assert.Zero(t, count)
}

func TestBuildClearsReuseAfterEmptyReplacement(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
	src := twoDocSource()
	src.rows = src.rows[:1]
	src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
	gen := fakeGeneration("empty-replacement")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.Content += "wxyz"
	src.rows[0].endedAt = "2025-01-01T00:00:00Z"
	_, err = ix.Build(ctx, src, func(context.Context, []string) ([][]float32, error) {
		return nil, &embedclient.APIError{StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonInputTooLong}
	}, gen, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.Content = "\u200b \n"
	src.rows[0].endedAt = "2026-01-01T00:00:00Z"
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	var count int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_vectors_reuse`).Scan(&count))
	assert.Zero(t, count)
}

func TestBuildReusesChunksEmbeddedBeforeUpgrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vectors.db")
	ix, err := Open(ctx, path, false, 10)
	require.NoError(t, err)
	src := twoDocSource()
	src.rows = src.rows[:1]
	src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
	gen := fakeGeneration("old-index")
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	_, err = ix.db.ExecContext(ctx, `ALTER TABLE vector_messages DROP COLUMN edited_at_ns`)
	require.NoError(t, err)
	_, err = ix.db.ExecContext(ctx, `DROP TABLE message_vectors_reuse`)
	require.NoError(t, err)
	require.NoError(t, ix.Close())
	ix, err = Open(ctx, path, false, 10)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	old := kitvec.Split(src.rows[0].unit.Content, ix.split)
	src.rows[0].unit.Content += "wxyzABCDEFGH"
	src.rows[0].endedAt = "2025-01-01T00:00:00Z"
	var inputs []string
	enc := func(ctx context.Context, texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		return fakeBuildEncoder()(ctx, texts)
	}
	_, err = ix.Build(ctx, src, enc, gen, BuildOptions{})
	require.NoError(t, err)
	chunks := kitvec.Split(src.rows[0].unit.Content, ix.split)
	var expected []string
	for _, c := range chunks[len(old)-1:] {
		expected = append(expected, c.Text)
	}
	assert.Equal(t, expected, inputs)
}

func TestBuildReuseMixedDocuments(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
	src := &fakeUnitSource{}
	for i, doc := range []struct{ id, content string }{
		{"grow", "abcdefghijklmnopqrstuv"},
		{"shrink", "ABCDEFGHIJKLMNOPQRSTUV"},
		{"edit", "0123456789abcdefghijkl"},
		{"unchanged", "!@#$%^&*()_+-=[]{}|;:,"},
	} {
		src.rows = append(src.rows, fakeUnit{unit: userDoc("session", doc.id, i, doc.content), endedAt: "2024-01-01T00:00:00Z"})
	}
	gen := fakeGeneration("mixed")
	var inputs []string
	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			hash := sha256.Sum256([]byte(text))
			vectors[i] = []float32{float32(binary.LittleEndian.Uint32(hash[0:4]) & 0xffffff), float32(binary.LittleEndian.Uint32(hash[4:8]) & 0xffffff), float32(binary.LittleEndian.Uint32(hash[8:12]) & 0xffffff)}
		}
		return vectors, nil
	}
	_, err := ix.Build(ctx, src, enc, gen, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.Content += "wxyzABCDEFGH"
	src.rows[1].unit.Content = "ABCDEFGHIJKLM"
	src.rows[2].unit.Content = "0123456789Xbcdefghijkl"
	for i := range src.rows {
		src.rows[i].endedAt = "2025-01-01T00:00:00Z"
	}
	inputs = nil
	_, err = ix.Build(ctx, src, enc, gen, BuildOptions{BatchSize: 3})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"qrstuvwxyz", "yzABCDEFGH", "IJKLM", "89Xbcdefgh"}, inputs)
	fresh := openTestIndex(t)
	fresh.split = ix.split
	_, err = fresh.Build(ctx, src, enc, gen, BuildOptions{BatchSize: 3})
	require.NoError(t, err)
	read := func(index *Index) map[string][]byte {
		rows, err := index.db.QueryContext(ctx, `SELECT c.doc_key, c.chunk_index, v.embedding FROM message_vectors_chunks c JOIN message_vectors_v1 v ON v.rowid = c.vec_rowid`)
		require.NoError(t, err)
		defer rows.Close()
		result := make(map[string][]byte)
		for rows.Next() {
			var key string
			var n int
			var blob []byte
			require.NoError(t, rows.Scan(&key, &n, &blob))
			result[fmt.Sprintf("%s/%d", key, n)] = blob
		}
		require.NoError(t, rows.Err())
		return result
	}
	assert.Equal(t, read(fresh), read(ix))
}

func TestDeleteMirrorDocumentRemovesOnlyItsReuse(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	a := unitDocKey(userDoc("s", "a", 0, "first"), map[string]int{})
	b := unitDocKey(userDoc("s", "b", 1, "second"), map[string]int{})
	_, err := ix.EnsureGeneration(ctx, fakeGeneration("delete-a"), "building")
	require.NoError(t, err)
	_, err = ix.EnsureGeneration(ctx, fakeGeneration("delete-b"), "building")
	require.NoError(t, err)
	_, err = ix.db.ExecContext(ctx, `INSERT INTO message_vectors_chunk_text VALUES (1, ?, 0, ?, ?), (2, ?, 0, ?, ?), (1, ?, 0, ?, ?)`, a, contentHash("first"), contentHash("first"), a, contentHash("first"), contentHash("first"), b, contentHash("second"), contentHash("second"))
	require.NoError(t, err)
	_, err = ix.db.ExecContext(ctx, `INSERT INTO message_vectors_reuse VALUES (1, ?, ?, x'0000803f0000000000000000'), (2, ?, ?, x'0000803f0000000000000000'), (1, ?, ?, x'0000803f0000000000000000')`, a, contentHash("first"), a, contentHash("first"), b, contentHash("second"))
	require.NoError(t, err)
	_, err = ix.deleteMirrorDocument(ctx, a, nil)
	require.NoError(t, err)
	var key string
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT doc_key FROM message_vectors_reuse`).Scan(&key))
	assert.Equal(t, b, key)
	plan := explainVectorPlan(t, ix, `DELETE FROM message_vectors_reuse WHERE doc_key = ?`, a)
	assert.Contains(t, strings.Join(plan, " "), "message_vectors_reuse_doc (doc_key=?)")
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT doc_key FROM message_vectors_chunk_text`).Scan(&key))
	assert.Equal(t, b, key)
	plan = explainVectorPlan(t, ix, `DELETE FROM message_vectors_chunk_text WHERE doc_key = ?`, a)
	assert.Contains(t, strings.Join(plan, " "), "message_vectors_chunk_text_doc (doc_key=?)")
}

func TestSplitPersistedChunkBoundaries(t *testing.T) {
	// These boundaries match kit v0.2.0, used when message embedding shipped.
	// Version the generation recipe before changing Split's boundaries, so old
	// vectors are not reused by position.
	chunks := kitvec.Split("abc😀efghijklmnop", kitvec.SplitOptions{MaxRunes: 6, Overlap: 2})
	assert.Equal(t, []kitvec.Chunk{{Index: 0, Text: "abc😀ef"}, {Index: 1, Text: "efghij"}, {Index: 2, Text: "ijklmn"}, {Index: 3, Text: "mnop"}}, chunks)
}

func TestReuseEncoder(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	_, err := ix.EnsureGeneration(ctx, fakeGeneration("test"), "building")
	require.NoError(t, err)
	_, err = ix.db.ExecContext(ctx, `INSERT INTO message_vectors_reuse VALUES (1, 'a', ?, zeroblob(12)), (1, 'b', ?, x'0000803f0000000000000000'), (1, 'a', ?, zeroblob(12))`, contentHash("hit"), contentHash("hit"), contentHash("miss"))
	require.NoError(t, err)
	gen := reuseGeneration{ordinal: 1, dimension: 3}
	t.Run("invalid copies and misses", func(t *testing.T) {
		enc := ix.reuseEncoder(func(_ context.Context, texts []string) ([][]float32, error) {
			assert.Equal(t, []string{"miss"}, texts)
			return [][]float32{{0, 1, 0}}, nil
		}, gen)
		got, err := enc(ctx, []string{"hit", "miss", "hit", "miss"})
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{1, 0, 0}, {0, 1, 0}, {1, 0, 0}, {0, 1, 0}}, got)
	})
	t.Run("stale revision", func(t *testing.T) {
		content := "old text"
		key := unitDocKey(userDoc("session", "stale", 0, content), map[string]int{})
		src := &fakeUnitSource{rows: []fakeUnit{{unit: userDoc("session", "stale", 0, content), endedAt: "2024-01-01T00:00:00Z"}}}
		_, err := ix.Refresh(ctx, src, true, true, nil)
		require.NoError(t, err)
		err = ix.store.SaveVectors(ctx, fakeGeneration("test").Fingerprint(), key, contentHash(content), []kitvec.ChunkVector{{ChunkIndex: 0, Vector: kitvec.Vector{1, 0, 0}}})
		require.NoError(t, err)
		_, err = ix.db.ExecContext(ctx, `INSERT INTO message_vectors_chunk_text VALUES (1, ?, 0, ?, ?)`, key, contentHash("shared text"), contentHash("shared text"))
		require.NoError(t, err)
		enc := ix.reuseEncoder(func(_ context.Context, texts []string) ([][]float32, error) {
			assert.Equal(t, []string{"shared text"}, texts)
			return [][]float32{{0, 1, 0}}, nil
		}, gen)
		got, err := enc(ctx, []string{"shared text"})
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{0, 1, 0}}, got)
	})
	t.Run("all hits and wrong count", func(t *testing.T) {
		enc := ix.reuseEncoder(func(_ context.Context, texts []string) ([][]float32, error) {
			assert.Equal(t, []string{"miss"}, texts)
			return nil, nil
		}, gen)
		got, err := enc(ctx, []string{"hit", "hit"})
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{1, 0, 0}, {1, 0, 0}}, got)
		_, err = enc(ctx, []string{"hit", "miss"})
		require.ErrorContains(t, err, "encoder returned 0 vectors for 1 inputs")
	})
}

func BenchmarkReuseEncoderLookup(b *testing.B) {
	for _, count := range []int{1, 20000} {
		b.Run(fmt.Sprintf("rows-%d", count), func(b *testing.B) {
			ctx := b.Context()
			ix, err := Open(ctx, filepath.Join(b.TempDir(), "vectors.db"), false, 10)
			require.NoError(b, err)
			b.Cleanup(func() { assert.NoError(b, ix.Close()) })
			_, err = ix.EnsureGeneration(ctx, fakeGeneration("benchmark"), "building")
			require.NoError(b, err)
			_, err = ix.db.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < ?)
INSERT INTO message_vectors_reuse SELECT 1, printf('doc-%d', x), printf('hash-%d', x), x'0000803f0000000000000000' FROM n`, count)
			require.NoError(b, err)
			_, err = ix.db.ExecContext(ctx, `INSERT INTO message_vectors_reuse VALUES (1, 'wanted', ?, x'0000803f0000000000000000')`, contentHash("hit"))
			require.NoError(b, err)
			enc := ix.reuseEncoder(fakeBuildEncoder(), reuseGeneration{ordinal: 1, dimension: 3})
			b.ResetTimer()
			for b.Loop() {
				_, err := enc(ctx, []string{"hit", "miss"})
				require.NoError(b, err)
			}
		})
	}
}

func TestBuildReusesIndexedChunksAcrossDocuments(t *testing.T) {
	for _, backfill := range []bool{false, true} {
		t.Run(fmt.Sprintf("backfill=%t", backfill), func(t *testing.T) {
			ctx := t.Context()
			ix := openTestIndex(t)
			ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
			src := twoDocSource()
			src.rows = src.rows[:1]
			src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
			gen := fakeGeneration("cross-document")
			_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
			require.NoError(t, err)
			if backfill {
				_, err = ix.db.ExecContext(ctx, `DELETE FROM message_vectors_chunk_text`)
				require.NoError(t, err)
				require.NoError(t, ix.metaDelete(ctx, chunkTextMarker+"1"))
			}
			src.rows = append(src.rows, fakeUnit{unit: userDoc("other", "new", 0, "abcdefghijZZZZZZZZZZ"), endedAt: "2025-01-01T00:00:00Z"})
			var inputs []string
			enc := func(ctx context.Context, texts []string) ([][]float32, error) {
				inputs = append(inputs, texts...)
				return fakeBuildEncoder()(ctx, texts)
			}
			_, err = ix.Build(ctx, src, enc, gen, BuildOptions{BatchSize: 1})
			require.NoError(t, err)
			assert.NotContains(t, inputs, "abcdefghij")
			assert.Contains(t, inputs, "ijZZZZZZZZ")
		})
	}
}

func TestChunkTextBackfillResumesAndStopsScanning(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	src := &fakeUnitSource{}
	for i := range 101 {
		src.rows = append(src.rows, fakeUnit{unit: userDoc("session", fmt.Sprintf("doc-%03d", i), i, fmt.Sprintf("message %03d", i)), endedAt: "2024-01-01T00:00:00Z"})
	}
	gen := fakeGeneration("backfill")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	_, err = ix.db.ExecContext(ctx, `DELETE FROM message_vectors_chunk_text`)
	require.NoError(t, err)
	require.NoError(t, ix.metaDelete(ctx, chunkTextMarker+"1"))
	_, err = ix.db.ExecContext(ctx, `CREATE TRIGGER fail_backfill BEFORE INSERT ON message_vectors_chunk_text WHEN NEW.doc_key LIKE '%doc-100' BEGIN SELECT RAISE(ABORT, 'test failure'); END`)
	require.NoError(t, err)
	require.Error(t, ix.backfillChunkText(ctx, 1))
	_, marked, err := ix.metaGet(ctx, chunkTextMarker+"1")
	require.NoError(t, err)
	assert.False(t, marked)
	var count int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_chunk_text`).Scan(&count))
	assert.Equal(t, 100, count)
	_, err = ix.db.ExecContext(ctx, `DROP TRIGGER fail_backfill`)
	require.NoError(t, err)
	require.NoError(t, ix.backfillChunkText(ctx, 1))
	_, marked, err = ix.metaGet(ctx, chunkTextMarker+"1")
	require.NoError(t, err)
	assert.True(t, marked)
	_, err = ix.db.ExecContext(ctx, `DELETE FROM message_vectors_chunk_text`)
	require.NoError(t, err)
	require.NoError(t, ix.backfillChunkText(ctx, 1))
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_chunk_text`).Scan(&count))
	assert.Zero(t, count)
}

func TestBuildKeepsOtherProfileReuse(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
	src := twoDocSource()
	src.rows = src.rows[:1]
	src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
	a, b := fakeGeneration("profile-a"), fakeGeneration("profile-b")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), a, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.Content += "wxyz"
	src.rows[0].endedAt = "2025-01-01T00:00:00Z"
	fail := func(context.Context, []string) ([][]float32, error) { return nil, errors.New("offline") }
	_, err = ix.Build(ctx, src, fail, a, BuildOptions{})
	require.Error(t, err)
	var before int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse WHERE ordinal = 1`).Scan(&before))
	require.Positive(t, before)
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), b, BuildOptions{})
	require.NoError(t, err)
	_, marked, err := ix.metaGet(ctx, chunkTextMarker+"2")
	require.NoError(t, err)
	require.True(t, marked)
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), b, BuildOptions{FullRebuild: true})
	require.NoError(t, err)
	var after int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse WHERE ordinal = 1`).Scan(&after))
	assert.Equal(t, before, after)
	_, marked, err = ix.metaGet(ctx, chunkTextMarker+"1")
	require.NoError(t, err)
	assert.True(t, marked)
	_, marked, err = ix.metaGet(ctx, chunkTextMarker+"2")
	require.NoError(t, err)
	assert.False(t, marked)
}

func TestChunkTextPointerWriteFailureRetries(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	src := twoDocSource()
	src.rows = src.rows[:1]
	gen := fakeGeneration("pointer-failure")
	_, err := ix.db.ExecContext(ctx, `CREATE TRIGGER fail_pointer BEFORE INSERT ON message_vectors_chunk_text BEGIN SELECT RAISE(ABORT, 'test failure'); END`)
	require.NoError(t, err)
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.Error(t, err)
	pending, err := ix.countPending(ctx, gen.Fingerprint())
	require.NoError(t, err)
	assert.Positive(t, pending)
	_, err = ix.db.ExecContext(ctx, `DROP TRIGGER fail_pointer`)
	require.NoError(t, err)
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	pending, err = ix.countPending(ctx, gen.Fingerprint())
	require.NoError(t, err)
	assert.Zero(t, pending)
}

func TestChunkTextLookupUsesHashIndex(t *testing.T) {
	ix := openTestIndex(t)
	_, err := ix.EnsureGeneration(t.Context(), fakeGeneration("plan"), "building")
	require.NoError(t, err)
	plan := explainVectorPlan(t, ix, ix.chunkTextLookupQuery(1), 1, "hash")
	assert.Contains(t, fmt.Sprint(plan), "message_vectors_chunk_text_hash (ordinal=? AND text_hash=?)")
}

func TestChunkTextStaleSaveReturnsErrStale(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	src := twoDocSource()
	src.rows = src.rows[:1]
	src.rows[0].unit.Content = "old text"
	gen := fakeGeneration("stale-save")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	key := unitDocKey(src.rows[0].unit, map[string]int{})
	oldRevision := contentHash(src.rows[0].unit.Content)
	_, err = ix.db.ExecContext(ctx, `UPDATE vector_messages SET content = ?, content_hash = ? WHERE doc_key = ?`, "new text", contentHash("new text"), key)
	require.NoError(t, err)
	store := &reuseCompletingStore{repairQueueCompletingStore: &repairQueueCompletingStore{Store: ix.store, db: ix.db, spec: ix.spec}, ix: ix, ordinal: 1}
	err = store.SaveVectors(ctx, gen.Fingerprint(), key, oldRevision, []kitvec.ChunkVector{{ChunkIndex: 0, Vector: kitvec.Vector{1, 0, 0}}})
	require.ErrorIs(t, err, kitvec.ErrStale)
	var revision string
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT revision FROM message_vectors_chunk_text WHERE ordinal = 1 AND doc_key = ?`, key).Scan(&revision))
	assert.Equal(t, oldRevision, revision)
	var textHash string
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT text_hash FROM message_vectors_chunk_text WHERE ordinal = 1 AND doc_key = ? AND chunk_index = 0`, key).Scan(&textHash))
	assert.Equal(t, contentHash("old text"), textHash)
}

func TestChunkTextBackfillPageQueryPlan(t *testing.T) {
	ix := openTestIndex(t)
	plan := explainVectorPlan(t, ix, ix.backfillChunkTextPageQuery(), "", 1, 1, 1)
	joined := strings.Join(plan, "\n")
	assert.Contains(t, joined, "SEARCH d USING INDEX sqlite_autoindex_vector_messages_1 (doc_key>?)")
	assert.Contains(t, joined, "SEARCH s EXISTS USING INDEX sqlite_autoindex_message_vectors_stamps_1 (ordinal=? AND doc_key=?)")
	assert.Contains(t, joined, "SEARCH c EXISTS USING COVERING INDEX message_vectors_chunks_by_doc (doc_key=? AND ordinal=?)")
	assert.Contains(t, joined, "SEARCH t USING COVERING INDEX message_vectors_chunk_text_doc (doc_key=? AND ordinal=?)")
	assert.NotContains(t, joined, "TEMP B-TREE")
}

func TestBuildRetryClearsPreviouslySavedReuse(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	src := &fakeUnitSource{rows: []fakeUnit{
		{unit: userDoc("s", "a", 0, "old first"), endedAt: "2024-01-01T00:00:00Z"},
		{unit: userDoc("s", "b", 1, "old second"), endedAt: "2024-01-01T00:00:00Z"},
	}}
	gen := fakeGeneration("retry-cleanup")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{BatchSize: 1})
	require.NoError(t, err)
	src.rows[0].unit.Content = "new first"
	src.rows[1].unit.Content = "new second"
	for i := range src.rows {
		src.rows[i].endedAt = "2025-01-01T00:00:00Z"
	}
	fail := func(ctx context.Context, texts []string) ([][]float32, error) {
		if slices.Contains(texts, "new second") {
			return nil, errors.New("offline")
		}
		return fakeBuildEncoder()(ctx, texts)
	}
	_, err = ix.Build(ctx, src, fail, gen, BuildOptions{BatchSize: 1})
	require.Error(t, err)
	key := unitDocKey(src.rows[0].unit, map[string]int{})
	var count int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse WHERE ordinal = 1 AND doc_key = ?`, key).Scan(&count))
	require.Positive(t, count)
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{BatchSize: 1})
	require.NoError(t, err)
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse WHERE ordinal = 1 AND doc_key = ?`, key).Scan(&count))
	assert.Zero(t, count)
}

func TestBuildReusesRekeyedDocument(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			ctx := t.Context()
			ix := openTestIndex(t)
			ix.split = kitvec.SplitOptions{MaxRunes: 10, Overlap: 2}
			src := twoDocSource()
			src.rows = src.rows[:1]
			src.rows[0].unit.Content = "abcdefghijklmnopqrstuv"
			gen := fakeGeneration("rekey")
			_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{BatchSize: 1})
			require.NoError(t, err)
			src.rows[0].unit.SourceUUID = "replacement"
			src.rows[0].endedAt = "2025-01-01T00:00:00Z"
			if retry {
				src.rows[0].unit.Content = "abcdefghijZZZZZZZZZZ"
			}
			var inputs []string
			enc := func(ctx context.Context, texts []string) ([][]float32, error) {
				inputs = append(inputs, texts...)
				if retry && strings.Contains(texts[0], "Z") {
					return nil, errors.New("offline")
				}
				return fakeBuildEncoder()(ctx, texts)
			}
			_, err = ix.Build(ctx, src, enc, gen, BuildOptions{BatchSize: 1})
			if !retry {
				require.NoError(t, err)
				assert.Empty(t, inputs)
				return
			}
			require.Error(t, err)
			assert.Equal(t, []string{"ijZZZZZZZZ"}, inputs)
			inputs = nil
			_, err = ix.Build(ctx, src, func(ctx context.Context, texts []string) ([][]float32, error) {
				inputs = append(inputs, texts...)
				return fakeBuildEncoder()(ctx, texts)
			}, gen, BuildOptions{BatchSize: 1})
			require.NoError(t, err)
			assert.Equal(t, []string{"ijZZZZZZZZ", "ZZZZ"}, inputs)
			var count int
			require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse WHERE ordinal = 1`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestChunkTextBackfillRejectsUnknownVersion(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	require.NoError(t, ix.metaSet(ctx, chunkTextMarker+"1", "future"))
	err := ix.backfillChunkText(ctx, 1)
	require.ErrorContains(t, err, "future")
	value, ok, err := ix.metaGet(ctx, chunkTextMarker+"1")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "future", value)
}

func TestClearRemovesRekeyedDonorsAfterFailedBuild(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	src := twoDocSource()
	src.rows = src.rows[:1]
	gen := fakeGeneration("clear-rekey")
	_, err := ix.Build(ctx, src, fakeBuildEncoder(), gen, BuildOptions{})
	require.NoError(t, err)
	src.rows[0].unit.SourceUUID = "replacement"
	src.rows[0].unit.Content = "different text"
	src.rows[0].endedAt = "2025-01-01T00:00:00Z"
	_, err = ix.Build(ctx, src, func(context.Context, []string) ([][]float32, error) { return nil, errors.New("offline") }, gen, BuildOptions{})
	require.Error(t, err)
	var count int
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse`).Scan(&count))
	require.Positive(t, count)
	require.NoError(t, ix.Clear(ctx))
	require.NoError(t, ix.db.QueryRowContext(ctx, `SELECT count(*) FROM message_vectors_reuse`).Scan(&count))
	assert.Zero(t, count)
}
