package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/storage"
)

type syncStateReaderStub struct {
	value string
	err   error
}

func (s syncStateReaderStub) GetSyncState(ctx context.Context,
	key string,
) (string, error) {
	return s.value, s.err
}

func (s syncStateReaderStub) SetSyncState(context.Context,
	string, string,
) error {
	return nil
}

func (s syncStateReaderStub) GetOrCreateSyncState(ctx context.Context,
	key, defaultValue string,
) (string, error) {
	if s.value != "" || s.err != nil {
		return s.value, s.err
	}
	return defaultValue, nil
}

type syncStateStoreStub struct {
	values      map[string]string
	createValue string
}

func (s *syncStateStoreStub) GetSyncState(ctx context.Context,
	key string,
) (string, error) {
	return s.values[key], nil
}

func (s *syncStateStoreStub) SetSyncState(ctx context.Context,
	key, value string,
) error {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[key] = value
	return nil
}

func (s *syncStateStoreStub) GetOrCreateSyncState(ctx context.Context,
	key, defaultValue string,
) (string, error) {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	if value := s.values[key]; value != "" {
		return value, nil
	}
	if s.createValue != "" {
		s.values[key] = s.createValue
		return s.createValue, nil
	}
	s.values[key] = defaultValue
	return defaultValue, nil
}

type pushAliasRoutingDriver struct{}

type pushAliasRoutingConn struct{}

type pushAliasRoutingTx struct{}

type pushAliasRoutingRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

var pushAliasRoutingRegisterOnce sync.Once

func newPushAliasRoutingDB(t *testing.T) *sql.DB {
	t.Helper()
	pushAliasRoutingRegisterOnce.Do(func() {
		sql.Register("agentsview_push_alias_routing", pushAliasRoutingDriver{})
	})

	pg, err := sql.Open("agentsview_push_alias_routing", t.Name())
	require.NoError(t, err, "open push-alias-routing db")
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func (pushAliasRoutingDriver) Open(string) (driver.Conn, error) {
	return &pushAliasRoutingConn{}, nil
}

func (c *pushAliasRoutingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not implemented")
}

func (c *pushAliasRoutingConn) Close() error { return nil }

func (c *pushAliasRoutingConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *pushAliasRoutingConn) BeginTx(
	context.Context, driver.TxOptions,
) (driver.Tx, error) {
	return pushAliasRoutingTx{}, nil
}

func (c *pushAliasRoutingConn) CheckNamedValue(
	*driver.NamedValue,
) error {
	return nil
}

func (c *pushAliasRoutingConn) ExecContext(
	_ context.Context, query string, _ []driver.NamedValue,
) (driver.Result, error) {
	normalized := strings.ToLower(query)
	switch {
	case strings.Contains(normalized, "insert into model_pricing"):
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "insert into sync_metadata"):
		return driver.RowsAffected(1), nil
	default:
		return driver.RowsAffected(1), nil
	}
}

func (c *pushAliasRoutingConn) QueryContext(
	_ context.Context, query string, _ []driver.NamedValue,
) (driver.Rows, error) {
	normalized := strings.ToLower(query)
	switch {
	case strings.Contains(normalized, "select version()"):
		return &pushAliasRoutingRows{
			columns: []string{"version"},
			values:  [][]driver.Value{{"PostgreSQL 18"}},
		}, nil
	case strings.Contains(normalized, "select coalesce(max(data_version), 0) from sessions"):
		return &pushAliasRoutingRows{
			columns: []string{"coalesce"},
			values:  [][]driver.Value{{0}},
		}, nil
	case strings.Contains(normalized, "select exists(select 1 from sync_metadata"),
		strings.Contains(normalized, "select exists (select 1 from sync_metadata"):
		return &pushAliasRoutingRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{false}},
		}, nil
	case strings.Contains(normalized, "from information_schema.tables"):
		return &pushAliasRoutingRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{1}},
		}, nil
	case strings.Contains(normalized, "select table_name, column_name, data_type"):
		return &pushAliasRoutingRows{
			columns: []string{"table_name", "column_name", "data_type"},
		}, nil
	case strings.Contains(normalized, "from information_schema.columns"):
		return &pushAliasRoutingRows{
			columns: []string{"wide"},
			values:  [][]driver.Value{{true}},
		}, nil
	case strings.Contains(normalized, "from pg_indexes"):
		return &pushAliasRoutingRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{1}},
		}, nil
	case strings.Contains(normalized, "from pg_index i"):
		return &pushAliasRoutingRows{
			columns: []string{"indisvalid"},
			values:  [][]driver.Value{{true}},
		}, nil
	case strings.Contains(normalized, "select exists ("):
		return &pushAliasRoutingRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{false}},
		}, nil
	case strings.Contains(normalized, "select value from sync_metadata where key = $1"):
		return &pushAliasRoutingRows{
			columns: []string{"value"},
		}, nil
	case strings.Contains(normalized, "limit 0"):
		return &pushAliasRoutingRows{
			columns: []string{"probe"},
		}, nil
	case strings.Contains(normalized, "select model_pattern, input_microdollars_per_mtok"):
		return &pushAliasRoutingRows{
			columns: []string{
				"model_pattern",
				"input_microdollars_per_mtok",
				"output_microdollars_per_mtok",
				"cache_creation_microdollars_per_mtok",
				"cache_read_microdollars_per_mtok",
				"updated_at",
			},
		}, nil
	case strings.Contains(normalized, "select id, false as scoped from excluded_sessions"):
		return &pushAliasRoutingRows{
			columns: []string{"id", "scoped"},
		}, nil
	default:
		return &pushAliasRoutingRows{
			columns: []string{"probe"},
		}, nil
	}
}

func (pushAliasRoutingTx) Commit() error { return nil }

func (pushAliasRoutingTx) Rollback() error { return nil }

func (r *pushAliasRoutingRows) Columns() []string { return r.columns }

func (r *pushAliasRoutingRows) Close() error { return nil }

func (r *pushAliasRoutingRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}

func TestPushMarkerIDReturnsInsertWinner(t *testing.T) {
	local, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err, "db.Open")
	defer local.Close()
	require.NoError(t, local.SetSyncState(t.Context(), pushMarkerIDStateKey, "winner-marker"))
	sync := &Sync{local: local}

	got, err := sync.pushMarkerID(t.Context())
	require.NoError(t, err, "pushMarkerID")
	assert.Equal(t, "winner-marker", got)
	stored, err := local.GetSyncState(t.Context(), pushMarkerIDStateKey)
	require.NoError(t, err, "GetSyncState")
	assert.Equal(t, "winner-marker", stored)
}

func TestPushMarkerIDUsesUnscopedStateAcrossNamedTargets(t *testing.T) {
	local, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err, "db.Open")
	defer local.Close()

	workSync := &Sync{
		local:     local,
		syncState: newScopedSyncStateStore(local, "work", true),
	}
	archiveSync := &Sync{
		local:     local,
		syncState: newScopedSyncStateStore(local, "archive", false),
	}

	workMarker, err := workSync.pushMarkerID(t.Context())
	require.NoError(t, err, "work pushMarkerID")
	archiveMarker, err := archiveSync.pushMarkerID(t.Context())
	require.NoError(t, err, "archive pushMarkerID")

	assert.Equal(t, workMarker, archiveMarker)

	stored, err := local.GetSyncState(t.Context(), pushMarkerIDStateKey)
	require.NoError(t, err, "GetSyncState")
	assert.Equal(t, workMarker, stored)

	for _, key := range []string{
		pushMarkerIDStateKey + ":work",
		pushMarkerIDStateKey + ":archive",
	} {
		value, err := local.GetSyncState(t.Context(), key)
		require.NoError(t, err, "GetSyncState %s", key)
		assert.Empty(t, value)
	}
}

func TestSessionAliasBackfillForcesOneFullPush(t *testing.T) {
	store := &syncStateStoreStub{}

	full, needed, err := applySessionAliasBackfillRequirement(
		t.Context(), store, false,
	)

	require.NoError(t, err)
	assert.True(t, full, "missing alias backfill marker should force full push")
	assert.True(t, needed)

	require.NoError(t, markSessionAliasBackfillDone(t.Context(), store))

	full, needed, err = applySessionAliasBackfillRequirement(
		t.Context(), store, false,
	)

	require.NoError(t, err)
	assert.False(t, full,
		"completed alias backfill should preserve incremental push")
	assert.False(t, needed)

	full, needed, err = applySessionAliasBackfillRequirement(
		t.Context(), store, true,
	)

	require.NoError(t, err)
	assert.True(t, full, "explicit full push should stay full")
	assert.False(t, needed)
}

