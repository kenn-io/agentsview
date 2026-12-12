//go:build pgtest

package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

type frustrationFixture struct {
	syncer                     *Sync
	local                      *db.DB
	pg                         *sql.DB
	ctx                        context.Context
	url, schema, versionColumn string
}

func newFrustrationFixture(t *testing.T, schema string) *frustrationFixture {
	t.Helper()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, schema)
	url := testPGURL(t)
	for _, id := range []string{"one", "two"} {
		require.NoError(t, local.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "sample", Machine: "workstation", MessageCount: 1}))
		require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "this is broken"}}))
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}))
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	column, err := sessionVersionColumnPG(ctx, pg)
	require.NoError(t, err)
	return &frustrationFixture{syncer, local, pg, ctx, url, schema, column}
}

func (f *frustrationFixture) open(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(f.ctx, f.url, f.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func waitFrustrationSave(store *Store) {
	store.runtimeState().frustrationSaves.wg.Wait()
}

type frustrationOverlapTracer struct {
	queries atomic.Int32
	overlap chan struct{}
}

func (tracer *frustrationOverlapTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, pgFrustrationScanMarker) {
		if tracer.queries.Add(1) == 2 {
			close(tracer.overlap)
		}
		select {
		case <-tracer.overlap:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*frustrationOverlapTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type frustrationBlockedTracer struct {
	started chan struct{}
	release chan struct{}
}

func (tracer *frustrationBlockedTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, pgFrustrationScanMarker) {
		tracer.started <- struct{}{}
		select {
		case <-tracer.release:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*frustrationBlockedTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestFrustrationConcurrentScansLeaveConnection(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	tracer := &frustrationBlockedTracer{started: make(chan struct{}, 3), release: make(chan struct{})}
	reader := tracedContentReader(t, f.open(t), tracer)
	reader.DB().SetMaxOpenConns(3)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 3)
	for range 3 {
		go func() {
			_, _, err := reader.scanFrustrationCounts(ctx, []string{"one", "two"}, f.versionColumn)
			done <- err
		}()
	}
	defer func() {
		close(tracer.release)
		for range 3 {
			assert.NoError(t, <-done)
		}
	}()
	for range 2 {
		select {
		case <-tracer.started:
		case <-ctx.Done():
			t.Fatal("scans did not start")
		}
	}
	select {
	case <-tracer.started:
		t.Fatal("third scan took the reserved connection")
	case <-time.After(time.Second):
	}
	readCtx, cancelRead := context.WithTimeout(ctx, time.Second)
	defer cancelRead()
	var one int
	require.NoError(t, reader.DB().QueryRowContext(readCtx, "SELECT 1").Scan(&one))
	assert.Equal(t, 1, one)
}

func TestFrustrationCountsParallelScan(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO sessions (id, machine, project, agent, message_count, user_message_count, quality_signal_version, created_at)
		SELECT 'batch-' || n, 'host', CASE WHEN n % 2 = 0 THEN 'project-a' ELSE 'project-b' END, 'claude', 1, 1, 1, now() FROM generate_series(1, 500) n`)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(f.ctx, `INSERT INTO messages (session_id, ordinal, role, content)
		SELECT 'batch-' || n, 0, 'user', CASE n % 3 WHEN 0 THEN 'this is broken' WHEN 1 THEN 'all is well' ELSE 'もういい、this is broken' END FROM generate_series(1, 500) n`)
	require.NoError(t, err)
	ids := make([]string, 500)
	for i := range ids {
		ids[i] = fmt.Sprintf("batch-%d", i+1)
	}
	wantCounts, wantVersions, err := store.scanFrustrationSlice(f.ctx, ids, f.versionColumn)
	require.NoError(t, err)
	require.Len(t, wantVersions, 500)
	require.NotContains(t, wantCounts, "batch-1")
	tracer := &frustrationOverlapTracer{overlap: make(chan struct{})}
	reader := tracedContentReader(t, store, tracer)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	counts, versions, err := reader.scanFrustrationCounts(ctx, ids, f.versionColumn)
	require.NoError(t, err)
	assert.Equal(t, wantCounts, counts)
	assert.Equal(t, wantVersions, versions)
	assert.EqualValues(t, 4, tracer.queries.Load())

	tx, err := reader.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer tx.Rollback()
	counts, versions, err = reader.readView(tx).scanFrustrationCounts(ctx, ids, f.versionColumn)
	require.NoError(t, err)
	assert.Equal(t, wantCounts, counts)
	assert.Equal(t, wantVersions, versions)
	assert.EqualValues(t, 5, tracer.queries.Load())

	reader.DB().SetMaxOpenConns(5)
	counts, versions, err = reader.scanFrustrationCounts(ctx, ids, f.versionColumn)
	require.NoError(t, err)
	assert.Equal(t, wantCounts, counts)
	assert.Equal(t, wantVersions, versions)
	assert.EqualValues(t, 7, tracer.queries.Load())

	counter := &signalRowsCounter{storeExecutor: reader.pg}
	reader.pg = counter
	canceled, cancelScan := context.WithCancel(f.ctx)
	cancelScan()
	counts, versions, err = reader.scanFrustrationCounts(canceled, ids, f.versionColumn)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, counts)
	assert.Nil(t, versions)
	assert.Zero(t, counter.scans.Load(), "a canceled scan must not start worker queries")

	for i, project := range []string{"project-a", "project-b"} {
		want := 0
		for n := 1; n <= 500; n++ {
			if n%2 == i {
				want += wantCounts[fmt.Sprintf("batch-%d", n)]
			}
		}
		result, err := store.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{Project: project})
		require.NoError(t, err)
		assert.Equal(t, 250, result.QualityHealth.ComputedSessions)
		assert.Equal(t, want, result.QualityHealth.Totals.FrustrationMarkerCount)
	}
}

type frustrationSyncTracer struct {
	queries   atomic.Int32
	firstRead chan struct{}
	synced    chan struct{}
}

type frustrationQueryKey struct{}

// TraceQueryStart holds the second prompt read until a sync commits.
func (tracer *frustrationSyncTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, pgFrustrationScanMarker) {
		return ctx
	}
	n := tracer.queries.Add(1)
	if n == 2 {
		select {
		case <-tracer.synced:
		case <-ctx.Done():
		}
	}
	return context.WithValue(ctx, frustrationQueryKey{}, n)
}

func (tracer *frustrationSyncTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(frustrationQueryKey{}) == int32(1) {
		close(tracer.firstRead)
	}
}

func TestFrustrationCountsParallelScanSeesOneCommittedSync(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	tracer := &frustrationSyncTracer{firstRead: make(chan struct{}), synced: make(chan struct{})}
	reader := tracedContentReader(t, f.open(t), tracer)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	type scanResult struct {
		counts   map[string]int
		versions map[string]string
		err      error
	}
	done := make(chan scanResult, 1)
	go func() {
		counts, versions, err := reader.scanFrustrationCounts(ctx, []string{"one", "two"}, f.versionColumn)
		done <- scanResult{counts, versions, err}
	}()
	select {
	case <-tracer.firstRead:
	case <-ctx.Done():
		t.Fatal("no slice finished reading")
	}
	// One sync clears the marker from both sessions after one slice has read.
	tx, err := f.pg.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, `UPDATE messages SET content = 'all is well' WHERE session_id IN ('one', 'two')`)
	require.NoError(t, err)
	_, err = tx.ExecContext(f.ctx, `UPDATE sessions SET updated_at = now() WHERE id IN ('one', 'two')`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	close(tracer.synced)
	got := <-done
	require.NoError(t, got.err)
	assert.Empty(t, got.counts)
	versions, err := db.ScanTrendVersions(f.pg.QueryContext(ctx, `SELECT id, `+frustrationSessionVersion(f.versionColumn)+` FROM sessions WHERE id = ANY($1)`, []string{"one", "two"}))
	require.NoError(t, err)
	assert.Equal(t, versions, got.versions)
	assert.EqualValues(t, 3, tracer.queries.Load())
}

func TestFrustrationSaveDoesNotRetryUnwritableCounts(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	counts, versions, err := store.scanFrustrationCounts(f.ctx, []string{"one", "two"}, f.versionColumn)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(f.ctx, `INSERT INTO session_frustration_counts (session_id, session_version, rules_version, marker_count) VALUES ('one', $1, $2, 7)`, versions["one"], frustrationMarkerRulesVersion+1)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(f.ctx, `UPDATE sessions SET updated_at = now() WHERE id = 'two'`)
	require.NoError(t, err)
	skipped, err := store.writeFrustrationCounts(f.ctx, versions, counts, f.versionColumn)
	require.NoError(t, err)
	require.Empty(t, skipped)
	var count int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT marker_count FROM session_frustration_counts WHERE session_id = 'one'`).Scan(&count))
	require.Equal(t, 7, count)
	store.storeFrustrationCountsForRead(versions, counts, f.versionColumn)
	waitFrustrationSave(store)
}

func (f *frustrationFixture) replace(t *testing.T, id, content string) {
	t.Helper()
	session := db.Session{ID: id, Agent: "claude", Project: "sample", Machine: "workstation", MessageCount: 1}
	_, err := f.local.WriteSessionBatchContext(f.ctx, []db.SessionBatchWrite{{Session: session, Messages: []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: content}}, ReplaceMessages: true}})
	require.NoError(t, err)
	require.NoError(t, f.local.UpdateSessionSignals(f.ctx, id, db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}))
	_, err = f.syncer.Push(f.ctx, false, nil)
	require.NoError(t, err)
}

