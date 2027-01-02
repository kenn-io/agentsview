package clickhouse

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestStoreStartBackgroundDoesNotBlockCaller(t *testing.T) {
	store := NewStoreFromDB(nil, nil)
	store.scheduleServeMaintenance(serveBaseResult{
		materializePreparesUsage: true,
		usageBackfillPending:     true,
		terminalBackfillPending:  true,
	})

	maintStarted := make(chan struct{})
	maintRelease := make(chan struct{})
	warmStarted := make(chan struct{})
	warmRelease := make(chan struct{})

	var mu sync.Mutex
	var order []string
	var gotBase serveBaseResult
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() {
			close(maintRelease)
			close(warmRelease)
		})
	}
	t.Cleanup(releaseAll)

	store.backgroundMaintenanceFn = func(ctx context.Context, _ *sql.DB, base serveBaseResult) error {
		mu.Lock()
		order = append(order, "maintenance")
		gotBase = base
		mu.Unlock()
		close(maintStarted)
		select {
		case <-maintRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	store.backgroundWarmFn = func(ctx context.Context) error {
		mu.Lock()
		order = append(order, "warm")
		mu.Unlock()
		close(warmStarted)
		select {
		case <-warmRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Usage and Activity reads must return retryable ErrDataPreparing while backfills are pending.
	_, err := store.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.GetTopSessionsByCost(t.Context(), usagedb.UsageFilter{}, 10)
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.GetUsageSessionCounts(t.Context(), usagedb.UsageFilter{})
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.GetSessionUsage(t.Context(), "sess-1", true)
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.GetActivityReport(t.Context(), db.AnalyticsFilter{}, activity.Query{})
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.BuildActivityReportArtifacts(t.Context(), db.AnalyticsFilter{}, activity.Query{}, nil)
	require.ErrorIs(t, err, db.ErrDataPreparing)

	store.StartBackground(t.Context())

	// StartBackground must return immediately while background maintenance is still blocked.
	select {
	case <-maintStarted:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "background maintenance did not start asynchronously")
	}
	_, err = store.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
	require.ErrorIs(t, err, db.ErrDataPreparing, "usage reads must stay guarded while maintenance is running")

	releaseAll()
	select {
	case <-warmStarted:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "usage warm-up did not start after maintenance")
	}

	store.stopBackground()
	assert.False(t, store.usageBackfillPending.Load())
	assert.False(t, store.terminalBackfillPending.Load())

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	base := gotBase
	mu.Unlock()
	assert.Equal(t, []string{"maintenance", "warm"}, gotOrder)
	assert.True(t, base.materializePreparesUsage)
}

func TestStoreStartBackgroundRetriesTransientMaintenanceFailure(t *testing.T) {
	store := NewStoreFromDB(nil, nil)
	store.backgroundMaintenanceRetryBase = 5 * time.Millisecond
	store.scheduleServeMaintenance(serveBaseResult{usageBackfillPending: true})

	var attempts atomic.Int32
	done := make(chan struct{})
	store.backgroundMaintenanceFn = func(_ context.Context, _ *sql.DB, _ serveBaseResult) error {
		if attempts.Add(1) == 1 {
			return errors.New("temporary clickhouse hiccup")
		}
		return nil
	}
	store.backgroundWarmFn = func(context.Context) error {
		close(done)
		return nil
	}

	store.StartBackground(t.Context())
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "background maintenance did not retry and succeed")
	}
	store.stopBackground()

	assert.Equal(t, int32(2), attempts.Load())
	assert.False(t, store.usageBackfillPending.Load())
}

type chSchemaProbeDriver struct{}

type chSchemaProbeConn struct {
	state *chSchemaProbeState
}

type chSchemaProbeRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

type chSchemaProbeState struct {
	mu            sync.Mutex
	execs         []string
	columns       map[string]map[string]string
	metadata      map[string]string
	hasMessages   bool
	hasSessions   bool
	skipIndexes   map[string]map[string]string
	partitionKeys map[string]string
}

var (
	chSchemaProbeOnce     sync.Once
	chSchemaProbeStatesMu sync.Mutex
	chSchemaProbeStates   = map[string]*chSchemaProbeState{}
)