func TestTranscriptRevisionBackfillForcesOneFullPush(t *testing.T) {
	store := &syncStateStoreStub{}

	full, needed, err := applyBackfillRequirement(
		t.Context(), store, transcriptRevisionBackfillStateKey, false,
	)
	require.NoError(t, err)
	assert.True(t, full)
	assert.True(t, needed)

	require.NoError(t, markBackfillDone(t.Context(), store, transcriptRevisionBackfillStateKey))
	full, needed, err = applyBackfillRequirement(
		t.Context(), store, transcriptRevisionBackfillStateKey, false,
	)
	require.NoError(t, err)
	assert.False(t, full)
	assert.False(t, needed)
}

func TestTimestampNormalizationBackfillForcesOneFullPush(t *testing.T) {
	store := &syncStateStoreStub{}

	full, needed, err := applyTimestampNormalizationBackfillRequirement(t.Context(),
		store, false,
	)
	require.NoError(t, err)
	assert.True(t, full)
	assert.True(t, needed)

	require.NoError(t, completeTimestampNormalizationBackfill(
		t.Context(), store, needed, storage.PushResult{},
	))
	full, needed, err = applyTimestampNormalizationBackfillRequirement(
		t.Context(), store, false,
	)
	require.NoError(t, err)
	assert.False(t, full)
	assert.False(t, needed)
}

func TestTimestampNormalizationBackfillRetriesAfterPushErrors(t *testing.T) {
	store := &syncStateStoreStub{}

	require.NoError(t, completeTimestampNormalizationBackfill(t.Context(),
		store, true, storage.PushResult{Errors: 1},
	))
	assert.Empty(t, store.values[timestampNormalizationBackfillStateKey])
}

func TestCompleteSessionAliasBackfillMarksDoneUnlessErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  storage.PushResult
		want string
	}{
		{name: "clean", want: "1"},
		{name: "errors", res: storage.PushResult{Errors: 1}},
		// Skipped ownership conflicts are other machines' sessions this host
		// can never push; they must not block the one-time backfill marker,
		// or a shared hub can never leave the forced-full-push state.
		{name: "skipped conflicts", res: storage.PushResult{SkippedConflicts: 1}, want: "1"},
		{
			name: "errors with skipped conflicts",
			res:  storage.PushResult{Errors: 1, SkippedConflicts: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &syncStateStoreStub{}

			err := completeSessionAliasBackfill(t.Context(),
				store, true, tc.res,
			)

			require.NoError(t, err)
			assert.Equal(t, tc.want,
				store.values[sessionAliasBackfillStateKey])
		})
	}
}

func TestSessionAliasBackfillRequirementUsesSyncAliasStateAcrossFilters(t *testing.T) {
	filterScopeA := pushSyncStateScope(
		"work",
		[]string{"alpha"},
		nil,
	)
	filterScopeB := pushSyncStateScope(
		"work",
		[]string{"beta"},
		nil,
	)

	store := &syncStateStoreStub{}
	syncA := &Sync{
		syncState:          newScopedSyncStateStore(store, filterScopeA, false),
		aliasBackfillState: newScopedSyncStateStore(store, "work", false),
	}
	syncB := &Sync{
		syncState:          newScopedSyncStateStore(store, filterScopeB, false),
		aliasBackfillState: newScopedSyncStateStore(store, "work", false),
	}

	full, needed, err := applySessionAliasBackfillRequirement(t.Context(),
		syncA.aliasBackfillSyncStateOrDefault(), false,
	)
	require.NoError(t, err)
	assert.True(t, full)
	assert.True(t, needed)

	require.NoError(t, completeSessionAliasBackfill(t.Context(),
		syncA.aliasBackfillSyncStateOrDefault(),
		true,
		storage.PushResult{},
	))

	full, needed, err = applySessionAliasBackfillRequirement(t.Context(),
		syncB.aliasBackfillSyncStateOrDefault(), false,
	)
	require.NoError(t, err)
	assert.False(t, full, "head behavior: target scope keeps marker across filters")
	assert.False(t, needed, "head behavior: marker should not re-arm full push")
	assert.Empty(t, store.values[sessionAliasBackfillStateKey+":"+filterScopeA])
	assert.Empty(t, store.values[sessionAliasBackfillStateKey+":"+filterScopeB])
	assert.Equal(t, "1", store.values[sessionAliasBackfillStateKey+":work"])
}

func TestPushUsesTargetScopedAliasBackfillStateAcrossFilters(t *testing.T) {
	filterScopeA := pushSyncStateScope("work", []string{"alpha"}, nil)
	filterScopeB := pushSyncStateScope("work", []string{"beta"}, nil)
	local := testDB(t)
	pg := newPushAliasRoutingDB(t)
	ctx := t.Context()

	syncA := &Sync{
		pg:                 pg,
		local:              local,
		syncState:          newScopedSyncStateStore(local, filterScopeA, false),
		aliasBackfillState: newScopedSyncStateStore(local, "work", false),
		machine:            "push-machine",
		schema:             "agentsview",
		targetFingerprint:  "target-fp",
		syncStateTarget:    filterScopeA,
		projects:           []string{"alpha"},
		schemaDone:         true,
	}
	syncB := &Sync{
		pg:                 pg,
		local:              local,
		syncState:          newScopedSyncStateStore(local, filterScopeB, false),
		aliasBackfillState: newScopedSyncStateStore(local, "work", false),
		machine:            "push-machine",
		schema:             "agentsview",
		targetFingerprint:  "target-fp",
		syncStateTarget:    filterScopeB,
		projects:           []string{"beta"},
		schemaDone:         true,
	}

	_, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)

	targetMarker, err := local.GetSyncState(ctx,
		sessionAliasBackfillStateKey+":work",
	)
	require.NoError(t, err)
	assert.Equal(t, "1", targetMarker)

	filterMarkerB, err := local.GetSyncState(ctx,
		sessionAliasBackfillStateKey+":"+filterScopeB,
	)
	require.NoError(t, err)
	assert.Empty(t, filterMarkerB)

	filteredLastPushA, err := local.GetSyncState(ctx, "last_push_at:"+filterScopeA)
	require.NoError(t, err)
	assert.NotEmpty(t, filteredLastPushA)

	filteredLastPushB, err := local.GetSyncState(ctx, "last_push_at:"+filterScopeB)
	require.NoError(t, err)
	assert.NotEmpty(t, filteredLastPushB)

	unscopedLastPush, err := local.GetSyncState(ctx, "last_push_at:work")
	require.NoError(t, err)
	assert.Empty(t, unscopedLastPush)
}

func TestSessionAliasBackfillStateFallsBackToEffectiveScope(t *testing.T) {
	store := &syncStateStoreStub{}
	scope := pushSyncStateScope("work", []string{"alpha"}, nil)
	syncer := &Sync{
		syncState: newScopedSyncStateStore(store, scope, false),
	}

	require.NoError(t, markSessionAliasBackfillDone(t.Context(),
		syncer.aliasBackfillSyncStateOrDefault(),
	))
	assert.Equal(t, "1", store.values[sessionAliasBackfillStateKey+":"+scope])
}