func TestFrustrationCountsRulesAndRestart(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	result, err := store.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	waitFrustrationSave(store)
	require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
	if f.versionColumn == "xmin" {
		roleURL := newUsageJournalRole(t, f.syncer, `GRANT SELECT ON sessions, session_frustration_counts TO ROLE`)
		reader, err := NewStore(f.ctx, roleURL, f.schema, true)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var one int
		err = reader.DB().QueryRowContext(f.ctx, `SELECT 1 FROM messages LIMIT 1`).Scan(&one)
		require.Error(t, err)
		restarted, err := reader.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		require.Equal(t, 2, restarted.QualityHealth.Totals.FrustrationMarkerCount)
	}
	_, err = f.pg.ExecContext(f.ctx, `UPDATE session_frustration_counts SET rules_version = $1, marker_count = 7 WHERE session_id = 'one'`, frustrationMarkerRulesVersion+1)
	require.NoError(t, err)
	store = f.open(t)
	result, err = store.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	waitFrustrationSave(store)
	require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
	var version, count int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version, marker_count FROM session_frustration_counts WHERE session_id = 'one'`).Scan(&version, &count))
	require.Equal(t, frustrationMarkerRulesVersion+1, version)
	require.Equal(t, 7, count)
	stale, err := f.open(t).staleFrustrationSessions(f.ctx, f.versionColumn)
	require.NoError(t, err)
	require.NotContains(t, stale, "one")
	_, err = f.pg.ExecContext(f.ctx, `UPDATE session_frustration_counts SET rules_version = 0 WHERE session_id = 'one'`)
	require.NoError(t, err)
	stale, err = f.open(t).staleFrustrationSessions(f.ctx, f.versionColumn)
	require.NoError(t, err)
	require.Contains(t, stale, "one")
	store = f.open(t)
	result, err = store.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	waitFrustrationSave(store)
	require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version, marker_count FROM session_frustration_counts WHERE session_id = 'one'`).Scan(&version, &count))
	require.Equal(t, frustrationMarkerRulesVersion, version)
	require.Equal(t, 1, count)
}

