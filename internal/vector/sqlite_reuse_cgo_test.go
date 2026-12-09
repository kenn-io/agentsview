//go:build !windows && cgo

package vector

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/vector/sqlitevec"
)

type searchQueryRecorder struct {
	driver      driver.Driver
	dsn         string
	scans       int
	windows     int
	afterWindow func()
}

func (r *searchQueryRecorder) Driver() driver.Driver { return r.driver }

func (r *searchQueryRecorder) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := r.driver.Open(r.dsn)
	if err != nil {
		return nil, err
	}
	return &recordedSearchConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), recorder: r}, nil
}

type recordedSearchConn struct {
	*sqlite3.SQLiteConn
	recorder *searchQueryRecorder
}

func (c *recordedSearchConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "MATCH vec_f32") {
		c.recorder.scans++
		if strings.Contains(query, "row_number() OVER") {
			c.recorder.windows++
		}
	}
	rows, err := c.SQLiteConn.QueryContext(ctx, query, args)
	if err == nil && strings.Contains(query, "row_number() OVER") && c.recorder.afterWindow != nil {
		return &windowCallbackRows{Rows: rows, callback: c.recorder.afterWindow}, nil
	}
	return rows, err
}

type windowCallbackRows struct {
	driver.Rows
	callback func()
}

func (r *windowCallbackRows) Close() error {
	err := r.Rows.Close()
	r.callback()
	return err
}

func TestPreparedSearchWindowParity(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vectors.db")
	writer, err := Open(ctx, path, false, 4000)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	src := threeDocSearchSource()
	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, text := range texts {
			switch {
			case strings.Contains(text, "alpha"):
				out[i] = []float32{1, 0.1, 0}
			case strings.Contains(text, "beta"):
				out[i] = []float32{1, 0.5, 0}
			case strings.Contains(text, "gamma"):
				out[i] = []float32{1, 1, 0}
			default:
				out[i] = []float32{1, 0, 0}
			}
		}
		return out, nil
	}
	gen := fakeGeneration("fake-model")
	_, err = writer.Build(ctx, src, enc, gen, BuildOptions{})
	require.NoError(t, err)
	reader, err := Open(ctx, path, true, 4000)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	originalDB, originalStore := reader.db, reader.store
	recorder := &searchQueryRecorder{driver: originalDB.Driver(), dsn: vectorDSN(path, true)}
	recordedDB := sql.OpenDB(recorder)
	recordedDB.SetMaxOpenConns(1)
	reader.store, err = sqlitevec.New[string, string](ctx, recordedDB, reader.spec.schema())
	require.NoError(t, err)
	reader.db = recordedDB
	t.Cleanup(func() {
		reader.db, reader.store = originalDB, originalStore
		require.NoError(t, recordedDB.Close())
	})
	search, err := reader.PrepareSearch(ctx, enc, "needle", false)
	require.NoError(t, err)
	_, _, err = search(ctx, 1)
	require.NoError(t, err)
	want, wantExhausted, err := reader.SearchPage(ctx, enc, "needle", 2)
	require.NoError(t, err)
	recorder.scans, recorder.windows = 0, 0
	got, exhausted, err := search(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, 1, recorder.scans)
	require.Equal(t, 1, recorder.windows)
	require.Equal(t, want, got)
	require.Equal(t, wantExhausted, exhausted)

	kept, err := reader.PrepareSearch(ctx, enc, "needle", true)
	require.NoError(t, err)
	for _, size := range []int{1, 2} {
		want, exhausted, err := reader.SearchPage(ctx, enc, "needle", size)
		require.NoError(t, err)
		recorder.scans, recorder.windows = 0, 0
		got, gotExhausted, err := kept(ctx, size)
		require.NoError(t, err)
		if size == 1 {
			require.Equal(t, 1, recorder.scans)
			require.Equal(t, 1, recorder.windows)
		} else {
			require.Zero(t, recorder.scans)
		}
		require.Equal(t, want, got)
		require.Equal(t, exhausted, gotExhausted)
	}
	recorder.scans, recorder.windows = 0, 0

	src.rows[0].unit.Content = "changed beta document"
	src.rows = append(src.rows, fakeUnit{unit: userDoc("s1", "u4", 3, "best topic"), endedAt: "2024-01-02T00:00:00Z"})
	_, err = writer.Build(ctx, src, enc, gen, BuildOptions{})
	require.NoError(t, err)
	got, exhausted, err = kept(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, 1, recorder.windows)
	want, wantExhausted, err = reader.SearchPage(ctx, enc, "needle", 3)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantExhausted, exhausted)
	require.Equal(t, 3, want[0].Ordinal)
	recorder.scans, recorder.windows = 0, 0
	got, exhausted, err = search(ctx, 3)
	require.NoError(t, err)
	scans, windows := recorder.scans, recorder.windows
	want, wantExhausted, err = reader.SearchPage(ctx, enc, "needle", 3)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantExhausted, exhausted)
	require.Equal(t, 3, got[0].Ordinal)
	require.Equal(t, 1, scans)
	require.Equal(t, 1, windows)

	src.rows[0].unit.Content = "different content after refresh"
	_, err = writer.Refresh(ctx, src, true, true, nil)
	require.NoError(t, err)
	want, wantExhausted, err = reader.SearchPage(ctx, enc, "needle", 4)
	require.NoError(t, err)
	got, exhausted, err = search(ctx, 4)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantExhausted, exhausted)
	var writeErr error
	wrote := false
	recorder.afterWindow = func() {
		wrote = true
		recorder.afterWindow = nil
		src.rows[1].unit.Content = "rewritten alpha"
		_, writeErr = writer.Build(ctx, src, enc, gen, BuildOptions{})
	}
	boundarySearch, err := reader.PrepareSearch(ctx, enc, "needle", true)
	require.NoError(t, err)
	recorder.scans, recorder.windows = 0, 0
	got, _, err = boundarySearch(ctx, 3)
	require.NoError(t, err)
	require.True(t, wrote)
	require.NoError(t, writeErr)
	require.Len(t, got, 3)
	assert.Contains(t, []string{got[0].Snippet, got[1].Snippet, got[2].Snippet}, "rewritten alpha")
	assert.Equal(t, 2, recorder.windows)

	writes := 0
	var rewrite func()
	rewrite = func() {
		writes++
		recorder.afterWindow = nil
		src.rows[1].unit.Content = fmt.Sprintf("revision-%d alpha", writes)
		_, writeErr = writer.Build(ctx, src, enc, gen, BuildOptions{})
		if writes == 1 {
			recorder.afterWindow = rewrite
		}
	}
	recorder.afterWindow = rewrite
	boundarySearch, err = reader.PrepareSearch(ctx, enc, "needle", true)
	require.NoError(t, err)
	recorder.scans, recorder.windows = 0, 0
	got, _, err = boundarySearch(ctx, 3)
	require.NoError(t, err)
	require.NoError(t, writeErr)
	require.Equal(t, 2, writes)
	assert.Equal(t, 2, recorder.windows)
	assert.Equal(t, 3, recorder.scans)
	require.Len(t, got, 3)
	assert.Contains(t, []string{got[0].Snippet, got[1].Snippet, got[2].Snippet}, "revision-2 alpha")
}