func TestSessionAliasBackfillKeysStayFilteredForPushState(t *testing.T) {
	filterScopeA := pushSyncStateScope("work", []string{"alpha"}, nil)
	filterScopeB := pushSyncStateScope("work", []string{"beta"}, nil)
	store := &syncStateStoreStub{}
	syncA := &Sync{
		syncState:          newScopedSyncStateStore(store, filterScopeA, false),
		aliasBackfillState: newScopedSyncStateStore(store, "work", false),
	}

	require.NoError(t, syncA.effectiveSyncState().SetSyncState(t.Context(),
		"last_push_at", "2026-03-11T12:00:00.000Z",
	))
	require.NoError(t, syncA.effectiveSyncState().SetSyncState(t.Context(),
		lastPushBoundaryStateKey, `{"cutoff":"2026-03-11T12:00:00.000Z"}`,
	))
	require.NoError(t, syncA.effectiveSyncState().SetSyncState(t.Context(),
		lastPushTargetFingerprintKey, "fp-1",
	))
	require.NoError(t, markSessionAliasBackfillDone(t.Context(),
		syncA.aliasBackfillSyncStateOrDefault(),
	))

	assert.Equal(t,
		"2026-03-11T12:00:00.000Z",
		store.values["last_push_at:"+filterScopeA],
	)
	assert.Equal(
		t,
		`{"cutoff":"2026-03-11T12:00:00.000Z"}`,
		store.values[lastPushBoundaryStateKey+":"+filterScopeA],
	)
	assert.Equal(t,
		"fp-1",
		store.values[lastPushTargetFingerprintKey+":"+filterScopeA],
	)
	assert.Empty(t, store.values["last_push_at:"+filterScopeB])
	assert.Empty(t, store.values[lastPushBoundaryStateKey+":"+filterScopeB])
	assert.Empty(t, store.values[lastPushTargetFingerprintKey+":"+filterScopeB])
	assert.Empty(t, store.values[sessionAliasBackfillStateKey+":"+filterScopeA])
	assert.Empty(t, store.values[sessionAliasBackfillStateKey+":"+filterScopeB])
	assert.Equal(t,
		"1",
		store.values[sessionAliasBackfillStateKey+":work"],
	)
	assert.Empty(t, store.values["last_push_at:work"])
}

func TestReadPushBoundaryStateValidity(t *testing.T) {
	const cutoff = "2026-03-11T12:34:56.123Z"

	tests := []struct {
		name      string
		raw       string
		wantValid bool
		wantLen   int
	}{
		{
			name:      "missing state",
			raw:       "",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "bare map without cutoff",
			raw:       `{"sess-001":"fingerprint"}`,
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "malformed payload",
			raw:       `{`,
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "stale cutoff",
			raw:       `{"cutoff":"2026-03-11T12:34:56.122Z","fingerprints":{"sess-001":"fingerprint"}}`,
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "matching cutoff",
			raw:       `{"cutoff":"2026-03-11T12:34:56.123Z","fingerprints":{"sess-001":"fingerprint"}}`,
			wantValid: true,
			wantLen:   1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, got, valid, err := readBoundaryAndFingerprints(t.Context(),
				syncStateReaderStub{value: tc.raw},
				cutoff,
			)
			require.NoError(t, err)
			require.Equal(t, tc.wantValid, valid)
			require.Len(t, got, tc.wantLen)
		})
	}
}

func TestPGExcludedSessionIDsQueryUsesBoundedArrayParameters(t *testing.T) {
	query, args := pgExcludedSessionIDsQuery(slices.Values([]db.Session{
		{ID: "sess-001", Agent: "codex", Machine: "local"},
		{ID: "sess-002", Agent: "traex", Machine: "other-machine"},
	}), "marker", "push-machine", []string{"old-machine"})

	assert.Contains(t, query, "id = ANY($1)")
	require.Len(t, args, 5)
	assert.Equal(t, []string{"sess-001", "sess-002"}, args[0])
	assert.Equal(t, []string{"codex", "traex"}, args[1])
	assert.Equal(t, []string{"push-machine", "other-machine"}, args[2])
	assert.Equal(t, "marker", args[3])
	assert.Equal(t, []string{"old-machine"}, args[4])
}

func TestDeletePGExcludedSessionRowsUsesSingleArrayParameter(t *testing.T) {
	t.Run("deletes sessions then clears commit_links in separate statements", func(t *testing.T) {
		var gotQueries []string
		var gotArgs [][]any
		queryer := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			gotQueries = append(gotQueries, query)
			var rowArgs []any
			for _, a := range args {
				rowArgs = append(rowArgs, a.Value)
			}
			gotArgs = append(gotArgs, rowArgs)
			if strings.Contains(query, "DELETE FROM sessions") {
				return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{"sess-001"}}}, nil
			}
			return &staticDriverRows{}, nil
		})

		deleted, err := deletePGExcludedSessionRows(
			t.Context(), queryer,
			[]string{"sess-001", "sess-002", "sess-003"},
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"sess-001"}, deleted)
		require.Len(t, gotQueries, 2)
		assert.NotContains(t, gotQueries[0], "WITH", "CockroachDB rejects columnless data-modifying CTEs")
		assert.Contains(t, gotQueries[0], "DELETE FROM sessions WHERE id = ANY($1) RETURNING id")
		assert.Equal(t, []any{[]string{"sess-001", "sess-002", "sess-003"}}, gotArgs[0])
		assert.Contains(t, gotQueries[1], "DELETE FROM commit_links WHERE NOT retained AND session_id = ANY($1)")
		assert.Equal(t, []any{[]string{"sess-001"}}, gotArgs[1])
	})

	t.Run("skips commit_links delete when no sessions deleted", func(t *testing.T) {
		var gotQueries []string
		queryer := openScriptedPGDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			gotQueries = append(gotQueries, query)
			return &staticDriverRows{cols: []string{"id"}}, nil
		})

		deleted, err := deletePGExcludedSessionRows(t.Context(), queryer, []string{"sess-001"})
		require.NoError(t, err)
		assert.Empty(t, deleted)
		require.Len(t, gotQueries, 1)
		assert.Contains(t, gotQueries[0], "DELETE FROM sessions")
	})

	t.Run("scoped excluded delete also uses two statements for CockroachDB compatibility", func(t *testing.T) {
		var gotQueries []string
		var gotArgs [][]any
		queryer := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			gotQueries = append(gotQueries, query)
			var rowArgs []any
			for _, a := range args {
				rowArgs = append(rowArgs, a.Value)
			}
			gotArgs = append(gotArgs, rowArgs)
			if strings.Contains(query, "DELETE FROM sessions") {
				return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{"codex:page-1"}}}, nil
			}
			return &staticDriverRows{}, nil
		})

		deleted, err := deletePGScopedExcludedSessionRows(t.Context(), queryer, []string{"codex:page-1"})
		require.NoError(t, err)
		assert.Equal(t, []string{"codex:page-1"}, deleted)
		require.Len(t, gotQueries, 2)
		assert.NotContains(t, gotQueries[0], "WITH")
		assert.Contains(t, gotQueries[0], "DELETE FROM sessions")
		assert.Contains(t, gotQueries[1], "DELETE FROM commit_links WHERE NOT retained AND session_id = ANY($1)")
		assert.Equal(t, []any{[]string{"codex:page-1"}}, gotArgs[1])
	})
}

func TestReconcilePushedSessionTrashToggles_IncludesLocallyLiveInheritingRemoteTrash(t *testing.T) {
	var reconciledIDs []string
	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT id FROM sessions WHERE id = ANY($1) AND deleted_at IS NOT NULL"):
			// Locally live page inherited remote parent trash during writePGSession.
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{"codex:page-1"}}}, nil
		case strings.Contains(query, "to_regclass('friction_digests') IS NOT NULL") && strings.Contains(query, "version()"):
			return &staticDriverRows{cols: []string{"h", "s", "c"}, rows: [][]driver.Value{{true, true, false}}}, nil
		case strings.Contains(query, "to_regclass('insights') IS NOT NULL") && !strings.Contains(query, "friction_digests"):
			return &staticDriverRows{cols: []string{"h", "s", "d"}, rows: [][]driver.Value{{true, true, true}}}, nil
		case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL") && strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"h", "s"}, rows: [][]driver.Value{{true, true}}}, nil
		case strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		case strings.Contains(query, "WHERE s.friction_rules_version = ''"):
			return &staticDriverRows{cols: []string{"id", "ag", "m", "p", "rt", "cp", "mc"}}, nil
		case strings.Contains(query, "pg_advisory_xact_lock"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
		case strings.Contains(query, "SELECT DISTINCT subject_id, date"):
			if len(args) > 0 {
				if ids, ok := args[0].Value.([]string); ok {
					reconciledIDs = append(reconciledIDs, ids...)
				}
			}
			return &staticDriverRows{cols: []string{"sid", "date"}}, nil
		case strings.Contains(query, "SELECT s.id, COALESCE(s.ended_at, s.started_at)"):
			return &staticDriverRows{cols: []string{"id", "ts", "has"}}, nil
		case strings.Contains(query, "SELECT id, COALESCE(ended_at, started_at)"):
			return &staticDriverRows{cols: []string{"id", "ts"}}, nil
		case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
			return &staticDriverRows{cols: []string{"date"}}, nil
		case strings.Contains(query, "SELECT fingerprint, last_seen_date"):
			return &staticDriverRows{cols: []string{"fp", "d"}}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// Session was locally live (DeletedAt == nil) and previously live in PG (priorTrashed empty),
	// yet became trashed in PG after inheriting its parent's remote trash scope.
	err = reconcilePushedSessionTrashTogglesTx(t.Context(), tx, map[string]bool{}, []db.Session{
		{ID: "codex:page-1", DeletedAt: nil},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"codex:page-1"}, reconciledIDs)
}