func TestFrustrationCountsUnavailable(t *testing.T) {
	// An empty database: the missing-table case repairs the schema with its
	// own EnsureSchema run, so the schema must not come from a template copy.
	testPGURL(t)
	t.Run("restricted reader", func(t *testing.T) {
		f := newFrustrationFixture(t, "agentsview_frustration_reader_test")
		if f.versionColumn != "xmin" {
			t.Skip("PostgreSQL roles required")
		}
		store := f.open(t)
		_, err := store.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		waitFrustrationSave(store)
		_, err = f.pg.ExecContext(f.ctx, `UPDATE session_frustration_counts SET rules_version = 0 WHERE session_id = 'one'`)
		require.NoError(t, err)
		roleURL := newUsageJournalRole(t, f.syncer, `GRANT SELECT ON ALL TABLES IN SCHEMA `+f.schema+` TO ROLE`)
		reader, err := NewStore(f.ctx, roleURL, f.schema, true)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var output bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&output)
		defer log.SetOutput(previous)
		result, err := reader.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		waitFrustrationSave(reader)
		require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
		require.NotContains(t, output.String(), "storing frustration counts")
	})
	t.Run("missing table and borrowed snapshot", func(t *testing.T) {
		f := newFrustrationFixture(t, "agentsview_frustration_missing_test")
		owner := f.open(t)
		tx, err := f.pg.BeginTx(f.ctx, nil)
		require.NoError(t, err)
		result, err := owner.readView(tx).GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
		require.NoError(t, tx.Rollback())
		var count int
		require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts`).Scan(&count))
		require.Zero(t, count)
		_, err = f.pg.ExecContext(f.ctx, `DROP TABLE session_frustration_counts`)
		require.NoError(t, err)
		var output bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&output)
		defer log.SetOutput(previous)
		store := f.open(t)
		result, err = store.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		waitFrustrationSave(store)
		require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
		require.NotContains(t, output.String(), "storing frustration counts")
		require.NotContains(t, output.String(), "loading frustration counts")
		f.syncer.schemaDone = false
		require.NoError(t, f.syncer.EnsureSchema(f.ctx))
		var exists bool
		require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT to_regclass('session_frustration_counts') IS NOT NULL`).Scan(&exists))
		require.True(t, exists)
	})
}