func newCHSchemaProbeDB(t *testing.T, state *chSchemaProbeState) *sql.DB {
	t.Helper()
	chSchemaProbeOnce.Do(func() {
		sql.Register("agentsview_ch_schema_probe", chSchemaProbeDriver{})
	})
	if state.columns == nil {
		state.columns = map[string]map[string]string{}
	}
	if state.metadata == nil {
		state.metadata = map[string]string{}
	}
	if state.skipIndexes == nil {
		state.skipIndexes = map[string]map[string]string{}
	}
	name := t.Name()
	chSchemaProbeStatesMu.Lock()
	chSchemaProbeStates[name] = state
	chSchemaProbeStatesMu.Unlock()
	t.Cleanup(func() {
		chSchemaProbeStatesMu.Lock()
		delete(chSchemaProbeStates, name)
		chSchemaProbeStatesMu.Unlock()
	})
	conn, err := sql.Open("agentsview_ch_schema_probe", name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (chSchemaProbeDriver) Open(name string) (driver.Conn, error) {
	chSchemaProbeStatesMu.Lock()
	state := chSchemaProbeStates[name]
	chSchemaProbeStatesMu.Unlock()
	return &chSchemaProbeConn{state: state}, nil
}

type chSchemaProbeTx struct{}

func (chSchemaProbeTx) Commit() error   { return nil }
func (chSchemaProbeTx) Rollback() error { return nil }

type chSchemaProbeStmt struct {
	conn  *chSchemaProbeConn
	query string
}

func (s *chSchemaProbeStmt) Close() error  { return nil }
func (s *chSchemaProbeStmt) NumInput() int { return -1 }

func (s *chSchemaProbeStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.conn.state.mu.Lock()
	s.conn.state.execs = append(s.conn.state.execs, s.query)
	s.conn.state.mu.Unlock()
	return driver.RowsAffected(0), nil
}

func (s *chSchemaProbeStmt) Query([]driver.Value) (driver.Rows, error) {
	return &chSchemaProbeRows{}, nil
}

func (c *chSchemaProbeConn) Prepare(query string) (driver.Stmt, error) {
	return &chSchemaProbeStmt{conn: c, query: query}, nil
}

func (c *chSchemaProbeConn) Close() error              { return nil }
func (c *chSchemaProbeConn) Begin() (driver.Tx, error) { return chSchemaProbeTx{}, nil }

func (c *chSchemaProbeConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.execs = append(c.state.execs, query)
	if name, ok := strings.CutPrefix(strings.TrimSpace(query), "DROP TABLE IF EXISTS "); ok {
		delete(c.state.columns, strings.Fields(name)[0])
	}
	c.state.mu.Unlock()
	return driver.RowsAffected(0), nil
}

func (c *chSchemaProbeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	lower := strings.ToLower(query)
	switch {
	case strings.Contains(lower, "from system.columns"):
		c.state.mu.Lock()
		var vals [][]driver.Value
		for table, cols := range c.state.columns {
			for colName, typ := range cols {
				vals = append(vals, []driver.Value{table, colName, typ, ""})
			}
		}
		c.state.mu.Unlock()
		return &chSchemaProbeRows{columns: []string{"table", "name", "type", "compression_codec"}, values: vals}, nil
	case strings.Contains(lower, "from system.data_skipping_indices"):
		var vals [][]driver.Value
		for table, idxs := range c.state.skipIndexes {
			for name, expr := range idxs {
				vals = append(vals, []driver.Value{table, name, expr})
			}
		}
		return &chSchemaProbeRows{columns: []string{"table", "name", "expr"}, values: vals}, nil
	case strings.Contains(lower, "from system.tables"):
		if strings.Contains(lower, "argmax(") {
			return &chSchemaProbeRows{
				columns: []string{"locks", "newest", "comment"},
				values:  [][]driver.Value{{int64(0), int64(0), ""}},
			}, nil
		}
		if strings.Contains(lower, "count()") {
			return &chSchemaProbeRows{columns: []string{"has"}, values: [][]driver.Value{{int64(0)}}}, nil
		}
		if strings.Contains(lower, "as_select") {
			return &chSchemaProbeRows{columns: []string{"as_select"}}, nil
		}
		if strings.Contains(lower, "partition_key") && !strings.Contains(lower, "sorting_key") {
			c.state.mu.Lock()
			var vals [][]driver.Value
			for name, key := range c.state.partitionKeys {
				vals = append(vals, []driver.Value{name, key})
			}
			c.state.mu.Unlock()
			return &chSchemaProbeRows{columns: []string{"name", "partition_key"}, values: vals}, nil
		}
		return &chSchemaProbeRows{columns: []string{"name", "engine", "sorting_key", "partition_key"}}, nil
	case strings.Contains(lower, "from system.projections"):
		return &chSchemaProbeRows{columns: []string{"name"}}, nil
	case strings.Contains(lower, "from sync_metadata"):
		if strings.Contains(lower, "max(push_version)") {
			return &chSchemaProbeRows{
				columns: []string{"max_ver"},
				values:  [][]driver.Value{{uint64(0)}},
			}, nil
		}
		var vals [][]driver.Value
		for k, v := range c.state.metadata {
			vals = append(vals, []driver.Value{k, v})
		}
		return &chSchemaProbeRows{columns: []string{"key", "value"}, values: vals}, nil
	case strings.Contains(lower, "from messages limit 1"):
		var v uint8
		if c.state.hasMessages {
			v = 1
		}
		return &chSchemaProbeRows{columns: []string{"has"}, values: [][]driver.Value{{int64(v)}}}, nil
	case strings.Contains(lower, "from sessions limit 1"):
		var v uint8
		if c.state.hasSessions {
			v = 1
		}
		return &chSchemaProbeRows{columns: []string{"has"}, values: [][]driver.Value{{int64(v)}}}, nil
	case strings.Contains(lower, "tounixtimestamp(now())") && strings.Contains(lower, "serveruuid"):
		return &chSchemaProbeRows{
			columns: []string{"t", "started", "server"},
			values:  [][]driver.Value{{int64(1700000100), int64(1700000000), "test-server-uuid"}},
		}, nil
	case strings.Contains(lower, "tounixtimestamp(now())"):
		return &chSchemaProbeRows{
			columns: []string{"t"},
			values:  [][]driver.Value{{int64(1700000100)}},
		}, nil
	case strings.Contains(lower, "from pricing_meta"):
		return &chSchemaProbeRows{columns: []string{"key", "value"}}, nil
	default:
		return &chSchemaProbeRows{columns: []string{"ok"}, values: [][]driver.Value{{int64(0)}}}, nil
	}
}

func (r *chSchemaProbeRows) Columns() []string { return r.columns }
func (r *chSchemaProbeRows) Close() error      { return nil }
func (r *chSchemaProbeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}

func fullMirrorColumns() map[string]map[string]string {
	cols := map[string]map[string]string{}
	for _, t := range mirrorTables {
		m := map[string]string{pushVersionCol: tVersion}
		for _, c := range t.columns {
			m[c.name] = c.typ
		}
		cols[t.name] = m
	}
	cols["usage_messages"] = map[string]string{
		"session_id":            "String",
		usageRecordedCostColumn: "Nullable(Int64)",
	}
	cols["terminal_event_snapshots"] = map[string]string{"session_id": "String"}
	return cols
}

func TestEnsureServeBaseSchemaOnSkipsHeavyMutationsAndMarksMaterialize(t *testing.T) {
	cols := fullMirrorColumns()
	// Simulate an existing snapshot table missing the two new materialized columns.
	cols[usageSessionSnapshotTable] = map[string]string{"id": "String"}
	state := &chSchemaProbeState{
		columns:     cols,
		hasMessages: true,
		hasSessions: true,
	}
	conn := newCHSchemaProbeDB(t, state)

	base, err := EnsureServeBaseSchemaOn(t.Context(), conn)
	require.NoError(t, err)

	assert.True(t, base.materializePreparesUsage)
	assert.True(t, base.materializeRecordedCosts)
	assert.True(t, base.usageBackfillPending)
	assert.True(t, base.terminalBackfillPending)

	state.mu.Lock()
	joined := strings.ToLower(strings.Join(state.execs, "\n"))
	state.mu.Unlock()

	assert.NotContains(t, joined, "materialize column", "base schema must not run MATERIALIZE COLUMN pre-listen")
	assert.NotContains(t, joined, "materialize index", "base schema must not run MATERIALIZE INDEX pre-listen")
	assert.NotContains(t, joined, "modify column", "base schema must not run LowCardinality MODIFY COLUMN pre-listen")
	assert.NotContains(t, joined, "exchange tables", "base schema must not rebuild snapshot tables pre-listen")
	assert.NotContains(t, joined, "insert into usage_messages", "base schema must not backfill usage_messages pre-listen")
	assert.NotContains(t, joined, "insert into terminal_event_snapshots", "base schema must not backfill terminal_event_snapshots pre-listen")
}

func TestCheckSchemaCompatAllowsDeferredBackfillsForWritableServe(t *testing.T) {
	state := &chSchemaProbeState{
		columns:  fullMirrorColumns(),
		metadata: map[string]string{}, // both backfill markers absent
	}
	conn := newCHSchemaProbeDB(t, state)

	// Read-only CheckSchemaCompat must still reject missing backfill markers.
	err := CheckSchemaCompat(t.Context(), conn)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backfill is incomplete")

	// Writable OpenServeStore allows startup to proceed so runServeMaintenanceOnWithHooks finishes them.
	require.NoError(t, checkSchemaCompatOptions(t.Context(), conn, true))
}

func TestEnsureServeBaseSchemaOnRepartitionsCacheTablesBeforeListen(t *testing.T) {
	state := &chSchemaProbeState{
		columns:       fullMirrorColumns(),
		metadata:      map[string]string{"usage_messages_backfill": "1", "terminal_event_snapshots_backfill": "1"},
		partitionKeys: map[string]string{"usage_price_contexts": ""},
	}
	conn := newCHSchemaProbeDB(t, state)

	_, err := EnsureServeBaseSchemaOn(t.Context(), conn)
	require.NoError(t, err)

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	state.mu.Unlock()

	dropIdx := -1
	createIdx := -1
	for i, q := range execs {
		lower := strings.ToLower(q)
		if dropIdx == -1 && strings.Contains(lower, "drop table if exists usage_price_contexts") {
			dropIdx = i
		}
		if strings.Contains(lower, "create table if not exists usage_price_contexts") &&
			strings.Contains(lower, "partition by pricing_digest") {
			createIdx = i
		}
	}
	require.NotEqual(t, -1, dropIdx, "EnsureServeBaseSchemaOn must drop unpartitioned cache tables pre-listen")
	require.NotEqual(t, -1, createIdx, "EnsureServeBaseSchemaOn must recreate dropped cache tables with partition key pre-listen")
	assert.Less(t, dropIdx, createIdx, "cache table must be recreated after drop before listen")
}

func TestRunServeMaintenanceOnRunsDeferredBackfillsWithoutDroppingCacheTables(t *testing.T) {
	state := &chSchemaProbeState{
		columns:       fullMirrorColumns(),
		metadata:      map[string]string{"dialogue_dedupe_v1": "1"},
		hasMessages:   true,
		hasSessions:   true,
		partitionKeys: map[string]string{"usage_price_contexts": ""},
	}
	conn := newCHSchemaProbeDB(t, state)

	var usageReady, terminalReady bool
	err := runServeMaintenanceOnWithHooks(t.Context(), conn, serveBaseResult{
		materializePreparesUsage: true,
		materializeRecordedCosts: true,
	}, func() { usageReady = true }, func() { terminalReady = true })
	require.NoError(t, err)
	assert.True(t, usageReady)
	assert.True(t, terminalReady)

	state.mu.Lock()
	joined := strings.ToLower(strings.Join(state.execs, "\n"))
	state.mu.Unlock()

	assert.NotContains(t, joined, "drop table if exists usage_price_contexts", "runServeMaintenanceOnWithHooks must not drop live price-cache tables after HTTP listen")
	assert.Contains(t, joined, "insert into usage_messages", "runServeMaintenanceOnWithHooks must finish missing usage_messages backfill")
	assert.Contains(t, joined, "insert into terminal_event_snapshots", "runServeMaintenanceOnWithHooks must finish missing terminal_event_snapshots backfill")
	assert.Contains(t, joined, "materialize column "+strings.ToLower(chSnapshotPreparesUsage))
	assert.Contains(t, joined, "materialize column "+strings.ToLower(usageRecordedCostsColumn))
}