func TestReconcilePushedSessionTrashToggles_PreservesSeatPatterns(t *testing.T) {
	seatPatterns, err := friction.CompileSeatPatterns([]string{"/work/{seat}/"})
	require.NoError(t, err)

	oldSnap, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 0,
	})
	require.NoError(t, err)

	var updatedSnap string
	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT id FROM sessions WHERE id = ANY($1) AND deleted_at IS NOT NULL"):
			// Session was previously trashed, now live in PG (restored).
			return &staticDriverRows{cols: []string{"id"}}, nil
		case strings.Contains(query, "to_regclass('friction_digests') IS NOT NULL") && strings.Contains(query, "version()"):
			return &staticDriverRows{cols: []string{"h", "s", "c"}, rows: [][]driver.Value{{true, true, false}}}, nil
		case strings.Contains(query, "to_regclass('insights') IS NOT NULL") && !strings.Contains(query, "friction_digests"):
			return &staticDriverRows{cols: []string{"h", "s", "d"}, rows: [][]driver.Value{{true, true, true}}}, nil
		case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL") && strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"h", "s"}, rows: [][]driver.Value{{true, true}}}, nil
		case strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		case strings.Contains(query, "WHERE s.friction_rules_version = ''"):
			return &staticDriverRows{cols: []string{"id", "ag", "m", "p", "rt", "cp", "mc"}}, nil
		case strings.Contains(query, "pg_advisory_xact_lock"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
		case strings.Contains(query, "SELECT DISTINCT subject_id, date"):
			return &staticDriverRows{cols: []string{"sid", "date"}, rows: [][]driver.Value{{"s-seat", "2026-09-15"}}}, nil
		case strings.Contains(query, "SELECT s.id, COALESCE(s.ended_at, s.started_at)"):
			return &staticDriverRows{cols: []string{"id", "ts", "has"}}, nil
		case strings.Contains(query, "SELECT id, COALESCE(ended_at, started_at)"):
			return &staticDriverRows{cols: []string{"id", "ts"}}, nil
		case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
			return &staticDriverRows{cols: []string{"date"}}, nil
		case strings.Contains(query, "SELECT fingerprint, last_seen_date"):
			return &staticDriverRows{cols: []string{"fp", "d"}}, nil
		case strings.Contains(query, "FROM friction_digests") && strings.Contains(query, "FOR UPDATE"):
			return &staticDriverRows{
				cols: []string{"snap", "rev"},
				rows: [][]driver.Value{{string(oldSnap), int64(1)}},
			}, nil
		case strings.Contains(query, "to_regclass('sync_metadata')"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{false}}}, nil
		case strings.Contains(query, "SELECT key, value FROM sync_metadata"):
			return &staticDriverRows{cols: []string{"k", "v"}}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds"):
			return &staticDriverRows{
				cols: []string{"id", "m", "fp", "ag", "sub"},
				rows: [][]driver.Value{{"s-seat", "machine-a", "/work/alpha/s-seat.jsonl", "claude", false}},
			}, nil
		case strings.Contains(query, "FROM friction_findings"):
			return &staticDriverRows{
				cols: []string{"id", "sid", "kind", "det", "ord", "ci", "tn", "lbl", "txt", "ev", "title", "fp", "occ", "seq"},
				rows: [][]driver.Value{{
					int64(1), "s-seat", "correction", "correction", int64(1), nil, "", "", "fix seat label", "",
					"[friction/correction] s-seat: fix seat label", "",
					nil, int64(0),
				}},
			}, nil
		case strings.Contains(query, "UPDATE friction_digests"):
			if len(args) > 1 {
				if s, ok := args[1].Value.(string); ok {
					updatedSnap = s
				}
			}
			return &staticDriverRows{cols: []string{"ok"}}, nil
		case strings.Contains(query, "SELECT date, snapshot_json") && strings.Contains(query, "FROM friction_digests"):
			return &staticDriverRows{cols: []string{"d", "s"}, rows: [][]driver.Value{{"2026-09-15", updatedSnap}}}, nil
		case strings.Contains(query, "SELECT id FROM sessions WHERE deleted_at IS NULL"):
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{"s-seat"}}}, nil
		case strings.Contains(query, "SELECT fingerprint, first_seen_date, last_seen_date"):
			return &staticDriverRows{cols: []string{"fp", "first", "last"}}, nil
		case strings.Contains(query, "DELETE FROM friction_patterns") ||
			strings.Contains(query, "INSERT INTO friction_patterns") ||
			strings.Contains(query, "DELETE FROM friction_filing_state") ||
			strings.Contains(query, "DELETE FROM friction_digest_skipped_sessions") ||
			strings.Contains(query, "INSERT INTO friction_digest_skipped_sessions") ||
			strings.Contains(query, "DELETE FROM insights"):
			return &staticDriverRows{cols: []string{"ok"}}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	err = reconcilePushedSessionTrashTogglesTx(t.Context(), tx, map[string]bool{"s-seat": true}, []db.Session{
		{ID: "s-seat", DeletedAt: nil},
	}, seatPatterns)
	require.NoError(t, err)
	require.NotEmpty(t, updatedSnap)
	rebuilt, err := friction.DecodeStoredSnapshot([]byte(updatedSnap))
	require.NoError(t, err)
	require.Len(t, rebuilt.Signals, 1)
	assert.Equal(t, "alpha", rebuilt.Signals[0].Dims.Seat, "PG push restore must preserve configured seat_patterns")
}

func TestPushSessionRechecksExclusionAfterSuccessfulUpsert(t *testing.T) {
	state := &pushSessionProbeState{
		existingExcluded: map[string]bool{
			"sess-race": true,
		},
	}
	pg := newPushSessionProbeDB(t, state)
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err, "BeginTx")

	syncer := &Sync{machine: "push-machine", local: dbtest.OpenTestDB(t)}
	err = syncer.pushSession(
		t.Context(), tx,
		db.Session{
			ID:        "sess-race",
			Project:   "proj",
			Machine:   "push-machine",
			Agent:     "claude",
			CreatedAt: "2026-01-01T00:00:00Z",
		},
		"marker", nil,
	)

	require.ErrorIs(t, err, errSessionExcluded)
	assert.Equal(t, 1, state.upserts)
	assert.Equal(t, 1, state.exclusionChecks)
	assert.True(t, state.deletedExcluded,
		"excluded row should be deleted after the tombstone is observed")
	require.NoError(t, tx.Rollback(), "Rollback")
}

func TestPushSessionRejectsInvalidTimestamps(t *testing.T) {
	t.Parallel()
	bad := "not-a-timestamp"
	tests := []struct {
		name  string
		field string
		set   func(*db.Session)
	}{
		{
			name: "created_at", field: "created_at",
			set: func(s *db.Session) { s.CreatedAt = bad },
		},
		{
			name: "started_at", field: "started_at",
			set: func(s *db.Session) { s.StartedAt = &bad },
		},
		{
			name: "ended_at", field: "ended_at",
			set: func(s *db.Session) { s.EndedAt = &bad },
		},
		{
			name: "deleted_at", field: "deleted_at",
			set: func(s *db.Session) { s.DeletedAt = &bad },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := &pushSessionProbeState{}
			pg := newPushSessionProbeDB(t, state)
			tx, err := pg.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback() })

			sess := db.Session{
				ID: "invalid-time", Project: "project", Machine: "machine",
				Agent: "claude", CreatedAt: "2026-01-01T00:00:00Z",
			}
			tt.set(&sess)
			err = (&Sync{machine: "machine", local: dbtest.OpenTestDB(t)}).pushSession(
				t.Context(), tx, sess, "marker", nil,
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.field)
			assert.Zero(t, state.upserts)
		})
	}
}