func TestFrustrationCountsDelayedSave(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	_, versions, err := store.signalRows(f.ctx, db.AnalyticsFilter{}, f.versionColumn)
	require.NoError(t, err)
	f.replace(t, "one", "Please explain this function.")
	writer := f.open(t)
	_, err = writer.GetAnalyticsSignals(f.ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	waitFrustrationSave(writer)
	_, err = f.pg.ExecContext(f.ctx, `DELETE FROM session_frustration_counts WHERE session_id = 'two'`)
	require.NoError(t, err)
	require.NoError(t, store.storeFrustrationCounts(f.ctx, versions, map[string]int{"one": 9, "two": 1}, f.versionColumn))
	var saved string
	var count int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT session_version, marker_count FROM session_frustration_counts WHERE session_id = 'one'`).Scan(&saved, &count))
	require.NotEqual(t, versions["one"], saved)
	require.Zero(t, count)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT session_version, marker_count FROM session_frustration_counts WHERE session_id = 'two'`).Scan(&saved, &count))
	require.Equal(t, versions["two"], saved)
	require.Equal(t, 1, count)
}

func TestFrustrationCountsRetryTimedOutBatch(t *testing.T) {
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("batching is PostgreSQL-specific")
	}
	f := newFrustrationFixture(t, "agentsview")
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO sessions (id, machine, project, agent) SELECT 'batch-' || n, 'test', 'sample', 'claude' FROM generate_series(1, 513) n`)
	require.NoError(t, err)
	rows, err := f.pg.QueryContext(f.ctx, `SELECT id, `+frustrationSessionVersion(f.versionColumn)+` FROM sessions WHERE id LIKE 'batch-%'`)
	require.NoError(t, err)
	versions := make(map[string]string)
	counts := make(map[string]int)
	for rows.Next() {
		var id, version string
		require.NoError(t, rows.Scan(&id, &version))
		versions[id], counts[id] = version, 1
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, versions, 513)
	_, err = f.pg.ExecContext(f.ctx, `CREATE SEQUENCE frustration_test_attempt;
		CREATE FUNCTION delay_first_frustration_save() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('frustration_test_attempt') = 1 THEN
				PERFORM pg_sleep(5);
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER delay_first_frustration_save BEFORE INSERT ON session_frustration_counts
		FOR EACH ROW EXECUTE FUNCTION delay_first_frustration_save()`)
	require.NoError(t, err)
	previous := frustrationFillChunkTimeout
	frustrationFillChunkTimeout = 2 * time.Second
	t.Cleanup(func() { frustrationFillChunkTimeout = previous })
	store := f.open(t)
	retry, err := store.writeFrustrationCounts(f.ctx, versions, counts, f.versionColumn)
	require.NoError(t, err)
	require.Len(t, retry, 512)
	var saved int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE session_id LIKE 'batch-%' AND marker_count = 1`).Scan(&saved))
	require.Equal(t, 1, saved)
	for id, version := range retry {
		require.Equal(t, versions[id], version)
	}
	// The canceled write can still hold its advisory locks until PostgreSQL
	// finishes rolling it back. Wait for one of those locks before retrying.
	for id := range retry {
		_, err = f.pg.ExecContext(f.ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':frustration:' || $1, 0))`, id)
		require.NoError(t, err)
		break
	}
	retry, err = store.writeFrustrationCounts(f.ctx, retry, counts, f.versionColumn)
	require.NoError(t, err)
	require.Empty(t, retry)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE session_id LIKE 'batch-%' AND marker_count = 1`).Scan(&saved))
	require.Equal(t, 513, saved)
}

