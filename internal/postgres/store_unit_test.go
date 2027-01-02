package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/friction"
)

// TestStoreSearchContentSemanticModesUnavailable pins that "semantic" and
// "hybrid" are rejected with db.ErrSemanticUnavailable before any query runs
// -- a zero-value Store (no live *sql.DB) is enough to prove that.
func TestStoreSearchContentSemanticModesUnavailable(t *testing.T) {
	s := &Store{}
	for _, mode := range []string{"semantic", "hybrid"} {
		_, err := s.SearchContent(t.Context(),
			db.ContentSearchFilter{Pattern: "x", Mode: mode})
		require.Error(t, err, "mode %q", mode)
		assert.ErrorIs(t, err, db.ErrSemanticUnavailable,
			"mode %q: want ErrSemanticUnavailable, got %v", mode, err)
	}
}

// TestStoreSearchContentSemanticInvalidInputReturns400Before501 pins backend
// parity (AGENTS.md): an invalid semantic/hybrid request -- cursor pagination
// or a non-messages source -- must return the same *db.SearchInputError
// SQLite's ValidateSemanticFilter returns, not db.ErrSemanticUnavailable, even
// though PostgreSQL has no VectorSearcher seam and would otherwise report the
// capability gate for any request in these modes.
func TestStoreSearchContentSemanticInvalidInputReturns400Before501(t *testing.T) {
	s := &Store{}
	cases := []struct {
		name string
		f    db.ContentSearchFilter
	}{
		{"cursor rejected", db.ContentSearchFilter{Pattern: "x", Cursor: 1}},
		{"non-messages source rejected", db.ContentSearchFilter{
			Pattern: "x", Sources: []string{"tool_input"},
		}},
	}
	for _, mode := range []string{"semantic", "hybrid"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := tc.f
				f.Mode = mode
				_, err := s.SearchContent(t.Context(), f)
				require.Error(t, err)
				var inputErr *db.SearchInputError
				require.ErrorAs(t, err, &inputErr,
					"expected *db.SearchInputError, got %T: %v", err, err)
				assert.NotErrorIs(t, err, db.ErrSemanticUnavailable,
					"invalid input must not be masked as ErrSemanticUnavailable")
			})
		}
	}
}