func TestPushSessionCarriesDeletionCauseInStableParameterOrder(t *testing.T) {
	state := &pushSessionProbeState{}
	pg := newPushSessionProbeDB(t, state)
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	deletedAt := "2026-07-14T12:34:56Z"
	cause := "source_missing"

	err = (&Sync{machine: "push-machine", local: dbtest.OpenTestDB(t)}).pushSession(
		t.Context(), tx,
		db.Session{
			ID: "session", Project: "project", Machine: "push-machine",
			Agent: "claude", CreatedAt: "2026-01-01T00:00:00Z",
			DeletedAt: &deletedAt, DeletionCause: &cause,
		},
		"marker", nil,
	)
	require.NoError(t, err)
	assert.IsType(t, time.Time{}, state.upsertArgs[12].Value)
	assert.IsType(t, time.Time{}, state.upsertArgs[13].Value)
	assert.Equal(t, cause, state.upsertArgs[14].Value)
	// session_kind sits between entrypoint and the archive-provenance
	// parameters; it is empty when the session carries no kind marker.
	assert.Empty(t, state.upsertArgs[63].Value)
	assert.Equal(t, false, state.upsertArgs[67].Value)
	assert.Equal(t, "[]", state.upsertArgs[68].Value)

	query := strings.ToLower(strings.Join(strings.Fields(state.upsertQuery), " "))
	assert.Contains(t, query,
		"deleted_at, source_deleted_at, deletion_cause")
	assert.Contains(t, query,
		"when sessions.deleted_at is distinct from sessions.source_deleted_at then sessions.deletion_cause else excluded.deletion_cause")
	assert.Contains(t, query,
		"sessions.deletion_cause is distinct from excluded.deletion_cause")
	require.NoError(t, tx.Rollback())
}

func TestSessionPushFingerprintIncludesDeletionCause(t *testing.T) {
	base := db.Session{ID: "session", Machine: "machine"}
	withCause := base
	cause := "source_missing"
	withCause.DeletionCause = &cause

	assert.NotEqual(t,
		sessionPushFingerprint(base, base.Machine, "", "", "", ""),
		sessionPushFingerprint(withCause, withCause.Machine, "", "", "", ""),
	)
}

func TestPushSessionStoresVibeFallbackAlias(t *testing.T) {
	state := &pushSessionProbeState{aliases: map[string]string{}}
	pg := newPushSessionProbeDB(t, state)
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err, "BeginTx")

	sessionDir := filepath.Join(
		t.TempDir(),
		"session_20260616_083518_abc123",
	)
	filePath := filepath.Join(sessionDir, "messages.jsonl")
	syncer := &Sync{machine: "push-machine", local: dbtest.OpenTestDB(t)}
	err = syncer.pushSession(
		t.Context(), tx,
		db.Session{
			ID:        "vibe:canonical-uuid",
			Project:   "proj",
			Machine:   "push-machine",
			Agent:     "vibe",
			CreatedAt: "2026-01-01T00:00:00Z",
			FilePath:  &filePath,
		},
		"marker", nil,
	)

	require.NoError(t, err, "pushSession")
	assert.Equal(t,
		"vibe:session_20260616_083518_abc123",
		state.aliases["vibe:canonical-uuid"],
	)
	require.NoError(t, tx.Rollback(), "Rollback")
}

func TestPushSessionExcludesVibeFallbackAliasWhenCanonicalExcluded(t *testing.T) {
	state := &pushSessionProbeState{
		existingExcluded: map[string]bool{
			"vibe:canonical-deleted": true,
		},
		excludedIDs: map[string]bool{},
	}
	pg := newPushSessionProbeDB(t, state)
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err, "BeginTx")

	sessionDir := filepath.Join(
		t.TempDir(),
		"session_20260616_083518_def456",
	)
	filePath := filepath.Join(sessionDir, "messages.jsonl")
	syncer := &Sync{machine: "push-machine", local: dbtest.OpenTestDB(t)}
	err = syncer.pushSession(
		t.Context(), tx,
		db.Session{
			ID:        "vibe:canonical-deleted",
			Project:   "proj",
			Machine:   "push-machine",
			Agent:     "vibe",
			CreatedAt: "2026-01-01T00:00:00Z",
			FilePath:  &filePath,
		},
		"marker", nil,
	)

	require.ErrorIs(t, err, errSessionExcluded)
	assert.True(t,
		state.excludedIDs["vibe:session_20260616_083518_def456"],
		"excluded canonical Vibe pushes should tombstone the fallback alias",
	)
	require.NoError(t, tx.Rollback(), "Rollback")
}

func TestPushSessionSkipsVibeCanonicalWhenFallbackAliasExcluded(t *testing.T) {
	state := &pushSessionProbeState{
		existingExcluded: map[string]bool{
			"vibe:session_20260616_083518_ghi789": true,
		},
		excludedIDs: map[string]bool{},
	}
	pg := newPushSessionProbeDB(t, state)
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err, "BeginTx")

	sessionDir := filepath.Join(
		t.TempDir(),
		"session_20260616_083518_ghi789",
	)
	filePath := filepath.Join(sessionDir, "messages.jsonl")
	syncer := &Sync{machine: "push-machine", local: dbtest.OpenTestDB(t)}
	err = syncer.pushSession(
		t.Context(), tx,
		db.Session{
			ID:        "vibe:canonical-active",
			Project:   "proj",
			Machine:   "push-machine",
			Agent:     "vibe",
			CreatedAt: "2026-01-01T00:00:00Z",
			FilePath:  &filePath,
		},
		"marker", nil,
	)

	require.ErrorIs(t, err, errSessionExcluded)
	assert.True(t, state.excludedIDs["vibe:canonical-active"])
	assert.True(t, state.excludedIDs["vibe:session_20260616_083518_ghi789"])
	assert.True(t, state.deletedExcluded,
		"all excluded aliases should be purged from PG sessions")
	require.NoError(t, tx.Rollback(), "Rollback")
}

func TestPurgePGExcludedPushSessionsChecksDerivedAliases(t *testing.T) {
	state := &pushSessionProbeState{
		existingExcluded: map[string]bool{
			"vibe:session_20260616_083518_jkl012": true,
		},
		excludedIDs: map[string]bool{},
	}
	pg := newPushSessionProbeDB(t, state)

	sessionDir := filepath.Join(
		t.TempDir(),
		"session_20260616_083518_jkl012",
	)
	filePath := filepath.Join(sessionDir, "messages.jsonl")
	sessionByID := map[string]db.Session{
		"vibe:canonical-unchanged": {
			ID:        "vibe:canonical-unchanged",
			Project:   "proj",
			Machine:   "push-machine",
			Agent:     "vibe",
			CreatedAt: "2026-01-01T00:00:00Z",
			FilePath:  &filePath,
		},
	}

	err := purgePGExcludedPushSessions(
		t.Context(), pg, sessionByID, "marker", "push-machine", nil,
	)

	require.NoError(t, err, "purgePGExcludedPushSessions")
	assert.Empty(t, sessionByID)
	assert.True(t, state.excludedIDs["vibe:canonical-unchanged"])
	assert.True(t, state.excludedIDs["vibe:session_20260616_083518_jkl012"])
	assert.True(t, state.deletedExcluded,
		"all excluded aliases should be purged before fingerprint pruning")
	assert.Equal(t, 1, state.exclusionChecks)
	assert.Equal(t, 0, state.upserts)
}

type pushSessionProbeDriver struct{}

type pushSessionProbeConn struct {
	state *pushSessionProbeState
}

type pushSessionProbeTx struct{}

type pushSessionProbeRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

type pushSessionProbeState struct {
	mu                  sync.Mutex
	excludedAfterUpsert bool
	upserts             int
	exclusionChecks     int
	deletedExcluded     bool
	aliases             map[string]string
	excludedIDs         map[string]bool
	existingExcluded    map[string]bool
	upsertQuery         string
	upsertArgs          []driver.NamedValue
}

var (
	pushSessionProbeRegisterOnce sync.Once
	pushSessionProbeStatesMu     sync.Mutex
	pushSessionProbeStates       = map[string]*pushSessionProbeState{}
)