func TestFrustrationCountsBulkSaves(t *testing.T) {
	t.Parallel()
	f := newFrustrationFixture(t, "agentsview")
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO sessions (id, machine, project, agent) SELECT 'bulk-' || n, 'test', 'sample', 'claude' FROM generate_series(1, 10000) n`)
	require.NoError(t, err)
	rows, err := f.pg.QueryContext(f.ctx, `SELECT id, `+frustrationSessionVersion(f.versionColumn)+` FROM sessions WHERE id LIKE 'bulk-%'`)
	require.NoError(t, err)
	versions := make(map[string]string, 10000)
	counts := make(map[string]int, 10000)
	for rows.Next() {
		var id, version string
		require.NoError(t, rows.Scan(&id, &version))
		versions[id] = version
		counts[id] = 1
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, versions, 10000)
	store := f.open(t)
	t.Run("refresh", func(t *testing.T) {
		_, err := f.pg.ExecContext(f.ctx, `INSERT INTO session_frustration_counts (session_id, session_version, rules_version, marker_count) SELECT id, 'old', $1, 0 FROM sessions WHERE id LIKE 'bulk-%'`, frustrationMarkerRulesVersion)
		require.NoError(t, err)
		require.NoError(t, store.storeFrustrationCounts(f.ctx, versions, counts, f.versionColumn))
		var refreshed int
		require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE session_id LIKE 'bulk-%' AND marker_count = 1 AND session_version <> 'old'`).Scan(&refreshed))
		require.Equal(t, 10000, refreshed)
	})
	t.Run("concurrent cold saves", func(t *testing.T) {
		_, err := f.pg.ExecContext(f.ctx, `DELETE FROM session_frustration_counts`)
		require.NoError(t, err)
		start := make(chan struct{})
		results := make(chan error, 8)
		for range 8 {
			go func() {
				<-start
				results <- store.storeFrustrationCounts(f.ctx, versions, counts, f.versionColumn)
			}()
		}
		close(start)
		for range 8 {
			assert.NoError(t, <-results)
		}
		var count int
		require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE marker_count = 1`).Scan(&count))
		require.Equal(t, len(versions), count)
	})
}

func TestReviewerSaveIndependentRowsWhileOneLocked(t *testing.T) {
	t.Parallel()
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("SKIP LOCKED is PostgreSQL-specific")
	}
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	store.DB().SetMaxOpenConns(1)
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO session_frustration_counts(session_id,session_version,rules_version,marker_count) VALUES ('one','stale',0,0)`)
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, `SELECT 1 FROM session_frustration_counts WHERE session_id='one' FOR UPDATE`)
	require.NoError(t, err)
	filter := db.AnalyticsFilter{Timezone: "Local"}
	result, err := store.GetAnalyticsSignals(f.ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 2, result.QualityHealth.Totals.FrustrationMarkerCount)
	var rules int
	require.Eventually(t, func() bool {
		return f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='two'`).Scan(&rules) == nil && rules == frustrationMarkerRulesVersion
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='one'`).Scan(&rules))
	require.Zero(t, rules)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='two'`).Scan(&rules))
	require.Equal(t, frustrationMarkerRulesVersion, rules)
	require.NoError(t, tx.Rollback())
	waitFrustrationSave(store)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='one'`).Scan(&rules))
	require.Zero(t, rules)
	stop := store.StartFrustrationFill(f.ctx)
	defer stop()
	require.Eventually(t, func() bool {
		return f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='one'`).Scan(&rules) == nil && rules == frustrationMarkerRulesVersion
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='one'`).Scan(&rules))
	require.Equal(t, frustrationMarkerRulesVersion, rules)
}

func TestReviewerFillRetriesBriefRowLock(t *testing.T) {
	t.Parallel()
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("SKIP LOCKED is PostgreSQL-specific")
	}
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO session_frustration_counts(session_id,session_version,rules_version,marker_count) VALUES ('one','stale',0,0)`)
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, `SELECT 1 FROM session_frustration_counts WHERE session_id='one' FOR UPDATE`)
	require.NoError(t, err)
	stop := store.StartFrustrationFill(f.ctx)
	defer stop()
	require.Eventually(t, func() bool {
		var rules int
		return f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='two'`).Scan(&rules) == nil && rules == frustrationMarkerRulesVersion
	}, 10*time.Second, 10*time.Millisecond)
	var rules int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='one'`).Scan(&rules))
	require.Zero(t, rules)
	require.NoError(t, tx.Rollback())
	require.Eventually(t, func() bool {
		return f.pg.QueryRowContext(f.ctx, `SELECT rules_version FROM session_frustration_counts WHERE session_id='one'`).Scan(&rules) == nil && rules == frustrationMarkerRulesVersion
	}, 10*time.Second, 10*time.Millisecond)
}

func TestFrustrationSaveShutdown(t *testing.T) {
	t.Parallel()
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("lock wait inspection requires PostgreSQL")
	}
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	_, versions, err := store.signalRows(f.ctx, db.AnalyticsFilter{}, f.versionColumn)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(f.ctx, `INSERT INTO session_frustration_counts(session_id,session_version,rules_version,marker_count) VALUES ('one','stale',0,0)`)
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, `LOCK TABLE session_frustration_counts IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	var blocker int
	require.NoError(t, tx.QueryRowContext(f.ctx, `SELECT pg_backend_pid()`).Scan(&blocker))
	store.storeFrustrationCountsForRead(versions, map[string]int{"one": 1, "two": 1}, f.versionColumn)
	require.Eventually(t, func() bool {
		var blocked bool
		err := f.pg.QueryRowContext(f.ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, blocker).Scan(&blocked)
		return err == nil && blocked
	}, 10*time.Second, 10*time.Millisecond)
	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("close waited for the locked save")
	}
}