func TestPreparedSearchFallsBackWhenChangeCheckFails(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	_, err := ix.Build(ctx, threeDocSearchSource(), fakeSearchEncoder(), fakeGeneration("fake-model"), BuildOptions{})
	require.NoError(t, err)
	search, err := ix.PrepareSearch(ctx, fakeSearchEncoder(), "alpha", false)
	require.NoError(t, err)
	_, _, err = search(ctx, 1)
	require.NoError(t, err)
	var denied atomic.Bool
	require.NoError(t, ix.changeDB.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, name, _, _ string) int {
			if op == sqlite3.SQLITE_PRAGMA && strings.EqualFold(name, "data_version") {
				denied.Store(true)
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	want, wantExhausted, err := ix.SearchPage(ctx, fakeSearchEncoder(), "alpha", 2)
	require.NoError(t, err)
	got, exhausted, err := search(ctx, 2)
	require.NoError(t, err)
	require.True(t, denied.Load())
	require.Equal(t, want, got)
	require.Equal(t, wantExhausted, exhausted)
}

func TestPreparedSearchFallsBackWhenWindowQueryFails(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	_, err := ix.Build(ctx, threeDocSearchSource(), fakeSearchEncoder(), fakeGeneration("fake-model"), BuildOptions{})
	require.NoError(t, err)
	search, err := ix.PrepareSearch(ctx, fakeSearchEncoder(), "alpha", false)
	require.NoError(t, err)
	_, _, err = search(ctx, 1)
	require.NoError(t, err)
	ix.db.SetMaxOpenConns(1)
	conn, err := ix.db.Conn(ctx)
	require.NoError(t, err)
	var denied atomic.Bool
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, _, name, _ string) int {
			if op == sqlite3.SQLITE_FUNCTION && strings.EqualFold(name, "row_number") {
				denied.Store(true)
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	want, wantExhausted, err := ix.SearchPage(ctx, fakeSearchEncoder(), "alpha", 2)
	require.NoError(t, err)
	got, exhausted, err := search(ctx, 2)
	require.NoError(t, err)
	require.True(t, denied.Load())
	require.Equal(t, want, got)
	require.Equal(t, wantExhausted, exhausted)
}

func TestVectorMirrorReusesSQL(t *testing.T) {
	ix := openTestIndex(t)
	var preparations atomic.Int64
	conn, err := ix.db.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		// Count compilation of the mirror's slot and content-hash lookups.
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, _, _, _ string) int {
			if op == sqlite3.SQLITE_SELECT {
				preparations.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())

	sentinel := 0
	for i := range 22 {
		unit := userDoc("session", fmt.Sprintf("source-%d", i), i, fmt.Sprintf("document %d", i))
		key := DocKey(unit.Kind, unit.SessionID, unit.SourceUUID, i, 1)
		unchanged, evicted, err := ix.upsertMirrorRow(t.Context(), key, unit, &sentinel, nil)
		require.NoError(t, err)
		require.False(t, unchanged)
		require.Empty(t, evicted)
		if i == 1 {
			preparations.Store(0)
		}
	}
	assert.Zero(t, preparations.Load(), "later documents must reuse compiled mirror lookups")
	var count int
	require.NoError(t, ix.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_messages`).Scan(&count))
	assert.Equal(t, 22, count)
	var content string
	require.NoError(t, ix.db.QueryRowContext(t.Context(),
		`SELECT content FROM vector_messages WHERE session_id = 'session' AND ordinal = 21`).Scan(&content))
	assert.Equal(t, "document 21", content)
}