func newPushSessionProbeDB(
	t *testing.T, state *pushSessionProbeState,
) *sql.DB {
	t.Helper()
	pushSessionProbeRegisterOnce.Do(func() {
		sql.Register("agentsview_push_session_probe", pushSessionProbeDriver{})
	})
	name := t.Name()
	pushSessionProbeStatesMu.Lock()
	pushSessionProbeStates[name] = state
	pushSessionProbeStatesMu.Unlock()
	t.Cleanup(func() {
		pushSessionProbeStatesMu.Lock()
		delete(pushSessionProbeStates, name)
		pushSessionProbeStatesMu.Unlock()
	})

	pg, err := sql.Open("agentsview_push_session_probe", name)
	require.NoError(t, err, "open push-session probe db")
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func (pushSessionProbeDriver) Open(name string) (driver.Conn, error) {
	pushSessionProbeStatesMu.Lock()
	state := pushSessionProbeStates[name]
	pushSessionProbeStatesMu.Unlock()
	return &pushSessionProbeConn{state: state}, nil
}

func (c *pushSessionProbeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not implemented")
}

func (c *pushSessionProbeConn) Close() error { return nil }

func (c *pushSessionProbeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *pushSessionProbeConn) BeginTx(
	context.Context, driver.TxOptions,
) (driver.Tx, error) {
	return pushSessionProbeTx{}, nil
}

func (c *pushSessionProbeConn) CheckNamedValue(
	*driver.NamedValue,
) error {
	return nil
}

func (c *pushSessionProbeConn) ExecContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Result, error) {
	normalized := strings.ToLower(query)
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	switch {
	case strings.Contains(normalized, "insert into sessions"):
		c.state.upserts++
		c.state.upsertQuery = query
		c.state.upsertArgs = append([]driver.NamedValue(nil), args...)
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "delete from sessions") &&
		strings.Contains(normalized, "id = any($1)"):
		c.state.deletedExcluded = true
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "delete from commit_links") &&
		strings.Contains(normalized, "session_id = any($1)"):
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "delete from session_aliases"):
		if c.state.aliases != nil && len(args) > 0 {
			if sessionID, ok := args[0].Value.(string); ok {
				delete(c.state.aliases, sessionID)
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "insert into session_aliases"):
		if c.state.aliases != nil && len(args) > 1 {
			sessionID, sessionOK := args[0].Value.(string)
			aliasID, aliasOK := args[1].Value.(string)
			if sessionOK && aliasOK {
				c.state.aliases[sessionID] = aliasID
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "insert into excluded_sessions"):
		if c.state.excludedIDs != nil && len(args) > 0 {
			switch ids := args[0].Value.(type) {
			case []string:
				for _, id := range ids {
					c.state.excludedIDs[id] = true
				}
			case string:
				c.state.excludedIDs[ids] = true
			}
		}
		return driver.RowsAffected(1), nil
	default:
		return nil, errors.New("unexpected push-session probe exec")
	}
}

func (c *pushSessionProbeConn) QueryContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Rows, error) {
	normalized := strings.ToLower(query)
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	switch {
	case strings.Contains(normalized, "select machine, owner_marker"):
		return &pushSessionProbeRows{
			columns: []string{"machine", "owner_marker"},
		}, nil
	case strings.Contains(normalized, "select id") &&
		strings.Contains(normalized, "excluded_sessions") &&
		strings.Contains(normalized, "id = any($1)"):
		c.state.exclusionChecks++
		values := [][]driver.Value{}
		for _, id := range namedValueStrings(args) {
			if c.state.existingExcluded[id] {
				values = append(values, []driver.Value{id, false})
			}
		}
		return &pushSessionProbeRows{
			columns: []string{"id", "scoped"},
			values:  values,
		}, nil
	case strings.Contains(normalized, "select exists") &&
		strings.Contains(normalized, "excluded_sessions"):
		c.state.exclusionChecks++
		excluded := c.state.excludedAfterUpsert
		if c.state.existingExcluded != nil && len(args) > 0 {
			id, _ := args[0].Value.(string)
			excluded = c.state.existingExcluded[id]
		}
		return &pushSessionProbeRows{
			columns: []string{"exists"},
			values: [][]driver.Value{
				{excluded},
			},
		}, nil
	case strings.Contains(normalized, "to_regclass('friction_digests') is not null"):
		return &pushSessionProbeRows{
			columns: []string{"has_tables", "can_inspect", "is_cockroach"},
			values:  [][]driver.Value{{false, false, false}},
		}, nil
	case strings.Contains(normalized, "delete from sessions") &&
		strings.Contains(normalized, "id = any($1)"):
		c.state.deletedExcluded = true
		var values [][]driver.Value
		for _, id := range namedValueStrings(args) {
			values = append(values, []driver.Value{id})
		}
		return &pushSessionProbeRows{
			columns: []string{"id"},
			values:  values,
		}, nil
	default:
		return nil, errors.New("unexpected push-session probe query")
	}
}

func (pushSessionProbeTx) Commit() error { return nil }

func (pushSessionProbeTx) Rollback() error { return nil }

func (r *pushSessionProbeRows) Columns() []string { return r.columns }

func (r *pushSessionProbeRows) Close() error { return nil }

func (r *pushSessionProbeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}

func TestSessionPushFingerprintDiffers(t *testing.T) {
	base := db.Session{
		ID:               "sess-001",
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		MessageCount:     5,
		UserMessageCount: 2,
		CreatedAt:        "2026-03-11T12:00:00Z",
	}

	fp1 := sessionPushFingerprint(base, base.Machine, "", "", "", "")

	tests := []struct {
		name   string
		modify func(s db.Session) db.Session
	}{
		{
			name: "agent label change",
			modify: func(s db.Session) db.Session {
				s.AgentLabel = "triage"
				return s
			},
		},
		{
			name: "entrypoint change",
			modify: func(s db.Session) db.Session {
				s.Entrypoint = "sdk-cli"
				return s
			},
		},
		{
			name: "message count change",
			modify: func(s db.Session) db.Session {
				s.MessageCount = 6
				return s
			},
		},
		{
			name: "display name change",
			modify: func(s db.Session) db.Session {
				name := "new name"
				s.DisplayName = &name
				return s
			},
		},
		{
			name: "session_name change",
			modify: func(s db.Session) db.Session {
				n := "agent-provided-title"
				s.SessionName = &n
				return s
			},
		},
		{
			name: "ended at change",
			modify: func(s db.Session) db.Session {
				ended := "2026-03-11T13:00:00Z"
				s.EndedAt = &ended
				return s
			},
		},
		{
			name: "file hash change",
			modify: func(s db.Session) db.Session {
				hash := "abc123"
				s.FileHash = &hash
				return s
			},
		},
		{
			name: "file path change",
			modify: func(s db.Session) db.Session {
				path := "/home/test/.vibe/sessions/alias.jsonl"
				s.FilePath = &path
				return s
			},
		},
		{
			name: "termination_status change",
			modify: func(s db.Session) db.Session {
				ts := "tool_call_pending"
				s.TerminationStatus = &ts
				return s
			},
		},
		{
			name: "parser parent provenance change",
			modify: func(s db.Session) db.Session {
				parentID := "parser-parent"
				s.ParserParentSessionID = &parentID
				return s
			},
		},
		{
			name: "automated classification change",
			modify: func(s db.Session) db.Session {
				s.IsAutomated = true
				return s
			},
		},
		{
			name: "quality signal version change",
			modify: func(s db.Session) db.Session {
				s.QualitySignalVersion = db.CurrentQualitySignalVersion
				return s
			},
		},
		{
			name: "quality signal count change",
			modify: func(s db.Session) db.Session {
				s.QualitySignalVersion = db.CurrentQualitySignalVersion
				s.DuplicatePromptCount = 1
				return s
			},
		},
		{
			name: "quality signal boolean change",
			modify: func(s db.Session) db.Session {
				s.QualitySignalVersion = db.CurrentQualitySignalVersion
				s.UnstructuredStart = true
				return s
			},
		},
		{
			name: "first friction review",
			modify: func(s db.Session) db.Session {
				s.FrictionRulesVersion = "friction-v1"
				return s
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			modified := tc.modify(base)
			fp2 := sessionPushFingerprint(modified, modified.Machine, "", "", "", "")
			require.NotEqual(t, fp1, fp2,
				"fingerprint should differ after %s", tc.name)
		})
	}

	assert.Equal(t, fp1, sessionPushFingerprint(base, base.Machine, "", "", "", ""),
		"identical sessions should produce identical fingerprints")
}

// A reviewed session's fingerprint must follow every friction summary field,
// or a changed review would never reach PostgreSQL.
func TestSessionPushFingerprintTracksReviewedFriction(t *testing.T) {
	reviewed := db.Session{
		ID: "s1", Project: "proj", Machine: "laptop", Agent: "claude",
		FrictionCount: 1, FrictionRulesVersion: "friction-v1", FrictionHash: "h1",
	}
	before := sessionPushFingerprint(reviewed, reviewed.Machine, "", "", "", "")
	for name, modify := range map[string]func(*db.Session){
		"count":         func(s *db.Session) { s.FrictionCount = 2 },
		"rules version": func(s *db.Session) { s.FrictionRulesVersion = "friction-v2" },
		"hash":          func(s *db.Session) { s.FrictionHash = "h2" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := reviewed
			modify(&changed)
			assert.NotEqual(t, before,
				sessionPushFingerprint(changed, changed.Machine, "", "", "", ""))
		})
	}
}