func TestFrustrationFillWaitsForUsageWarm(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		server, _ := testPGServer(t)
		if server.cockroach {
			t.Skip("Usage warm-up requires PostgreSQL")
		}
		f := newFrustrationFixture(t, "frustration_wait_usage")
		store := f.open(t)
		_, err := f.pg.ExecContext(f.ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens,occurred_at) VALUES ('one','provider','model',20,'2026-01-01')`)
		require.NoError(t, err)
		probe := attachUsageCacheProbe(t, store, t.TempDir())
		store.usageCache.DeferWork()
		started, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		probe.before = func(ctx context.Context, _ []string) error {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		require.NoError(t, store.WarmUsageCache(f.ctx))
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("Usage warm-up did not start")
		}
		stop := store.StartFrustrationFill(f.ctx)
		defer func() { unblock(); stop() }()
		time.Sleep(500 * time.Millisecond)
		var count int
		require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts`).Scan(&count))
		require.Zero(t, count, "fill started while Usage was warming")
		unblock()
		require.Eventually(t, func() bool {
			return f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE marker_count=1`).Scan(&count) == nil && count == 2
		}, 20*time.Second, 100*time.Millisecond)
	})
	t.Run("background failure", func(t *testing.T) {
		server, _ := testPGServer(t)
		if server.cockroach {
			t.Skip("Usage warm-up requires PostgreSQL")
		}
		f := newFrustrationFixture(t, "agentsview")
		store := f.open(t)
		_, err := f.pg.ExecContext(f.ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens,occurred_at) VALUES ('one','provider','model',20,'2026-01-01')`)
		require.NoError(t, err)
		probe := attachUsageCacheProbe(t, store, t.TempDir())
		store.usageCache.SetWarmRetryDelayForTest(time.Minute)
		store.usageCache.DeferWork()
		failed := make(chan struct{})
		var once sync.Once
		probe.before = func(context.Context, []string) error {
			once.Do(func() { close(failed) })
			return fmt.Errorf("usage source failed")
		}
		require.NoError(t, store.WarmUsageCache(f.ctx))
		stop := store.StartFrustrationFill(f.ctx)
		defer stop()
		select {
		case <-failed:
		case <-time.After(10 * time.Second):
			t.Fatal("Usage warm-up did not reach the failing source")
		}
		require.Eventually(t, func() bool {
			var count int
			return f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE marker_count=1`).Scan(&count) == nil && count == 2
		}, 5*time.Second, 100*time.Millisecond)
		ctx, cancel := context.WithTimeout(f.ctx, 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, store.usageCache.WaitWarm(ctx), context.DeadlineExceeded)
	})
	t.Run("failure", func(t *testing.T) {
		server, _ := testPGServer(t)
		if server.cockroach {
			t.Skip("Usage warm-up requires PostgreSQL")
		}
		f := newFrustrationFixture(t, "agentsview")
		store := f.open(t)
		path := filepath.Join(t.TempDir(), "unavailable")
		require.NoError(t, os.WriteFile(path, []byte("unavailable"), 0600))
		attachUsageCacheProbe(t, store, path)
		store.usageCache.SetWarmRetryDelayForTest(time.Second)
		store.usageCache.DeferWork()
		t.Setenv("TMPDIR", path)
		require.Error(t, store.WarmUsageCache(f.ctx))
		stop := store.StartFrustrationFill(f.ctx)
		defer stop()
		require.Eventually(t, func() bool {
			var count int
			return f.pg.QueryRowContext(f.ctx, `SELECT count(*) FROM session_frustration_counts WHERE marker_count=1`).Scan(&count) == nil && count == 2
		}, 10*time.Second, 100*time.Millisecond)
	})
}

func addFrustrationFillSessions(t *testing.T, f *frustrationFixture) []string {
	t.Helper()
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO sessions (id, machine, project, agent, started_at, message_count) SELECT 'filler-' || n, 'first', 'sample', 'claude', '2026-01-01', 1 FROM generate_series(1, 499) n`)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(f.ctx, `INSERT INTO messages (session_id, ordinal, role, content) SELECT id, 0, 'user', 'hello' FROM sessions WHERE id LIKE 'filler-%'`)
	require.NoError(t, err)
	ids := []string{"one"}
	for i := 1; i <= 499; i++ {
		ids = append(ids, fmt.Sprintf("filler-%d", i))
	}
	return append(ids, "two")
}

type timeoutFirstFrustrationScan struct {
	storeExecutor
	scans atomic.Int32
}

func (e *timeoutFirstFrustrationScan) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "SELECT session_id, NULL") && e.scans.Add(1) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.storeExecutor.QueryContext(ctx, query, args...)
}