func TestEscapeLike(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"hello", "hello"},
		{"100%", `100\%`},
		{"under_score", `under\_score`},
		{`back\slash`, `back\\slash`},
		{`%_\`, `\%\_\\`},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, escapeLike(tt.input),
			"input=%q", tt.input)
	}
}

func TestPGSubstringSnippetFTSModeCentersOnFirstTerm(t *testing.T) {
	body := strings.Repeat("prefix ", 30) + "the quick brown fox jumps"

	got := pgSubstringSnippet(db.ContentSearchFilter{
		Pattern: "quick fox",
		Mode:    "fts",
	}, body)

	assert.Contains(t, got, "quick")
	assert.Contains(t, got, "fox")
}

func TestPGFTSSnippetIgnoresUnmatchedAccentedTerm(t *testing.T) {
	body := "Müller " + strings.Repeat("padding ", 30) + "bug"
	filter := db.ContentSearchFilter{Pattern: `"muller" OR "bug"`, Mode: "fts"}

	assert.Contains(t, pgSubstringSnippet(filter, body), "bug")
	assert.Contains(t, pgKeywordApproxSnippet(body, filter.Pattern, searchdb.ContentWords{}), "bug")
}

func TestMapPGWriteErrorNormalizesReadOnlyPgErrors(t *testing.T) {
	for _, code := range []string{"25006", "42501"} {
		t.Run(code, func(t *testing.T) {
			err := mapPGWriteError("writing test row", &pgconn.PgError{
				Code:    code,
				Message: "permission denied",
			})

			require.ErrorIs(t, err, db.ErrReadOnly)
			assert.Contains(t, err.Error(), "writing test row")
		})
	}
}

func TestMapPGWriteErrorKeepsNonReadOnlyCause(t *testing.T) {
	cause := errors.New("network unavailable")

	err := mapPGWriteError("writing test row", cause)

	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, err, db.ErrReadOnly)
	assert.Contains(t, err.Error(), "writing test row")
}

func TestEmptyTrashExcludesSameRowsItDeletes(t *testing.T) {
	state := &emptyTrashProbeState{
		sessions: map[string]bool{
			"already-trashed":                   true,
			"vibe:session_already_trashed":      false,
			"concurrently-trashed":              false,
			"vibe:session_concurrently_trashed": false,
		},
		aliases: map[string][]string{
			"already-trashed":      {"vibe:session_already_trashed"},
			"concurrently-trashed": {"vibe:session_concurrently_trashed"},
		},
		excluded: map[string]bool{},
		deleted:  map[string]bool{},
	}
	store := &Store{pg: newEmptyTrashProbeDB(t, state)}

	count, err := store.EmptyTrash(t.Context())

	require.NoError(t, err, "EmptyTrash")
	assert.Equal(t, 1, count)
	assert.True(t, state.deleted["already-trashed"])
	assert.True(t, state.excluded["already-trashed"])
	assert.True(t, state.excluded["vibe:session_already_trashed"])
	assert.True(t, state.deleted["vibe:session_already_trashed"])
	assert.False(t, state.deleted["concurrently-trashed"])
	assert.False(t, state.excluded["concurrently-trashed"])
	assert.False(t, state.excluded["vibe:session_concurrently_trashed"])
	assert.False(t, state.deleted["vibe:session_concurrently_trashed"])
}

func TestDeleteSessionIfTrashedExcludesRecordedAliases(t *testing.T) {
	state := &emptyTrashProbeState{
		sessions: map[string]bool{
			"trashed":              true,
			"vibe:session_trashed": false,
		},
		aliases: map[string][]string{
			"trashed": {"vibe:session_trashed"},
		},
		excluded: map[string]bool{},
		deleted:  map[string]bool{},
	}
	store := &Store{pg: newEmptyTrashProbeDB(t, state)}

	count, err := store.DeleteSessionIfTrashed(t.Context(), "trashed")

	require.NoError(t, err, "DeleteSessionIfTrashed")
	assert.EqualValues(t, 1, count)
	assert.True(t, state.deleted["trashed"])
	assert.True(t, state.excluded["trashed"])
	assert.True(t, state.excluded["vibe:session_trashed"])
	assert.True(t, state.deleted["vibe:session_trashed"])
}

func TestDeleteSessionIfTrashedExcludesReverseAliasCanonical(t *testing.T) {
	state := &emptyTrashProbeState{
		sessions: map[string]bool{
			"vibe:canonical":       false,
			"vibe:session_trashed": true,
		},
		aliases: map[string][]string{
			"vibe:canonical": {"vibe:session_trashed"},
		},
		excluded: map[string]bool{},
		deleted:  map[string]bool{},
	}
	store := &Store{pg: newEmptyTrashProbeDB(t, state)}

	count, err := store.DeleteSessionIfTrashed(t.Context(), "vibe:session_trashed")

	require.NoError(t, err, "DeleteSessionIfTrashed")
	assert.EqualValues(t, 1, count)
	assert.True(t, state.deleted["vibe:session_trashed"])
	assert.True(t, state.deleted["vibe:canonical"])
	assert.True(t, state.excluded["vibe:session_trashed"])
	assert.True(t, state.excluded["vibe:canonical"])
}

type emptyTrashProbeDriver struct{}

type emptyTrashProbeConn struct {
	state *emptyTrashProbeState
}

type emptyTrashProbeTx struct {
	state *emptyTrashProbeState
}

type emptyTrashProbeRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

type emptyTrashProbeState struct {
	mu       sync.Mutex
	sessions map[string]bool
	aliases  map[string][]string
	excluded map[string]bool
	deleted  map[string]bool
}

var (
	emptyTrashProbeRegisterOnce sync.Once
	emptyTrashProbeStatesMu     sync.Mutex
	emptyTrashProbeStates       = map[string]*emptyTrashProbeState{}
)

func newEmptyTrashProbeDB(
	t *testing.T, state *emptyTrashProbeState,
) *sql.DB {
	t.Helper()
	emptyTrashProbeRegisterOnce.Do(func() {
		sql.Register("agentsview_empty_trash_probe", emptyTrashProbeDriver{})
	})
	name := t.Name()
	emptyTrashProbeStatesMu.Lock()
	emptyTrashProbeStates[name] = state
	emptyTrashProbeStatesMu.Unlock()
	t.Cleanup(func() {
		emptyTrashProbeStatesMu.Lock()
		delete(emptyTrashProbeStates, name)
		emptyTrashProbeStatesMu.Unlock()
	})

	pg, err := sql.Open("agentsview_empty_trash_probe", name)
	require.NoError(t, err, "open empty-trash probe db")
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func (emptyTrashProbeDriver) Open(name string) (driver.Conn, error) {
	emptyTrashProbeStatesMu.Lock()
	state := emptyTrashProbeStates[name]
	emptyTrashProbeStatesMu.Unlock()
	return &emptyTrashProbeConn{state: state}, nil
}

func (c *emptyTrashProbeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not implemented")
}

func (c *emptyTrashProbeConn) Close() error { return nil }

func (c *emptyTrashProbeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *emptyTrashProbeConn) BeginTx(
	context.Context, driver.TxOptions,
) (driver.Tx, error) {
	return &emptyTrashProbeTx{state: c.state}, nil
}

func (c *emptyTrashProbeConn) CheckNamedValue(
	*driver.NamedValue,
) error {
	return nil
}

func (c *emptyTrashProbeConn) ExecContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Result, error) {
	normalized := strings.ToLower(query)
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	switch {
	case strings.HasPrefix(strings.TrimSpace(normalized), "delete from commit_links"),
		strings.Contains(normalized, "update commit_links"):
		return driver.RowsAffected(0), nil
	case strings.Contains(normalized, "set deleted_at = deleted_at"):
		return driver.RowsAffected(c.state.trashedCountLocked()), nil
	case strings.Contains(normalized, "insert into excluded_sessions"):
		c.state.excludeNamedValuesLocked(args)
		return driver.RowsAffected(1), nil
	case strings.Contains(normalized, "delete from sessions") &&
		strings.Contains(normalized, "id = any($1)") &&
		strings.Contains(normalized, "deleted_at is not null"):
		return driver.RowsAffected(c.state.deleteNamedTrashedLocked(args)), nil
	case strings.Contains(normalized, "delete from sessions") &&
		strings.Contains(normalized, "id = any($1)"):
		return driver.RowsAffected(c.state.deleteNamedExistingLocked(args)), nil
	default:
		return nil, errors.New("unexpected empty-trash exec")
	}
}

func (c *emptyTrashProbeConn) QueryContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Rows, error) {
	normalized := strings.ToLower(query)
	if normalized == "select to_regclass('commit_links') is not null" {
		return &emptyTrashProbeRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{true}},
		}, nil
	}
	if strings.Contains(normalized, "to_regclass('friction_digests') is not null") {
		return &emptyTrashProbeRows{
			columns: []string{"has_tables", "can_inspect", "is_cockroach"},
			values:  [][]driver.Value{{false, false, false}},
		}, nil
	}
	if strings.Contains(normalized, "delete from sessions") &&
		strings.Contains(normalized, "deleted_at is not null") &&
		strings.Contains(normalized, "id = any($1)") {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		var values [][]driver.Value
		for _, id := range namedValueStrings(args) {
			if !c.state.sessions[id] {
				continue
			}
			c.state.deleted[id] = true
			delete(c.state.sessions, id)
			values = append(values, []driver.Value{id})
		}
		return &emptyTrashProbeRows{columns: []string{"id"}, values: values}, nil
	}
	if strings.Contains(normalized, "delete from sessions") &&
		strings.Contains(normalized, "id = any($1)") {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		var values [][]driver.Value
		for _, id := range namedValueStrings(args) {
			if _, ok := c.state.sessions[id]; !ok {
				continue
			}
			c.state.deleted[id] = true
			delete(c.state.sessions, id)
			values = append(values, []driver.Value{id})
		}
		return &emptyTrashProbeRows{columns: []string{"id"}, values: values}, nil
	}
	if !strings.Contains(normalized, "left join session_aliases") ||
		!strings.Contains(normalized, "for update of s") {
		return nil, errors.New("unexpected empty-trash query")
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	filterID := ""
	if strings.Contains(normalized, "s.id = $1") && len(args) > 0 {
		filterID, _ = args[0].Value.(string)
	}
	values := c.state.trashedSessionAliasRowsLocked(filterID)
	if _, ok := c.state.sessions["concurrently-trashed"]; ok {
		c.state.sessions["concurrently-trashed"] = true
	}
	return &emptyTrashProbeRows{
		columns: []string{
			"id", "alias_id", "session_id", "alias_id", "trash_includes_codex_pages",
		},
		values: values,
	}, nil
}

func (t *emptyTrashProbeTx) Commit() error { return nil }

func (t *emptyTrashProbeTx) Rollback() error { return nil }

func (s *emptyTrashProbeState) trashedCountLocked() int64 {
	var count int64
	for _, trashed := range s.sessions {
		if trashed {
			count++
		}
	}
	return count
}

func (s *emptyTrashProbeState) trashedSessionAliasRowsLocked(
	filterID string,
) [][]driver.Value {
	values := [][]driver.Value{}
	for id, trashed := range s.sessions {
		if filterID != "" && id != filterID {
			continue
		}
		if !trashed {
			continue
		}
		directAliases := s.aliases[id]
		if len(directAliases) == 0 {
			directAliases = []string{""}
		}
		reverseAliases := s.reverseAliasRowsLocked(id)
		if len(reverseAliases) == 0 {
			for _, aliasID := range directAliases {
				values = append(values, []driver.Value{
					id, nullableDriverString(aliasID), nil, nil, false,
				})
			}
			continue
		}
		for _, aliasID := range directAliases {
			for _, reverseAlias := range reverseAliases {
				values = append(values, []driver.Value{
					id,
					nullableDriverString(aliasID),
					reverseAlias[0],
					nullableDriverString(reverseAlias[1]), false,
				})
			}
		}
	}
	return values
}

func (s *emptyTrashProbeState) reverseAliasRowsLocked(
	aliasID string,
) [][2]string {
	rows := [][2]string{}
	for sessionID, aliases := range s.aliases {
		hasAlias := slices.Contains(aliases, aliasID)
		if !hasAlias {
			continue
		}
		for _, alias := range aliases {
			rows = append(rows, [2]string{sessionID, alias})
		}
	}
	return rows
}

func nullableDriverString(value string) driver.Value {
	if value == "" {
		return nil
	}
	return value
}

func (s *emptyTrashProbeState) excludeNamedValuesLocked(
	args []driver.NamedValue,
) {
	for _, id := range namedValueStrings(args) {
		s.excluded[id] = true
	}
}

func (s *emptyTrashProbeState) deleteNamedTrashedLocked(
	args []driver.NamedValue,
) int64 {
	var count int64
	for _, id := range namedValueStrings(args) {
		if !s.sessions[id] {
			continue
		}
		s.deleted[id] = true
		delete(s.sessions, id)
		count++
	}
	return count
}

func (s *emptyTrashProbeState) deleteNamedExistingLocked(
	args []driver.NamedValue,
) int64 {
	var count int64
	for _, id := range namedValueStrings(args) {
		if _, ok := s.sessions[id]; !ok {
			continue
		}
		s.deleted[id] = true
		delete(s.sessions, id)
		count++
	}
	return count
}

func namedValueStrings(args []driver.NamedValue) []string {
	if len(args) == 0 {
		return nil
	}
	switch value := args[0].Value.(type) {
	case []string:
		return value
	case string:
		return []string{value}
	default:
		return nil
	}
}

func (r *emptyTrashProbeRows) Columns() []string { return r.columns }

func (r *emptyTrashProbeRows) Close() error { return nil }

func (r *emptyTrashProbeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}

type scriptedPGQueryFunc func(query string, args []driver.NamedValue) (driver.Rows, error)

type scriptedPGDriver struct{}

type scriptedPGConn struct {
	fn scriptedPGQueryFunc
}

type scriptedPGTx struct{}

type staticDriverRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *staticDriverRows) Columns() []string { return r.cols }
func (r *staticDriverRows) Close() error      { return nil }
func (r *staticDriverRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

var (
	scriptedPGRegisterOnce sync.Once
	scriptedPGFuncsMu      sync.Mutex
	scriptedPGFuncs        = map[string]scriptedPGQueryFunc{}
)

func openScriptedPGDB(t *testing.T, fn scriptedPGQueryFunc) *sql.DB {
	t.Helper()
	scriptedPGRegisterOnce.Do(func() {
		sql.Register("agentsview_scripted_pg", scriptedPGDriver{})
	})
	name := t.Name()
	scriptedPGFuncsMu.Lock()
	scriptedPGFuncs[name] = fn
	scriptedPGFuncsMu.Unlock()
	db, err := sql.Open("agentsview_scripted_pg", name)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		scriptedPGFuncsMu.Lock()
		delete(scriptedPGFuncs, name)
		scriptedPGFuncsMu.Unlock()
	})
	return db
}

func (scriptedPGDriver) Open(name string) (driver.Conn, error) {
	scriptedPGFuncsMu.Lock()
	fn := scriptedPGFuncs[name]
	scriptedPGFuncsMu.Unlock()
	return &scriptedPGConn{fn: fn}, nil
}

func (c *scriptedPGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("scriptedPGConn: Prepare not supported")
}

func (c *scriptedPGConn) Close() error { return nil }

func (c *scriptedPGConn) Begin() (driver.Tx, error) {
	return scriptedPGTx{}, nil
}

func (c *scriptedPGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return scriptedPGTx{}, nil
}

func (c *scriptedPGConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *scriptedPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.fn(query, args)
}

func (c *scriptedPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	rows, err := c.fn(query, args)
	if err != nil {
		return nil, err
	}
	if rows != nil {
		_ = rows.Close()
	}
	return driver.RowsAffected(1), nil
}

func (scriptedPGTx) Commit() error   { return nil }
func (scriptedPGTx) Rollback() error { return nil }

func TestReconcilePGFrictionForSessionsTx_PrivilegesAndLockOrder(t *testing.T) {
	snapBytes, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Date:            "2026-09-15",
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		SessionsScanned: 1,
		Signals: []friction.Signal{{
			Kind: friction.KindCorrection, SubjectID: "sess-1", SubjectKind: friction.SubjectSession,
			Detector: "correction", Text: "secret correction",
		}},
	})
	require.NoError(t, err)
	snapJSON := string(snapBytes)

	t.Run("no affected friction rows skips write privilege check", func(t *testing.T) {
		var sawWriteCheck bool
		pg := openScriptedPGDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "to_regclass('friction_digests') IS NOT NULL") && strings.Contains(query, "version()"):
				return &staticDriverRows{cols: []string{"h", "s", "c"}, rows: [][]driver.Value{{true, true, false}}}, nil
			case strings.Contains(query, "pg_advisory_xact_lock"):
				return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
			case strings.Contains(query, "SELECT DISTINCT subject_id, date"):
				return &staticDriverRows{cols: []string{"sid", "date"}}, nil
			case strings.Contains(query, "SELECT id, COALESCE(ended_at, started_at)"):
				return &staticDriverRows{cols: []string{"id", "ts"}}, nil
			case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
				return &staticDriverRows{cols: []string{"date"}}, nil
			case strings.Contains(query, "SELECT fingerprint, last_seen_date"):
				return &staticDriverRows{cols: []string{"fp", "d"}}, nil
			case strings.Contains(query, "has_table_privilege(to_regclass('friction_digests'), 'UPDATE')"):
				sawWriteCheck = true
				return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{false}}}, nil
			default:
				return nil, errors.New("unexpected query: " + query)
			}
		})
		tx, err := pg.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()

		require.NoError(t, reconcilePGFrictionForSessionsTx(t.Context(), tx, []string{"sess-none"}, false))
		assert.False(t, sawWriteCheck)
	})

	t.Run("missing write privileges fails when friction rows are affected", func(t *testing.T) {
		pg := openScriptedPGDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "to_regclass('friction_digests') IS NOT NULL") && strings.Contains(query, "version()"):
				return &staticDriverRows{cols: []string{"h", "s", "c"}, rows: [][]driver.Value{{true, true, false}}}, nil
			case strings.Contains(query, "pg_advisory_xact_lock"):
				return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
			case strings.Contains(query, "SELECT DISTINCT subject_id, date"):
				return &staticDriverRows{cols: []string{"sid", "date"}, rows: [][]driver.Value{{"sess-1", "2026-09-15"}}}, nil
			case strings.Contains(query, "SELECT id, COALESCE(ended_at, started_at)"):
				return &staticDriverRows{cols: []string{"id", "ts"}}, nil
			case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
				return &staticDriverRows{cols: []string{"date"}}, nil
			case strings.Contains(query, "SELECT fingerprint, last_seen_date"):
				return &staticDriverRows{cols: []string{"fp", "d"}}, nil
			case strings.Contains(query, "has_table_privilege(to_regclass('friction_digests'), 'UPDATE')"):
				return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{false}}}, nil
			default:
				return nil, errors.New("unexpected query: " + query)
			}
		})
		tx, err := pg.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()

		err = reconcilePGFrictionForSessionsTx(t.Context(), tx, []string{"sess-1"}, true)
		require.ErrorIs(t, err, errInsufficientFrictionPrivileges)
		assert.Contains(t, err.Error(), "lacks required SELECT/INSERT/UPDATE/DELETE privileges")
	})

	for _, hasMatchingInsight := range []bool{false, true} {
		name := "no insights DELETE succeeds when no matching insight exists"
		if hasMatchingInsight {
			name = "no insights DELETE fails when matching insight exists"
		}
		t.Run(name, func(t *testing.T) {
			var order []string
			pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "to_regclass('friction_digests') IS NOT NULL") && strings.Contains(query, "version()"):
					return &staticDriverRows{cols: []string{"h", "s", "c"}, rows: [][]driver.Value{{true, true, false}}}, nil
				case strings.Contains(query, "pg_advisory_xact_lock"):
					if strings.Contains(query, ":friction:insight:") {
						order = append(order, "lock:insight-date")
					} else if strings.Contains(query, ":friction:write") {
						order = append(order, "lock:write")
					} else {
						order = append(order, "lock:other")
					}
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
				case strings.Contains(query, "SELECT DISTINCT subject_id, date"):
					return &staticDriverRows{cols: []string{"sid", "date"}, rows: [][]driver.Value{{"sess-1", "2026-09-15"}}}, nil
				case strings.Contains(query, "SELECT id, COALESCE(ended_at, started_at)"):
					return &staticDriverRows{cols: []string{"id", "ts"}}, nil
				case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
					return &staticDriverRows{cols: []string{"date"}}, nil
				case strings.Contains(query, "SELECT fingerprint, last_seen_date"):
					return &staticDriverRows{cols: []string{"fp", "d"}}, nil
				case strings.Contains(query, "has_table_privilege(to_regclass('friction_digests'), 'UPDATE')"):
					// Simulate a role that has SELECT on insights but lacks
					// DELETE on insights: CheckWriteAccess passes $2=false so
					// it succeeds, while a requireInsightsDelete=true check
					// would fail.
					requireInsightsDelete := len(args) >= 2 && args[1].Value == true
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{!requireInsightsDelete}}}, nil
				case strings.Contains(query, "SELECT snapshot_json, revision") && strings.Contains(query, "FOR UPDATE"):
					order = append(order, "lock:digest-row")
					return &staticDriverRows{cols: []string{"s", "r"}, rows: [][]driver.Value{{snapJSON, int64(1)}}}, nil
				case strings.Contains(query, "to_regclass('sync_metadata')"):
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{false}}}, nil
				case strings.Contains(query, "FROM friction_digest_sessions ds"):
					return &staticDriverRows{cols: []string{"id", "m", "p", "a", "sub", "rv"}}, nil
				case strings.Contains(query, "SELECT s.id, COALESCE(s.ended_at, s.started_at)"):
					return &staticDriverRows{cols: []string{"id", "ts", "has"}}, nil
				case strings.Contains(query, "SELECT id FROM sessions WHERE deleted_at IS NULL"):
					return &staticDriverRows{cols: []string{"id"}}, nil
				case strings.Contains(query, "UPDATE friction_digests") ||
					strings.Contains(query, "DELETE FROM friction_digest_skipped_sessions") ||
					strings.Contains(query, "INSERT INTO friction_digest_skipped_sessions"):
					return &staticDriverRows{}, nil
				case strings.Contains(query, "to_regclass('insights') IS NOT NULL"):
					return &staticDriverRows{cols: []string{"h", "s", "d"}, rows: [][]driver.Value{{true, true, false}}}, nil
				case strings.Contains(query, "SELECT EXISTS") && strings.Contains(query, "FROM insights"):
					return &staticDriverRows{cols: []string{"e"}, rows: [][]driver.Value{{hasMatchingInsight}}}, nil
				case strings.Contains(query, "SELECT fingerprint, first_seen_date, last_seen_date"):
					return &staticDriverRows{cols: []string{"fp", "f", "l"}}, nil
				case strings.Contains(query, "SELECT date, snapshot_json FROM friction_digests"):
					return &staticDriverRows{cols: []string{"d", "s"}}, nil
				default:
					return nil, errors.New("unexpected query: " + query)
				}
			})
			tx, err := pg.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()

			err = reconcilePGFrictionForSessionsTx(t.Context(), tx, []string{"sess-1"}, false)
			assert.Equal(t, []string{"lock:write", "lock:insight-date", "lock:digest-row"}, order,
				"schema write lock must precede insight date lock and friction_digests FOR UPDATE")
			if hasMatchingInsight {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "lacks DELETE privilege on insights")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestStoreInsertInsight_VerifiesFrictionRevisionAtomically(t *testing.T) {
	prov := `{"source_versions":{"friction_digest_revision":"2"}}`
	insightRow := annotationdb.Insight{
		Type:           "llm_canned",
		Kind:           "friction_review",
		DateFrom:       "2026-09-15",
		DateTo:         "2026-09-15",
		Content:        "summary",
		ProvenanceJSON: prov,
	}

	for _, tc := range []struct {
		name      string
		cockroach bool
		dbRev     int64
		wantErr   error
		wantID    int64
	}{
		{name: "pg rejects stale revision without inserting", cockroach: false, dbRev: 3, wantErr: annotationdb.ErrStaleFrictionInsight},
		{name: "pg inserts when revision matches", cockroach: false, dbRev: 2, wantID: 42},
		{name: "cockroach rejects stale revision without advisory lock", cockroach: true, dbRev: 3, wantErr: annotationdb.ErrStaleFrictionInsight},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lockedDate, inserted, deleted bool
			pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "pg_advisory_xact_lock"):
					assert.Contains(t, query, ":friction:insight:")
					require.Len(t, args, 1)
					assert.Equal(t, "2026-09-15", args[0].Value)
					lockedDate = true
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
				case strings.Contains(query, "SELECT revision FROM friction_digests"):
					return &staticDriverRows{cols: []string{"revision"}, rows: [][]driver.Value{{tc.dbRev}}}, nil
				case strings.Contains(query, "INSERT INTO insights"):
					inserted = true
					return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{int64(42)}}}, nil
				case strings.Contains(query, "DELETE FROM insights"):
					deleted = true
					return &staticDriverRows{}, nil
				default:
					return nil, errors.New("unexpected query: " + query)
				}
			})
			store := &Store{pg: pg, cockroach: tc.cockroach}

			id, err := store.InsertInsight(t.Context(), insightRow)
			assert.Equal(t, !tc.cockroach, lockedDate)
			assert.False(t, deleted, "atomic verification must never require DELETE")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Zero(t, id)
				assert.False(t, inserted, "stale insight must not be inserted")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantID, id)
				assert.True(t, inserted)
			}
		})
	}
}

func TestSaveFrictionDigest_AcquiresFrictionWriteLockBeforeWrites(t *testing.T) {
	for _, cockroach := range []bool{false, true} {
		name := "pg"
		if cockroach {
			name = "cockroach"
		}
		t.Run(name, func(t *testing.T) {
			var order []string
			pg := openScriptedPGDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "SELECT version()"):
					v := "PostgreSQL 17.0"
					if cockroach {
						v = "CockroachDB CCL v25.4.6"
					}
					return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{v}}}, nil
				case strings.Contains(query, "pg_advisory_xact_lock") && strings.Contains(query, ":friction:write"):
					order = append(order, "lock:write")
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
				case strings.Contains(query, "INSERT INTO friction_digests"):
					order = append(order, "write:digest")
					return &staticDriverRows{}, nil
				case strings.Contains(query, "DELETE FROM friction_digest_skipped_sessions") ||
					strings.Contains(query, "INSERT INTO friction_digest_skipped_sessions"):
					return &staticDriverRows{}, nil
				case strings.Contains(query, "INSERT INTO friction_patterns"):
					order = append(order, "write:pattern")
					return &staticDriverRows{}, nil
				default:
					return nil, errors.New("unexpected query: " + query)
				}
			})
			store := &Store{pg: pg, cockroach: cockroach}
			err := store.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
				Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
				BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1,
				SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
			}, nil, []frictiondb.FrictionPatternUpdate{{
				Fingerprint: "fp-b", Kind: "error", Title: "b", Date: "2026-09-15", SubjectID: "s1", Occurrences: 1,
			}, {
				Fingerprint: "fp-a", Kind: "error", Title: "a", Date: "2026-09-15", SubjectID: "s1", Occurrences: 1,
			}})
			require.NoError(t, err)
			if cockroach {
				assert.Equal(t, []string{"write:digest", "write:pattern", "write:pattern"}, order)
			} else {
				assert.Equal(t, []string{"lock:write", "write:digest", "write:pattern", "write:pattern"}, order)
			}
		})
	}
}

func TestReadOnlyPG_SanitizesPreUpgradeDeletedSessionsAndInsights(t *testing.T) {
	liveSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "live-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "live failure",
	}
	deletedSig := friction.Signal{
		Kind: friction.KindCorrection, SubjectID: "deleted-1", SubjectKind: friction.SubjectSession,
		Detector: "correction", Text: "SECRET-DELETED-TEXT",
	}
	snapBytes, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		Date:            "2026-09-15",
		Signals:         []friction.Signal{liveSig, deletedSig},
		SessionsScanned: 2,
		SessionsSkipped: []string{"deleted-skip", "live-skip"},
	})
	require.NoError(t, err)
	rawSnap := string(snapBytes)
	builtAt := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)

	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "BOOL_OR(s.id IS NULL OR s.deleted_at IS NOT NULL)"):
			return &staticDriverRows{
				cols: []string{"date", "live_count", "dirty"},
				rows: [][]driver.Value{{"2026-09-15", int64(1), true}},
			}, nil
		case strings.Contains(query, "SELECT snapshot_json, revision, sessions_scanned FROM friction_digests"):
			return &staticDriverRows{
				cols: []string{"snap", "rev", "sc"},
				rows: [][]driver.Value{{rawSnap, int64(1), int64(2)}},
			}, nil
		case strings.Contains(query, "COUNT(*) FILTER (WHERE s.id IS NULL)"):
			return &staticDriverRows{
				cols: []string{"del", "trash", "live"},
				rows: [][]driver.Value{{int64(1), int64(0), int64(1)}},
			}, nil
		case strings.Contains(query, "FROM friction_digests WHERE date = $1"):
			return &staticDriverRows{
				cols: []string{"date", "tz", "rv", "ba", "rev", "sc", "snap", "sum", "md", "sha", "run"},
				rows: [][]driver.Value{{"2026-09-15", "UTC", friction.RulesVersion, builtAt, int64(1), int64(2), rawSnap, "{}", "SECRET-DELETED-TEXT deleted-skip", "sha", "run-1"}},
			}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds") && strings.Contains(query, "WHERE ds.date = ANY($1)"):
			return &staticDriverRows{
				cols: []string{"date", "id", "live"},
				rows: [][]driver.Value{
					{"2026-09-15", "live-1", true},
					{"2026-09-15", "deleted-1", false},
				},
			}, nil
		case strings.Contains(query, "SELECT date, snapshot_json FROM friction_digests"):
			return &staticDriverRows{
				cols: []string{"date", "snap"},
				rows: [][]driver.Value{{"2026-09-15", rawSnap}},
			}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds") && strings.Contains(query, "s.deleted_at IS NULL"):
			return &staticDriverRows{
				cols: []string{"id", "live", "sub"},
				rows: [][]driver.Value{{"live-1", true, false}, {"deleted-1", false, false}},
			}, nil
		case strings.Contains(query, "SELECT id FROM sessions") && strings.Contains(query, "deleted_at IS NULL"):
			return &staticDriverRows{
				cols: []string{"id"},
				rows: [][]driver.Value{{"live-1"}, {"live-skip"}},
			}, nil
		case strings.Contains(query, "friction_rules_version = ''"):
			return &staticDriverRows{cols: []string{"id", "ag", "m", "p", "r", "cp", "mc"}}, nil
		case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL"):
			return &staticDriverRows{cols: []string{"has", "can"}, rows: [][]driver.Value{{true, true}}}, nil
		case strings.Contains(query, "FROM friction_findings"):
			return &staticDriverRows{
				cols: []string{"sid", "kind", "det", "ord", "ci", "tool", "lbl", "txt", "ev"},
				rows: [][]driver.Value{{"live-1", "error", "error", int64(-1), int64(-1), "Bash", "", "live failure", ""}},
			}, nil
		case strings.Contains(query, "FROM friction_digests") && strings.Contains(query, "ORDER BY date DESC"):
			return &staticDriverRows{
				cols: []string{"date", "tz", "rv", "ba", "rev", "sc", "sha", "run"},
				rows: [][]driver.Value{{"2026-09-15", "UTC", friction.RulesVersion, builtAt, int64(1), int64(2), "sha", "run-1"}},
			}, nil
		case strings.Contains(query, "information_schema.tables"):
			return &staticDriverRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "SELECT id, type, date_from, date_to") && strings.Contains(query, "FROM insights"):
			return &staticDriverRows{
				cols: []string{"id", "type", "df", "dt", "proj", "ag", "model", "prompt", "content", "kind", "sv", "tid", "tv", "ah", "ck", "cs", "prov", "sj", "created"},
				rows: [][]driver.Value{{
					int64(7), "llm_canned", "2026-09-15", "2026-09-15", "", "claude", "m", "",
					"cached summary mentioning SECRET-DELETED-TEXT", "friction_review", "1", "tpl", "1",
					"hash", "cache-key-1", "hit", `{"source_versions":{"friction_digest_revision":"1"}}`, "{}", builtAt,
				}},
			}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})

	// Read-only store on a single-connection pool (MaxOpenConns=1 proves no
	// nested query deadlocks while scanning rows).
	pg.SetMaxOpenConns(1)
	store := &Store{pg: pg}
	require.False(t, store.FrictionAvailable())

	digest, err := store.GetFrictionDigest(t.Context(), "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, digest)
	assert.Equal(t, 1, digest.SessionsScanned)
	assert.NotContains(t, string(digest.Markdown), "SECRET-DELETED-TEXT")
	assert.NotContains(t, string(digest.Markdown), "deleted-skip")
	assert.Contains(t, string(digest.Markdown), "live failure")
	assert.Contains(t, string(digest.Markdown), "live-skip")

	digests, err := store.ListFrictionDigests(t.Context(), "2026-09-01", "2026-09-30")
	require.NoError(t, err)
	require.Len(t, digests, 1)
	assert.Equal(t, 1, digests[0].SessionsScanned)

	insights, err := store.ListInsights(t.Context(), annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Empty(t, insights, "tainted cached friction_review insight must be suppressed on read-only PG")

	got, err := store.GetInsight(t.Context(), 7)
	require.NoError(t, err)
	assert.Nil(t, got, "GetInsight must suppress tainted cached friction_review insight on read-only PG")

	cached, err := store.GetCachedInsight(t.Context(), "cache-key-1")
	require.NoError(t, err)
	assert.Nil(t, cached, "GetCachedInsight must suppress tainted cached friction_review insight on read-only PG")
}

func TestCheckHostedRuntimeWritable_ChecksFrictionAndInsightsPrivileges(t *testing.T) {
	required := []struct {
		table string
		priv  string
	}{
		{"friction_digests", "SELECT,UPDATE"},
		{"friction_digest_sessions", "SELECT,DELETE"},
		{"friction_digest_skipped_sessions", "SELECT,INSERT,DELETE"},
		{"friction_patterns", "SELECT,INSERT,UPDATE,DELETE"},
		{"friction_filing_state", "SELECT,DELETE"},
		{"insights", "SELECT,DELETE"},
	}
	for _, missing := range required {
		t.Run("missing_"+missing.table, func(t *testing.T) {
			pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "raw_ingest_jobs"):
					return &staticDriverRows{cols: []string{"missing", "all"}, rows: [][]driver.Value{{"", true}}}, nil
				case strings.Contains(query, "SHOW transaction_read_only"):
					return &staticDriverRows{cols: []string{"ro"}, rows: [][]driver.Value{{"off"}}}, nil
				case strings.Contains(query, "INSERT INTO insights"):
					return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}, nil
				case strings.Contains(query, "has_table_privilege"):
					if len(args) >= 3 && args[1].Value == missing.table && args[2].Value == missing.priv {
						return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{false}}}, nil
					}
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
				default:
					return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
				}
			})
			err := CheckHostedRuntimeWritable(t.Context(), pg, "public", config.ArchiveContentFull)
			require.Error(t, err)
			assert.Contains(t, err.Error(), missing.table)
		})
	}
}

func TestReadOnlyPG_FailsClosedOnInsufficientPrivilege(t *testing.T) {
	builtAt := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)
	denied := &pgconn.PgError{Code: "42501", Message: "permission denied"}

	for _, revokedTable := range []string{"friction_digests", "friction_digest_sessions"} {
		t.Run("revoked_"+revokedTable, func(t *testing.T) {
			pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "information_schema.tables"):
					return nil, errors.New("insight stale check must not rely on information_schema.tables (hides tables lacking privileges)")
				case strings.Contains(query, "SELECT id, type, date_from, date_to") && strings.Contains(query, "FROM insights"):
					return &staticDriverRows{
						cols: []string{"id", "type", "df", "dt", "proj", "ag", "model", "prompt", "content", "kind", "sv", "tid", "tv", "ah", "ck", "cs", "prov", "sj", "created"},
						rows: [][]driver.Value{{
							int64(9), "llm_canned", "2026-09-15", "2026-09-15", "", "claude", "m", "",
							"unverified summary", "friction_review", "1", "tpl", "1",
							"hash", "cache-key-denied", "hit", `{"source_versions":{"friction_digest_revision":"1"}}`, "{}", builtAt,
						}},
					}, nil
				case strings.Contains(query, "SELECT snapshot_json, revision, sessions_scanned FROM friction_digests"):
					if revokedTable == "friction_digests" {
						return nil, denied
					}
					return &staticDriverRows{cols: []string{"snap", "rev", "sc"}, rows: [][]driver.Value{{"{}", int64(1), int64(1)}}}, nil
				case strings.Contains(query, "COUNT(*) FILTER (WHERE s.id IS NULL)"):
					return nil, denied
				case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL"):
					return &staticDriverRows{cols: []string{"has", "can"}, rows: [][]driver.Value{{true, true}}}, nil
				case strings.Contains(query, "SELECT EXISTS (SELECT 1 FROM friction_digests)"):
					return nil, denied
				default:
					return nil, errors.New("unexpected query: " + query)
				}
			})
			pg.SetMaxOpenConns(1)
			store := &Store{pg: pg}

			got, err := store.GetInsight(t.Context(), 9)
			require.NoError(t, err)
			assert.Nil(t, got, "restricted reader lacking %s SELECT must fail closed on GetInsight", revokedTable)

			cached, err := store.GetCachedInsight(t.Context(), "cache-key-denied")
			require.NoError(t, err)
			assert.Nil(t, cached, "restricted reader lacking %s SELECT must fail closed on GetCachedInsight", revokedTable)

			listed, err := store.ListInsights(t.Context(), annotationdb.InsightFilter{Type: "llm_canned"})
			require.NoError(t, err)
			assert.Empty(t, listed, "restricted reader lacking %s SELECT must fail closed on ListInsights", revokedTable)

			patterns, _, err := store.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
			require.NoError(t, err)
			assert.Empty(t, patterns, "restricted reader lacking friction_digests SELECT must fail closed on ListFrictionPatterns")
		})
	}
}

func TestReadOnlyPG_PreservesCleanRevisionMatchedSummaryAfterTrash(t *testing.T) {
	liveSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "live-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "live failure",
	}
	snapBytes, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		Signals: []friction.Signal{liveSig}, SessionsScanned: 1,
	})
	require.NoError(t, err)
	builtAt := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)

	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "information_schema.tables"):
			return &staticDriverRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "SELECT id, type, date_from, date_to") && strings.Contains(query, "FROM insights"):
			return &staticDriverRows{
				cols: []string{"id", "type", "df", "dt", "proj", "ag", "model", "prompt", "content", "kind", "sv", "tid", "tv", "ah", "ck", "cs", "prov", "sj", "created"},
				rows: [][]driver.Value{{
					int64(11), "llm_canned", "2026-09-15", "2026-09-15", "", "claude", "m", "",
					"clean post-trash summary", "friction_review", "1", "tpl", "1",
					"hash", "cache-key-clean", "hit", `{"source_versions":{"friction_digest_revision":"2"}}`, "{}", builtAt,
				}},
			}, nil
		case strings.Contains(query, "SELECT snapshot_json, revision, sessions_scanned FROM friction_digests"):
			return &staticDriverRows{
				cols: []string{"snap", "rev", "sc"},
				rows: [][]driver.Value{{string(snapBytes), int64(2), int64(1)}},
			}, nil
		case strings.Contains(query, "COUNT(*) FILTER (WHERE s.id IS NULL)"):
			// One trashed member remains in friction_digest_sessions for restore,
			// zero deleted members, one live member matching sessions_scanned=1.
			return &staticDriverRows{
				cols: []string{"del", "trash", "live"},
				rows: [][]driver.Value{{int64(0), int64(1), int64(1)}},
			}, nil
		case strings.Contains(query, "SELECT id FROM sessions WHERE deleted_at IS NULL AND id = ANY($1)"):
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{"live-1"}}}, nil
		case strings.Contains(query, "friction_rules_version = ''"):
			return &staticDriverRows{cols: []string{"id", "ag", "m", "p", "r", "cp", "mc"}}, nil
		case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL"):
			return &staticDriverRows{cols: []string{"has", "can"}, rows: [][]driver.Value{{true, true}}}, nil
		case strings.Contains(query, "FROM friction_findings"):
			return &staticDriverRows{
				cols: []string{"sid", "kind", "det", "ord", "ci", "tool", "lbl", "txt", "ev"},
				rows: [][]driver.Value{{"live-1", "error", "error", int64(-1), int64(-1), "Bash", "", "live failure", ""}},
			}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	pg.SetMaxOpenConns(1)
	store := &Store{pg: pg}

	got, err := store.GetInsight(t.Context(), 11)
	require.NoError(t, err)
	require.NotNil(t, got, "clean revision-matched summary after trash must remain visible")

	cached, err := store.GetCachedInsight(t.Context(), "cache-key-clean")
	require.NoError(t, err)
	require.NotNil(t, cached)

	listed, err := store.ListInsights(t.Context(), annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, int64(11), listed[0].ID)
}

func TestReadOnlyPG_RecomputesPatternsWhenOlderOrNewerSessionTrashed(t *testing.T) {
	oldSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-old", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(1),
	}
	newSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-new", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(2),
	}
	fp := oldSig.Fingerprint()
	snapOld, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-14",
		Signals: []friction.Signal{oldSig}, SessionsScanned: 1,
	})
	require.NoError(t, err)
	snapNew, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		Signals: []friction.Signal{newSig}, SessionsScanned: 1,
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		liveID   string
		wantDate string
	}{
		{"older_trashed", "s-new", "2026-09-15"},
		{"newer_trashed", "s-old", "2026-09-14"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "SELECT EXISTS (SELECT 1 FROM friction_digests)"):
					return &staticDriverRows{cols: []string{"ok", "unreadable"}, rows: [][]driver.Value{{true, false}}}, nil
				case strings.Contains(query, "FROM friction_digest_sessions ds"):
					return &staticDriverRows{cols: []string{"dirty"}, rows: [][]driver.Value{{true}}}, nil
				case strings.Contains(query, "information_schema.tables"):
					return &staticDriverRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(0)}}}, nil
				case strings.Contains(query, "FROM friction_patterns p"):
					return &staticDriverRows{
						cols: []string{"fp", "kind", "title", "first", "last", "occ", "sc", "sub", "ord", "i1", "i2", "i3", "i4", "i5", "i6", "i7", "f1", "f2", "f3", "f4", "f5", "f6"},
						rows: [][]driver.Value{{
							fp, "error", oldSig.Title(), "2026-09-14", "2026-09-15", int64(2), int64(2), "s-new", int64(2),
							nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
						}},
					}, nil
				case strings.Contains(query, "SELECT date, snapshot_json FROM friction_digests"):
					return &staticDriverRows{
						cols: []string{"date", "snap"},
						rows: [][]driver.Value{
							{"2026-09-14", string(snapOld)},
							{"2026-09-15", string(snapNew)},
						},
					}, nil
				case strings.Contains(query, "SELECT id FROM sessions WHERE deleted_at IS NULL AND id = ANY($1)"):
					return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{tc.liveID}}}, nil
				case strings.Contains(query, "friction_rules_version = ''"):
					return &staticDriverRows{cols: []string{"id", "ag", "m", "p", "r", "cp", "mc"}}, nil
				case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL"):
					return &staticDriverRows{cols: []string{"has", "can"}, rows: [][]driver.Value{{true, true}}}, nil
				case strings.Contains(query, "FROM friction_findings"):
					ord := int64(2)
					if tc.liveID == "s-old" {
						ord = 1
					}
					return &staticDriverRows{
						cols: []string{"sid", "kind", "det", "ord", "ci", "tool", "lbl", "txt", "ev"},
						rows: [][]driver.Value{{tc.liveID, "error", "error", ord, int64(-1), "Bash", "", "shared failure", ""}},
					}, nil
				default:
					return nil, errors.New("unexpected query: " + query)
				}
			})
			pg.SetMaxOpenConns(1)
			store := &Store{pg: pg}

			rows, _, err := store.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, 1, rows[0].SessionCount)
			assert.Equal(t, 1, rows[0].OccurrenceCount)
			assert.Equal(t, tc.wantDate, rows[0].FirstSeenDate)
			assert.Equal(t, tc.wantDate, rows[0].LastSeenDate)
			assert.Equal(t, tc.liveID, rows[0].LastSubjectID)
		})
	}
}

func TestPGSaveFrictionDigest_RejectsDeletedSkippedSession(t *testing.T) {
	snapBytes, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 1, SessionsSkipped: []string{"skip-deleted"},
	})
	require.NoError(t, err)

	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT version()"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{"PostgreSQL 17.0"}}}, nil
		case strings.Contains(query, "pg_advisory_xact_lock"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
		case strings.Contains(query, "SELECT xmin::text FROM sessions"):
			return &staticDriverRows{cols: []string{"ver"}, rows: [][]driver.Value{{"10"}}}, nil
		case strings.Contains(query, "SELECT 1 FROM sessions WHERE id = $1 AND deleted_at IS NULL"):
			// skip-deleted was deleted before commit, so no live row is returned.
			return &staticDriverRows{cols: []string{"one"}}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	store := &Store{pg: pg}
	err = store.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapBytes, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "live-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession, SessionVersion: "10"},
	}, nil)
	require.ErrorIs(t, err, frictiondb.ErrFrictionSubjectsChanged)
}

func TestPGSaveFrictionDigest_SkipsAdvisoryLockOnCockroachWithoutEngineProbe(t *testing.T) {
	snapBytes, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-15",
		SessionsScanned: 1,
	})
	require.NoError(t, err)

	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT version()"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{"CockroachDB CCL v25.4.6"}}}, nil
		case strings.Contains(query, "pg_advisory_xact_lock") || strings.Contains(query, "hashtextextended"):
			return nil, errors.New("CockroachDB must not call pg_advisory_xact_lock or hashtextextended")
		case strings.Contains(query, "SELECT crdb_internal_mvcc_timestamp::text FROM sessions"):
			return &staticDriverRows{cols: []string{"ver"}, rows: [][]driver.Value{{"100.0"}}}, nil
		case strings.Contains(query, "SELECT revision FROM friction_digests"):
			return &staticDriverRows{cols: []string{"rev"}}, nil
		case strings.Contains(query, "INSERT INTO friction_digests") ||
			strings.Contains(query, "DELETE FROM friction_digest_sessions") ||
			strings.Contains(query, "INSERT INTO friction_digest_sessions") ||
			strings.Contains(query, "DELETE FROM friction_digest_skipped_sessions") ||
			strings.Contains(query, "INSERT INTO friction_digest_skipped_sessions"):
			return &staticDriverRows{cols: []string{"ok"}}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	// Direct Store construction leaves s.cockroach == false.
	store := &Store{pg: pg}
	err = store.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapBytes, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "live-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession, SessionVersion: "100.0"},
	}, nil)
	require.NoError(t, err)
}

func TestPrepareServeStore_ReconcilesWithoutSchemaCreateAndDowngradesOnReadOnly(t *testing.T) {
	reconcileAttempted := false
	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "MAX(data_version)"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{int64(db.CurrentDataVersion())}}}, nil
		case strings.Contains(query, "CREATE SCHEMA") || strings.Contains(query, "CREATE TABLE"):
			return nil, &pgconn.PgError{Code: "42501", Message: "permission denied for schema"}
		case strings.Contains(query, "SELECT value FROM sync_state WHERE key = 'data_version'"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{""}}}, nil
		case strings.Contains(query, "model_pricing") && strings.Contains(query, "updated_at_typed"):
			return &staticDriverRows{
				cols: []string{"table_name", "column_name", "data_type"},
				rows: [][]driver.Value{
					{"model_pricing", "updated_at", "timestamp with time zone"},
					{"model_pricing_bands", "updated_at", "timestamp with time zone"},
					{"genai_pricing", "updated_at", "timestamp with time zone"},
				},
			}, nil
		case strings.Contains(query, "pg_tables") || strings.Contains(query, "information_schema.tables"):
			return &staticDriverRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "SELECT value FROM sync_state"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{"done"}}}, nil
		case strings.Contains(query, "SELECT EXISTS") && strings.Contains(query, "total_output_tokens"):
			return &staticDriverRows{cols: []string{"p"}, rows: [][]driver.Value{{false}}}, nil
		case strings.Contains(query, "SHOW transaction_read_only"):
			return &staticDriverRows{cols: []string{"ro"}, rows: [][]driver.Value{{"off"}}}, nil
		case strings.Contains(query, "INSERT INTO insights"):
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds"):
			reconcileAttempted = true
			return nil, &pgconn.PgError{Code: "42501", Message: "permission denied for table friction_digest_sessions"}
		default:
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		}
	})
	store := &Store{pg: pg, ownedDB: pg}
	err := prepareServeStore(t.Context(), store, "public")
	require.NoError(t, err)
	assert.True(t, reconcileAttempted, "role without schema CREATE privileges must still attempt friction reconciliation")
	assert.False(t, store.FrictionAvailable(), "insufficient privilege during reconciliation must downgrade FrictionAvailable so read-time filtering stays active")
}

func TestPrepareServeStore_DowngradesOnIncompleteCleanupPrivilegeCheck(t *testing.T) {
	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "MAX(data_version)"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{int64(db.CurrentDataVersion())}}}, nil
		case strings.Contains(query, "CREATE SCHEMA") || strings.Contains(query, "CREATE TABLE"):
			return nil, &pgconn.PgError{Code: "42501", Message: "permission denied for schema"}
		case strings.Contains(query, "SELECT value FROM sync_state WHERE key = 'data_version'"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{""}}}, nil
		case strings.Contains(query, "model_pricing") && strings.Contains(query, "updated_at_typed"):
			return &staticDriverRows{
				cols: []string{"table_name", "column_name", "data_type"},
				rows: [][]driver.Value{
					{"model_pricing", "updated_at", "timestamp with time zone"},
					{"model_pricing_bands", "updated_at", "timestamp with time zone"},
					{"genai_pricing", "updated_at", "timestamp with time zone"},
				},
			}, nil
		case strings.Contains(query, "pg_tables") || strings.Contains(query, "information_schema.tables"):
			return &staticDriverRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "SELECT value FROM sync_state"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{"done"}}}, nil
		case strings.Contains(query, "SELECT EXISTS") && strings.Contains(query, "total_output_tokens"):
			return &staticDriverRows{cols: []string{"p"}, rows: [][]driver.Value{{false}}}, nil
		case strings.Contains(query, "SHOW transaction_read_only"):
			return &staticDriverRows{cols: []string{"ro"}, rows: [][]driver.Value{{"off"}}}, nil
		case strings.Contains(query, "INSERT INTO insights"):
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds") && strings.Contains(query, "GROUP BY subject_id"):
			return &staticDriverRows{cols: []string{"id", "is_orphan"}, rows: [][]driver.Value{{"orphan-1", true}}}, nil
		case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
			return &staticDriverRows{cols: []string{"date"}}, nil
		case strings.Contains(query, "FROM insights i"):
			return &staticDriverRows{cols: []string{"id", "prov", "rev"}}, nil
		case strings.Contains(query, "version() LIKE 'CockroachDB%'"):
			return &staticDriverRows{cols: []string{"has", "can", "crdb"}, rows: [][]driver.Value{{true, true, false}}}, nil
		case strings.Contains(query, "pg_advisory_xact_lock"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{nil}}}, nil
		case strings.Contains(query, "SELECT DISTINCT subject_id, date") && strings.Contains(query, "FROM friction_digest_sessions"):
			return &staticDriverRows{cols: []string{"sid", "date"}, rows: [][]driver.Value{{"orphan-1", "2026-09-15"}}}, nil
		case strings.Contains(query, "SELECT id, COALESCE(ended_at, started_at)"):
			return &staticDriverRows{cols: []string{"id", "ts"}}, nil
		case strings.Contains(query, "FROM friction_patterns") && strings.Contains(query, "last_subject_id"):
			return &staticDriverRows{cols: []string{"fp", "date"}}, nil
		case strings.Contains(query, "has_table_privilege(to_regclass('friction_filing_state')"):
			// Simulate role with digest/pattern writes but missing friction_filing_state DELETE.
			return &staticDriverRows{cols: []string{"can_write"}, rows: [][]driver.Value{{false}}}, nil
		case strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		default:
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		}
	})
	store := &Store{pg: pg, ownedDB: pg}
	err := prepareServeStore(t.Context(), store, "public")
	require.NoError(t, err, "missing friction_filing_state cleanup grant must degrade to read-only filtering rather than aborting startup")
	assert.False(t, store.FrictionAvailable())
}

func TestPrepareServeStore_DowngradesOnMissingFilingStatePrivilegeWithNoPendingCleanup(t *testing.T) {
	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "MAX(data_version)"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{int64(db.CurrentDataVersion())}}}, nil
		case strings.Contains(query, "CREATE SCHEMA") || strings.Contains(query, "CREATE TABLE"):
			return nil, &pgconn.PgError{Code: "42501", Message: "permission denied for schema"}
		case strings.Contains(query, "SELECT value FROM sync_state WHERE key = 'data_version'"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{""}}}, nil
		case strings.Contains(query, "model_pricing") && strings.Contains(query, "updated_at_typed"):
			return &staticDriverRows{
				cols: []string{"table_name", "column_name", "data_type"},
				rows: [][]driver.Value{
					{"model_pricing", "updated_at", "timestamp with time zone"},
					{"model_pricing_bands", "updated_at", "timestamp with time zone"},
					{"genai_pricing", "updated_at", "timestamp with time zone"},
				},
			}, nil
		case strings.Contains(query, "pg_tables") || strings.Contains(query, "information_schema.tables"):
			return &staticDriverRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "SELECT value FROM sync_state"):
			return &staticDriverRows{cols: []string{"v"}, rows: [][]driver.Value{{"done"}}}, nil
		case strings.Contains(query, "SELECT EXISTS") && strings.Contains(query, "total_output_tokens"):
			return &staticDriverRows{cols: []string{"p"}, rows: [][]driver.Value{{false}}}, nil
		case strings.Contains(query, "SHOW transaction_read_only"):
			return &staticDriverRows{cols: []string{"ro"}, rows: [][]driver.Value{{"off"}}}, nil
		case strings.Contains(query, "INSERT INTO insights"):
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds") && strings.Contains(query, "GROUP BY subject_id"):
			// Zero pending orphans or trashed sessions at startup.
			return &staticDriverRows{cols: []string{"id", "is_orphan"}}, nil
		case strings.Contains(query, "FROM friction_digest_skipped_sessions"):
			return &staticDriverRows{cols: []string{"date"}}, nil
		case strings.Contains(query, "FROM insights i"):
			return &staticDriverRows{cols: []string{"id", "prov", "rev"}}, nil
		case strings.Contains(query, "has_table_privilege(to_regclass('friction_filing_state')"):
			// Missing friction_filing_state privilege even though startup has no
			// pending cleanup rows.
			return &staticDriverRows{cols: []string{"can_write"}, rows: [][]driver.Value{{false}}}, nil
		case strings.Contains(query, "has_table_privilege"):
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		default:
			return &staticDriverRows{cols: []string{"ok"}, rows: [][]driver.Value{{true}}}, nil
		}
	})
	store := &Store{pg: pg, ownedDB: pg}
	err := prepareServeStore(t.Context(), store, "public")
	require.NoError(t, err)
	assert.False(t, store.FrictionAvailable(), "missing cleanup grant must downgrade FrictionAvailable even when no cleanup is pending at startup")
}

func TestReadOnlyPG_GetFrictionDigestPreservesCleanStoredCountAndMarkdown(t *testing.T) {
	builtAt := time.Date(2026, 9, 22, 1, 0, 0, 0, time.UTC)
	pg := openScriptedPGDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "FROM friction_digests WHERE date = $1"):
			return &staticDriverRows{
				cols: []string{"date", "tz", "rv", "ba", "rev", "sc", "snap", "sum", "md", "sha", "run"},
				rows: [][]driver.Value{{
					"2026-09-15", "UTC", "friction-v1", builtAt, int64(1), int64(2),
					`{"date":"2026-09-15"}`, "{}\n", "md\n", "abc", "run-1",
				}},
			}, nil
		case strings.Contains(query, "FROM friction_digest_sessions ds"):
			return &staticDriverRows{
				cols: []string{"id", "live", "sub"},
				rows: [][]driver.Value{{"a", true, false}},
			}, nil
		case strings.Contains(query, "to_regclass('friction_findings') IS NOT NULL"):
			return &staticDriverRows{cols: []string{"has", "can"}, rows: [][]driver.Value{{true, true}}}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	pg.SetMaxOpenConns(1)
	store := &Store{pg: pg}
	got, err := store.GetFrictionDigest(t.Context(), "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 2, got.SessionsScanned)
	assert.Equal(t, []byte("md\n"), got.Markdown)
	assert.Equal(t, "abc", got.MarkdownSHA256)
}

func TestStoreSoftDeleteSessions_RetriesSerializationFailure(t *testing.T) {
	attempts := 0
	pg := openScriptedPGDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "UPDATE sessions s SET deleted_at"):
			attempts++
			if attempts == 1 {
				return nil, &pgconn.PgError{
					Code:    "40001",
					Message: "restart transaction: TransactionRetryWithProtoRefreshError",
				}
			}
			return &staticDriverRows{cols: []string{"id"}, rows: [][]driver.Value{{"sess-1"}}}, nil
		case strings.Contains(query, "to_regclass('friction_digests') IS NOT NULL") && strings.Contains(query, "version()"):
			return &staticDriverRows{cols: []string{"h", "s", "c"}, rows: [][]driver.Value{{false, false, true}}}, nil
		default:
			return nil, errors.New("unexpected query: " + query)
		}
	})
	store := &Store{pg: pg}
	n, err := store.SoftDeleteSessions(t.Context(), []string{"sess-1"})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 2, attempts, "SoftDeleteSessions must retry SQLSTATE 40001 serialization failures")
}