func TestSessionPushFingerprintIgnoresVolatileStatFields(t *testing.T) {
	hash := "content-hash"
	localModifiedAt := "2026-03-11T12:00:00.000Z"
	fileMtime := int64(1700000000000000000)
	base := db.Session{
		ID:               "sess-001",
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		MessageCount:     5,
		UserMessageCount: 2,
		FileHash:         &hash,
		FileMtime:        &fileMtime,
		LocalModifiedAt:  &localModifiedAt,
		CreatedAt:        "2026-03-11T12:00:00Z",
	}
	baseFP := sessionPushFingerprint(base, base.Machine, "", "", "", "deps")

	statOnlyMtime := int64(1700000001000000000)
	statOnlyModifiedAt := "2026-03-11T12:00:01.000Z"
	statOnly := base
	statOnly.FileMtime = &statOnlyMtime
	statOnly.LocalModifiedAt = &statOnlyModifiedAt
	assert.Equal(t, baseFP, sessionPushFingerprint(statOnly, statOnly.Machine, "", "", "", "deps"),
		"file stat churn should not change push candidacy")

	contentChanged := statOnly
	contentChanged.MessageCount++
	assert.NotEqual(t, baseFP,
		sessionPushFingerprint(contentChanged, contentChanged.Machine, "", "", "", "deps"),
		"content changes should still change push candidacy")

	assert.NotEqual(t, baseFP,
		sessionPushFingerprint(statOnly, statOnly.Machine, "", "", "", "changed-deps"),
		"dependent row changes should still change push candidacy")
}

func TestLocalSessionDependencyPushFingerprintTracksMessageEditsWithoutFileHash(
	t *testing.T,
) {
	localDB := testDB(t)
	const sessID = "sess-message-edit"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:               sessID,
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-03-11T12:00:00Z",
	}))
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID: sessID,
		Ordinal:   0,
		Role:      "user",
		Content:   "before",
	}}))

	depsBefore, err := localSessionDependencyPushFingerprint(
		t.Context(), localDB, sessID, "", true,
	)
	require.NoError(t, err)
	session := db.Session{
		ID:               sessID,
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-03-11T12:00:00Z",
	}
	fpBefore := sessionPushFingerprint(
		session, session.Machine, "", "", "", depsBefore,
	)

	require.NoError(t, localDB.ReplaceSessionMessages(t.Context(), sessID, []db.Message{{
		SessionID: sessID,
		Ordinal:   0,
		Role:      "user",
		Content:   "after",
	}}))
	depsAfter, err := localSessionDependencyPushFingerprint(
		t.Context(), localDB, sessID, "", true,
	)
	require.NoError(t, err)
	fpAfter := sessionPushFingerprint(
		session, session.Machine, "", "", "", depsAfter,
	)

	assert.NotEqual(t, depsBefore, depsAfter)
	assert.NotEqual(t, fpBefore, fpAfter,
		"same-count message edits should remain push candidates without file_hash")
}

func TestSessionPushFingerprintIncludesUsageEventFingerprint(
	t *testing.T,
) {
	base := db.Session{
		ID:               "sess-001",
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		MessageCount:     5,
		UserMessageCount: 2,
		CreatedAt:        "2026-03-11T12:00:00Z",
	}

	withoutUsage := sessionPushFingerprint(base, base.Machine, "", "", "", "")
	withUsage := sessionPushFingerprint(base, base.Machine, "", "usage-fp", "", "")
	assert.NotEqual(t, withoutUsage, withUsage,
		"usage event fingerprint should affect session fingerprint")
}

func TestSessionPushFingerprintTracksSourceArchiveID(t *testing.T) {
	session := db.Session{
		ID: "sess-001", Project: "proj", Machine: "laptop", Agent: "claude",
		CreatedAt: "2026-03-11T12:00:00Z",
	}

	archiveA := sessionPushFingerprint(
		session, session.Machine, "archive-a", "", "", "",
	)
	archiveB := sessionPushFingerprint(
		session, session.Machine, "archive-b", "", "", "",
	)
	assert.NotEqual(t, archiveA, archiveB)
}

func TestSessionPushFingerprintTracksResolvedMachine(t *testing.T) {
	sentinel := db.Session{
		ID:        "sess-001",
		Project:   "proj",
		Machine:   "local",
		Agent:     "claude",
		CreatedAt: "2026-03-11T12:00:00Z",
	}
	fpA := sessionPushFingerprint(
		sentinel, db.MirroredSessionMachine(sentinel, "host-a"), "", "", "", "")
	fpB := sessionPushFingerprint(
		sentinel, db.MirroredSessionMachine(sentinel, "host-b"), "", "", "", "")
	assert.NotEqual(t, fpA, fpB,
		"sentinel session fingerprint must change with the fallback machine")

	session := db.Session{
		ID:        "sess-002",
		Project:   "proj",
		Machine:   "real-host",
		Agent:     "claude",
		CreatedAt: "2026-03-11T12:00:00Z",
	}
	fp1 := sessionPushFingerprint(
		session, db.MirroredSessionMachine(session, "host-a"), "", "", "", "")
	fp2 := sessionPushFingerprint(
		session, db.MirroredSessionMachine(session, "host-b"), "", "", "", "")
	assert.Equal(t, fp1, fp2,
		"a session with a real machine ignores the fallback")
}

func TestSessionPushFingerprintNoFieldCollisions(
	t *testing.T,
) {
	s1 := db.Session{
		ID:        "ab",
		Project:   "cd",
		CreatedAt: "2026-03-11T12:00:00Z",
	}
	s2 := db.Session{
		ID:        "a",
		Project:   "bcd",
		CreatedAt: "2026-03-11T12:00:00Z",
	}
	assert.NotEqual(t,
		sessionPushFingerprint(s1, s1.Machine, "", "", "", ""),
		sessionPushFingerprint(s2, s2.Machine, "", "", "", ""),
		"length-prefixed fingerprints should not collide")
}

func TestLocalMessageRoleTimePGFingerprintNormalizesNanoseconds(
	t *testing.T,
) {
	localDB, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	const sessID = "pg-role-time-nanos"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:        sessID,
		Project:   "proj",
		Machine:   "host",
		Agent:     "shelley",
		CreatedAt: "2026-03-11T12:34:56Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       1,
		Role:          "assistant",
		Content:       "answer",
		ContentLength: len("answer"),
		Timestamp:     "2026-03-11T12:34:56.123456789Z",
	}}), "InsertMessages")

	got, err := localMessageRoleTimePGFingerprint(t.Context(), localDB, sessID)
	require.NoError(t, err)
	assert.Equal(t, "1|9:assistant|27:2026-03-11T12:34:56.123456Z;",
		got)

	raw, err := localDB.MessageRoleTimeFingerprint(t.Context(), sessID)
	require.NoError(t, err)
	assert.NotEqual(t, raw, got,
		"PG push fingerprint must not use raw nanosecond text")
}

func TestFinalizePushStatePersistsEmptyBoundary(
	t *testing.T,
) {
	const cutoff = "2026-03-11T12:34:56.123Z"

	store := &syncStateStoreStub{}
	require.NoError(t, finalizePushState(t.Context(),
		store, cutoff, nil, nil, map[string]string{},
	))
	assert.Equal(t, cutoff, store.values["last_push_at"])

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	assert.Equal(t, cutoff, state.Cutoff)
	assert.Empty(t, state.Fingerprints)
}

func TestFinalizeUnfilteredPushStatePreservesPriorFingerprintsWithoutPushedSessions(
	t *testing.T,
) {
	const (
		lastPush = "2026-03-11T12:00:00.000Z"
		cutoff   = "2026-03-11T12:34:56.123Z"
	)

	store := &syncStateStoreStub{}
	require.NoError(t, finalizeUnfilteredPushState(t.Context(),
		store, lastPush, cutoff, nil,
		map[string]string{"sess-001": "fp-001"},
		map[string]string{},
		0,
	))
	assert.Equal(t, cutoff, store.values["last_push_at"])

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	assert.Equal(t, cutoff, state.Cutoff)
	assert.Equal(t, "fp-001", state.Fingerprints["sess-001"])
}