func TestFrustrationFillSkipsTimedOutChunk(t *testing.T) {
	previous := frustrationFillChunkTimeout
	frustrationFillChunkTimeout = time.Second
	defer func() { frustrationFillChunkTimeout = previous }()
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	ids := addFrustrationFillSessions(t, f)
	store.pg = &timeoutFirstFrustrationScan{storeExecutor: store.pg}
	err := store.fillFrustrationCounts(f.ctx, ids, f.versionColumn)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var count int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT marker_count FROM session_frustration_counts WHERE session_id='two'`).Scan(&count))
	require.Equal(t, 1, count, "later chunk should finish after a timeout")
}

func TestFrustrationFillTimeoutWaitingForScanBudget(t *testing.T) {
	previous := frustrationFillChunkTimeout
	frustrationFillChunkTimeout = time.Second
	t.Cleanup(func() { frustrationFillChunkTimeout = previous })
	f := newFrustrationFixture(t, "agentsview")
	tracer := &frustrationBlockedTracer{started: make(chan struct{}, 3), release: make(chan struct{})}
	reader := tracedContentReader(t, f.open(t), tracer)
	reader.DB().SetMaxOpenConns(3)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := reader.scanFrustrationCounts(ctx, []string{"one", "two"}, f.versionColumn)
			done <- err
		}()
	}
	defer func() {
		close(tracer.release)
		for range 2 {
			assert.NoError(t, <-done)
		}
	}()
	for range 2 {
		select {
		case <-tracer.started:
		case <-ctx.Done():
			t.Fatal("scans did not start")
		}
	}
	err := reader.fillFrustrationCounts(ctx, []string{"one", "two"}, f.versionColumn)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case <-tracer.started:
		t.Fatal("fill started a scan while waiting for the budget")
	default:
	}
}

func TestFrustrationFillDeploymentGates(t *testing.T) {
	testPGURL(t)
	for _, scenario := range []string{"read-only", "read-only-transaction", "writable"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFrustrationFixture(t, "frustration_gate_"+strings.ReplaceAll(scenario, "-", "_"))
			if f.versionColumn != "xmin" {
				t.Skip("PostgreSQL roles required")
			}
			grants := `GRANT SELECT ON ALL TABLES IN SCHEMA ` + f.schema + ` TO ROLE`
			if scenario != "read-only" {
				grants += `; GRANT INSERT, UPDATE ON session_frustration_counts TO ROLE`
			}
			if scenario == "read-only-transaction" {
				grants += `; ALTER USER ROLE SET default_transaction_read_only = on`
			}
			url := newUsageJournalRole(t, f.syncer, grants)
			store, err := NewStore(f.ctx, url, f.schema, true)
			require.NoError(t, err)
			defer store.Close()
			writable, err := store.canFillFrustrationCounts(f.ctx)
			require.NoError(t, err)
			require.Equal(t, scenario == "writable", writable)
			if scenario == "writable" {
				_, versions, err := store.scanFrustrationCounts(f.ctx, []string{"one"}, f.versionColumn)
				require.NoError(t, err)
				_, err = store.writeFrustrationCounts(f.ctx, versions, map[string]int{"one": 1}, f.versionColumn)
				require.NoError(t, err)
			}
		})
	}
}

type signalRowsCounter struct {
	storeExecutor
	reads        atomic.Int32
	scans        atomic.Int32
	scanSessions atomic.Int32
	entered      chan struct{}
	gate         chan struct{}
}

// flightWaitContext signals when the second request starts waiting on its flight.
type flightWaitContext struct {
	context.Context
	armed   atomic.Bool
	once    sync.Once
	waiting chan struct{}
}

func (c *flightWaitContext) Done() <-chan struct{} {
	if c.armed.Load() {
		c.once.Do(func() { close(c.waiting) })
	}
	return c.Context.Done()
}

func (c *signalRowsCounter) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := c.storeExecutor.QueryRowContext(ctx, query, args...)
	if wait, ok := ctx.(*flightWaitContext); ok && strings.Contains(query, "dashboard_common") {
		wait.armed.Store(true)
	}
	return row
}

func (c *signalRowsCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "health_score, health_grade, outcome") {
		if c.reads.Add(1) == 1 && c.gate != nil {
			close(c.entered)
			select {
			case <-c.gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	if strings.Contains(query, "SELECT session_id, NULL") {
		c.scans.Add(1)
		c.scanSessions.Add(int32(len(args[0].([]string))))
	}
	return c.storeExecutor.QueryContext(ctx, query, args...)
}

func TestFrustrationFillConcurrentSignalsShareOneLoad(t *testing.T) {
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	require.NotEmpty(t, store.keptAnalyticsVersion(f.ctx, "signals|{}"))
	_, err := f.pg.ExecContext(f.ctx, `INSERT INTO session_frustration_counts(session_id,session_version,rules_version,marker_count) VALUES ('one','stale',0,0), ('two','stale',0,0)`)
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, `SELECT 1 FROM session_frustration_counts WHERE session_id IN ('one', 'two') FOR UPDATE`)
	require.NoError(t, err)
	counter := &signalRowsCounter{storeExecutor: store.pg, entered: make(chan struct{}), gate: make(chan struct{})}
	store.pg = counter
	stop := store.StartFrustrationFill(f.ctx)
	defer func() { tx.Rollback(); stop() }()
	require.Eventually(t, func() bool { return counter.scanSessions.Load() == 2 }, 10*time.Second, 10*time.Millisecond)
	type response struct {
		result db.SignalsAnalyticsResponse
		err    error
	}
	done := make(chan response, 2)
	call := func(ctx context.Context) {
		result, err := store.GetAnalyticsSignals(ctx, db.AnalyticsFilter{})
		done <- response{result, err}
	}
	shortCtx, shortCancel := context.WithTimeout(f.ctx, time.Second)
	defer shortCancel()
	longCtx, longCancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer longCancel()
	go call(shortCtx)
	select {
	case <-counter.entered:
	case <-time.After(10 * time.Second):
		close(counter.gate)
		t.Fatal("signal rows query did not start")
	}
	wait := &flightWaitContext{Context: longCtx, waiting: make(chan struct{})}
	go call(wait)
	select {
	case <-wait.waiting:
	case <-time.After(10 * time.Second):
		close(counter.gate)
		t.Fatal("second request did not join the shared load")
	}
	close(counter.gate)
	for range 2 {
		select {
		case got := <-done:
			require.NoError(t, got.err)
			require.Equal(t, 2, got.result.QualityHealth.Totals.FrustrationMarkerCount)
		case <-time.After(10 * time.Second):
			t.Fatal("request waited for fill")
		}
	}
	// One row read confirms both requests reached the kept.Reads flight during the fill.
	require.EqualValues(t, 1, counter.reads.Load())
	// The fill and the one shared load each scan both sessions once.
	require.EqualValues(t, 4, counter.scanSessions.Load())
}

func TestFrustrationSaveSkipsConcurrentInsert(t *testing.T) {
	t.Parallel()
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("SKIP LOCKED is PostgreSQL-specific")
	}
	f := newFrustrationFixture(t, "agentsview")
	store := f.open(t)
	_, versions, err := store.scanFrustrationCounts(f.ctx, []string{"one", "two"}, f.versionColumn)
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':frustration:' || $1, 0))`, "one")
	require.NoError(t, err)
	_, err = tx.ExecContext(f.ctx, `INSERT INTO session_frustration_counts(session_id,session_version,rules_version,marker_count) VALUES ('one',$1,$2,1)`, versions["one"], frustrationMarkerRulesVersion)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	skipped, err := store.writeFrustrationCounts(ctx, versions, map[string]int{"one": 1, "two": 1}, f.versionColumn)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"one": versions["one"]}, skipped)
	var count int
	require.NoError(t, f.pg.QueryRowContext(f.ctx, `SELECT marker_count FROM session_frustration_counts WHERE session_id='two'`).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, tx.Rollback())
	skipped, err = store.writeFrustrationCounts(f.ctx, skipped, map[string]int{"one": 1}, f.versionColumn)
	require.NoError(t, err)
	require.Empty(t, skipped)
}