func TestFinalizeUnfilteredPushStatePreservesSkippedFingerprintsAfterSuccessfulPush(
	t *testing.T,
) {
	const (
		lastPush = "2026-03-11T12:00:00.000Z"
		cutoff   = "2026-03-11T12:34:56.123Z"
	)
	pushed := []db.Session{{
		ID:        "sess-002",
		CreatedAt: "2026-03-11T12:10:00Z",
	}}

	store := &syncStateStoreStub{}
	require.NoError(t, finalizeUnfilteredPushState(t.Context(),
		store, lastPush, cutoff, pushed,
		map[string]string{"sess-001": "fp-001"},
		map[string]string{"sess-002": "fp-002"},
		0,
	))
	assert.Equal(t, cutoff, store.values["last_push_at"])

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	assert.Equal(t, cutoff, state.Cutoff)
	assert.Equal(t, "fp-001", state.Fingerprints["sess-001"])
	assert.Equal(t, "fp-002", state.Fingerprints["sess-002"])
}

func TestFinalizeFilteredPushStateAdvancesScopedWatermark(
	t *testing.T,
) {
	const cutoff = "2026-03-11T12:34:56.123Z"

	store := &syncStateStoreStub{}
	require.NoError(t, finalizeFilteredPushState(t.Context(),
		store, "", cutoff, nil, nil, map[string]string{}, 0,
	))
	assert.Equal(t, cutoff, store.values["last_push_at"])

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	assert.Equal(t, cutoff, state.Cutoff)
	assert.Empty(t, state.Fingerprints)
}

func TestFinalizeFilteredPushStatePreservesPriorFingerprintsOnSuccess(
	t *testing.T,
) {
	const cutoff = "2026-03-11T12:34:56.123Z"

	store := &syncStateStoreStub{}
	require.NoError(t, finalizeFilteredPushState(t.Context(),
		store, "", cutoff, nil,
		map[string]string{"sess-001": "fp-001"},
		map[string]string{},
		0,
	))
	assert.Equal(t, cutoff, store.values["last_push_at"])

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	assert.Equal(t, cutoff, state.Cutoff)
	assert.Equal(t, "fp-001", state.Fingerprints["sess-001"])
}

func TestFinalizeFilteredPushStateKeepsWatermarkOnErrors(
	t *testing.T,
) {
	const lastPush = "2026-03-11T12:00:00.000Z"
	const cutoff = "2026-03-11T12:34:56.123Z"

	store := &syncStateStoreStub{}
	require.NoError(t, finalizeFilteredPushState(t.Context(),
		store, lastPush, cutoff, nil,
		map[string]string{"sess-001": "fp-001"},
		map[string]string{},
		1,
	))
	assert.Equal(t, lastPush, store.values["last_push_at"])

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	assert.Equal(t, lastPush, state.Cutoff)
	assert.Equal(t, "fp-001", state.Fingerprints["sess-001"])
}

func TestPushTargetState(t *testing.T) {
	tests := []struct {
		name       string
		lastPush   string
		boundary   string
		stored     string
		current    string
		wantReset  bool
		wantReason string
	}{
		{
			name:      "first push has no reset",
			stored:    "",
			current:   "v1:new",
			wantReset: false,
		},
		{
			name:      "missing runtime fingerprint skips reset",
			lastPush:  "2026-03-11T12:34:56.123Z",
			stored:    "v1:old",
			current:   "",
			wantReset: false,
		},
		{
			name:       "legacy watermark without fingerprint resets",
			lastPush:   "2026-03-11T12:34:56.123Z",
			current:    "v1:new",
			wantReset:  true,
			wantReason: "local push state exists without a stored PG target fingerprint",
		},
		{
			name:       "legacy filtered boundary without fingerprint resets",
			boundary:   `{"cutoff":"2026-03-11T12:34:56.123Z","fingerprints":{"sess-001":"fp"}}`,
			current:    "v1:new",
			wantReset:  true,
			wantReason: "local push state exists without a stored PG target fingerprint",
		},
		{
			name:       "changed target resets",
			lastPush:   "2026-03-11T12:34:56.123Z",
			stored:     "v1:old",
			current:    "v1:new",
			wantReset:  true,
			wantReason: "PG target fingerprint changed",
		},
		{
			name:      "same target keeps watermark",
			lastPush:  "2026-03-11T12:34:56.123Z",
			stored:    "v1:same",
			current:   "v1:same",
			wantReset: false,
		},
		{
			name:      "filtered boundary keeps same target state",
			boundary:  `{"cutoff":"2026-03-11T12:34:56.123Z","fingerprints":{"sess-001":"fp"}}`,
			stored:    "v1:same",
			current:   "v1:same",
			wantReset: false,
		},
		{
			name:       "filtered boundary resets on target change",
			boundary:   `{"cutoff":"2026-03-11T12:34:56.123Z","fingerprints":{"sess-001":"fp"}}`,
			stored:     "v1:old",
			current:    "v1:new",
			wantReset:  true,
			wantReason: "PG target fingerprint changed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotReset, gotReason := pushTargetState(
				tc.lastPush, tc.boundary, tc.stored, tc.current,
			)
			assert.Equal(t, tc.wantReset, gotReset)
			assert.Equal(t, tc.wantReason, gotReason)
		})
	}
}

func TestFinalizePushStateMergesPriorFingerprints(
	t *testing.T,
) {
	const cutoff = "2026-03-11T12:34:56.123Z"

	priorFingerprints := map[string]string{
		"sess-001": "fp-001",
	}

	cycle2Sessions := []db.Session{
		{
			ID:           "sess-002",
			CreatedAt:    "2026-03-11T12:00:00Z",
			MessageCount: 3,
		},
	}

	store := &syncStateStoreStub{}
	require.NoError(t, finalizePushState(t.Context(),
		store, cutoff, cycle2Sessions,
		priorFingerprints,
		map[string]string{"sess-002": sessionPushFingerprint(cycle2Sessions[0], cycle2Sessions[0].Machine, "", "", "", "")},
	))

	raw := store.values[lastPushBoundaryStateKey]
	require.NotEmpty(t, raw, "last_push_boundary_state should be written")

	var state pushBoundaryState
	require.NoError(t, json.Unmarshal([]byte(raw), &state))

	require.Len(t, state.Fingerprints, 2)
	assert.Equal(t, "fp-001", state.Fingerprints["sess-001"])
	_, ok := state.Fingerprints["sess-002"]
	assert.True(t, ok, "sess-002 fingerprint should be present")
}

func TestSanitizePG(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "clean string",
			input: "hello world",
			want:  "hello world",
		},
		{
			name:  "null bytes stripped",
			input: "hello\x00world",
			want:  "helloworld",
		},
		{
			name:  "multiple null bytes",
			input: "\x00a\x00b\x00",
			want:  "ab",
		},
		{
			name:  "truncated 3-byte sequence",
			input: "hello\xe2world",
			want:  "helloworld",
		},
		{
			name:  "truncated 2 of 3 bytes",
			input: "hello\xe2\x80world",
			want:  "helloworld",
		},
		{
			name: "valid multibyte preserved",
			// U+2026 HORIZONTAL ELLIPSIS = e2 80 a6
			input: "hello\xe2\x80\xa6world",
			want:  "hello\xe2\x80\xa6world",
		},
		{
			name:  "null and invalid combined",
			input: "a\x00b\xe2c",
			want:  "abc",
		},
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sanitizePG(tc.input))
		})
	}
}

func TestNilIfEmptySanitizes(t *testing.T) {
	assert.Equal(t, any("helloworld"), nilIfEmpty("hello\x00world"))

	assert.Nil(t, nilIfEmpty(""), "nilIfEmpty(\"\") should be nil")

	// A string that reduces to empty after sanitization
	// should return nil, not "".
	assert.Nil(t, nilIfEmpty("\x00"), "nilIfEmpty(\"\\x00\") should be nil")
}

func TestNilStrSanitizes(t *testing.T) {
	s := "hello\xe2world"
	assert.Equal(t, any("helloworld"), nilStr(&s))

	// A *string that reduces to empty after sanitization
	// should return nil.
	nul := "\x00"
	assert.Nil(t, nilStr(&nul), "nilStr(\"\\x00\") should be nil")
}
