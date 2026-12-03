package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	localdb "go.kenn.io/agentsview/internal/db"
)

type schemaProbeDriver struct{}

type schemaProbeConn struct {
	state *schemaProbeState
}

type schemaProbeRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

type schemaProbeQueryError struct {
	contains string
	err      error
}

type schemaProbeState struct {
	mu                      sync.Mutex
	informationQueries      int
	execs                   []string
	queries                 []string
	execArgs                [][]driver.NamedValue
	alterTableExecs         []string
	currentSchema           string
	serverVersion           string
	existingColumnNames     map[string][]string
	existingTables          map[string]bool
	existingIndexes         map[string]bool
	invalidIndexes          map[string]bool
	advisoryLockBusy        bool
	syncMetadataKeys        map[string]bool
	hasLegacySourceMissing  bool
	maxDataVersion          int
	maxDataVersionErr       error
	execErrors              []schemaProbeQueryError
	queryErrors             []schemaProbeQueryError
	noUnfilledUsageCounters bool
}

var (
	schemaProbeRegisterOnce sync.Once
	schemaProbeStatesMu     sync.Mutex
	schemaProbeStates       = map[string]*schemaProbeState{}
)

func registerSchemaProbeDriver() {
	schemaProbeRegisterOnce.Do(func() {
		sql.Register("agentsview_schema_probe", schemaProbeDriver{})
	})
}

func newSchemaProbeDB(
	t *testing.T,
	existing map[string][]string,
) (*sql.DB, *schemaProbeState) {
	t.Helper()
	registerSchemaProbeDriver()

	state := &schemaProbeState{
		currentSchema:       "agentsview",
		existingColumnNames: existing,
	}
	name := t.Name()

	schemaProbeStatesMu.Lock()
	schemaProbeStates[name] = state
	schemaProbeStatesMu.Unlock()
	t.Cleanup(func() {
		schemaProbeStatesMu.Lock()
		delete(schemaProbeStates, name)
		schemaProbeStatesMu.Unlock()
	})

	db, err := sql.Open("agentsview_schema_probe", name)
	require.NoError(t, err, "open fake schema probe db")
	t.Cleanup(func() { db.Close() })
	return db, state
}

func (schemaProbeDriver) Open(name string) (driver.Conn, error) {
	schemaProbeStatesMu.Lock()
	state := schemaProbeStates[name]
	schemaProbeStatesMu.Unlock()
	return &schemaProbeConn{state: state}, nil
}

func (c *schemaProbeConn) Prepare(string) (driver.Stmt, error) {
	return nil, driver.ErrSkip
}

func (c *schemaProbeConn) Close() error { return nil }

func (c *schemaProbeConn) Begin() (driver.Tx, error) {
	return pricingProbeTx{}, nil
}

func (c *schemaProbeConn) ExecContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.execs = append(c.state.execs, query)
	c.state.execArgs = append(
		c.state.execArgs, append([]driver.NamedValue(nil), args...),
	)
	c.state.mu.Unlock()
	normalized := strings.ToLower(query)
	if strings.HasPrefix(strings.TrimSpace(normalized), "select") {
		for _, queryErr := range c.state.queryErrors {
			if strings.Contains(normalized, strings.ToLower(queryErr.contains)) {
				return nil, queryErr.err
			}
		}
	}
	if strings.Contains(normalized, "alter table") {
		c.state.mu.Lock()
		c.state.alterTableExecs = append(
			c.state.alterTableExecs, query,
		)
		c.state.mu.Unlock()
	}
	if strings.Contains(normalized, "insert into sync_metadata") &&
		len(args) > 0 {
		if key, ok := args[0].Value.(string); ok {
			c.state.mu.Lock()
			if c.state.syncMetadataKeys != nil {
				c.state.syncMetadataKeys[key] = true
			}
			c.state.mu.Unlock()
		}
	}
	for _, execErr := range c.state.execErrors {
		if strings.Contains(
			normalized,
			strings.ToLower(execErr.contains),
		) {
			return nil, execErr.err
		}
	}
	return driver.RowsAffected(0), nil
}

func (c *schemaProbeConn) QueryContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Rows, error) {
	normalized := strings.ToLower(query)
	c.state.mu.Lock()
	c.state.queries = append(c.state.queries, query)
	c.state.mu.Unlock()
	for _, queryErr := range c.state.queryErrors {
		if strings.Contains(
			normalized,
			strings.ToLower(queryErr.contains),
		) {
			return nil, queryErr.err
		}
	}
	switch {
	case strings.Contains(normalized, "select version()"):
		ver := c.state.serverVersion
		if ver == "" {
			ver = "PostgreSQL 18"
		}
		return &schemaProbeRows{columns: []string{"version"}, values: [][]driver.Value{{ver}}}, nil
	case strings.Contains(normalized, "pg_try_advisory_lock"):
		return &schemaProbeRows{columns: []string{"ok"}, values: [][]driver.Value{{!c.state.advisoryLockBusy}}}, nil
	case strings.Contains(normalized, "pg_advisory_unlock"):
		return &schemaProbeRows{columns: []string{"ok"}, values: [][]driver.Value{{true}}}, nil
	case strings.Contains(normalized, "from pg_extension") && strings.Contains(normalized, "pg_trgm"):
		return &schemaProbeRows{columns: []string{"nspname"}, values: [][]driver.Value{{"public"}}}, nil
	case strings.Contains(normalized, "from pg_index i"):
		if len(args) >= 2 {
			if name, ok := args[1].Value.(string); ok {
				c.state.mu.Lock()
				invalid := c.state.invalidIndexes[name]
				exists := c.state.existingIndexes[name]
				c.state.mu.Unlock()
				if invalid {
					return &schemaProbeRows{columns: []string{"indisvalid"}, values: [][]driver.Value{{false}}}, nil
				}
				if exists {
					return &schemaProbeRows{columns: []string{"indisvalid"}, values: [][]driver.Value{{true}}}, nil
				}
			}
		}
		return &schemaProbeRows{columns: []string{"indisvalid"}}, nil
	case strings.Contains(normalized, "has_schema_privilege"):
		return &schemaProbeRows{columns: []string{"usable"}, values: [][]driver.Value{{true}}}, nil
	case strings.Contains(normalized, "insert into insights default values"):
		return &schemaProbeRows{columns: []string{"id"}, values: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(normalized, "deletion_cause = 'source_missing'"):
		return &schemaProbeRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{c.state.hasLegacySourceMissing}},
		}, nil
	case strings.Contains(normalized, "information_schema.tables"):
		name := ""
		if len(args) > 0 {
			if v, ok := args[0].Value.(string); ok {
				name = v
			}
		}
		if c.state.existingTables[name] {
			return &schemaProbeRows{
				columns: []string{"exists"},
				values:  [][]driver.Value{{int64(1)}},
			}, nil
		}
		return &schemaProbeRows{columns: []string{"exists"}}, nil
	case strings.Contains(normalized, "pg_indexes"):
		name := ""
		if len(args) > 0 {
			if v, ok := args[0].Value.(string); ok {
				name = v
			}
		}
		if strings.HasPrefix(normalized, "select exists") {
			return &schemaProbeRows{
				columns: []string{"exists"},
				values:  [][]driver.Value{{c.state.existingIndexes[name]}},
			}, nil
		}
		if c.state.existingIndexes[name] {
			return &schemaProbeRows{
				columns: []string{"exists"},
				values:  [][]driver.Value{{int64(1)}},
			}, nil
		}
		return &schemaProbeRows{columns: []string{"exists"}}, nil
	case strings.Contains(normalized, "information_schema.columns"):
		c.state.mu.Lock()
		c.state.informationQueries++
		c.state.mu.Unlock()
		if strings.Contains(normalized, "select table_name, column_name, data_type") {
			return &schemaProbeRows{columns: []string{"table_name", "column_name", "data_type"}}, nil
		}
		if strings.Contains(normalized, "select exists") || strings.Contains(normalized, "data_type = 'bigint'") {
			return &schemaProbeRows{
				columns: []string{"exists"},
				values:  [][]driver.Value{{true}},
			}, nil
		}
		var values [][]driver.Value
		for table, columns := range c.state.existingColumnNames {
			for _, column := range columns {
				values = append(values, []driver.Value{
					table, column,
				})
			}
		}
		return &schemaProbeRows{
			columns: []string{"table_name", "column_name"},
			values:  values,
		}, nil
	case strings.Contains(normalized, "select value from sync_metadata"):
		return &schemaProbeRows{
			columns: []string{"value"},
		}, nil
	case strings.Contains(normalized, "max(data_version)"):
		if c.state.maxDataVersionErr != nil {
			return nil, c.state.maxDataVersionErr
		}
		return &schemaProbeRows{
			columns: []string{"max"},
			values:  [][]driver.Value{{int64(c.state.maxDataVersion)}},
		}, nil
	case strings.Contains(normalized, "select id, first_message"):
		return &schemaProbeRows{
			columns: []string{
				"id", "first_message",
				"user_message_count", "is_automated",
			},
		}, nil
	case strings.Contains(normalized, "from source_project_identity_observations") &&
		strings.Contains(normalized, "select project"):
		return &schemaProbeRows{
			columns: []string{
				"project", "machine", "root_path", "git_remote",
				"git_remote_name", "worktree_name", "worktree_root_path",
				"observed_at", "normalized_remote", "key_source", "key",
			},
		}, nil
	case strings.Contains(normalized, "select exists") &&
		strings.Contains(normalized, "from sync_metadata"):
		done := true
		if c.state.syncMetadataKeys != nil {
			key := ""
			if len(args) > 0 {
				if v, ok := args[0].Value.(string); ok {
					key = v
				}
			}
			done = c.state.syncMetadataKeys[key]
		}
		return &schemaProbeRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{done}},
		}, nil
	case strings.Contains(normalized, "select exists") && strings.Contains(normalized, "usage_output_tokens is null"):
		c.state.mu.Lock()
		noUnfilled := c.state.noUnfilledUsageCounters
		c.state.mu.Unlock()
		return &schemaProbeRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{!noUnfilled}},
		}, nil
	case strings.Contains(normalized, "select exists"):
		return &schemaProbeRows{
			columns: []string{"exists"},
			values:  [][]driver.Value{{true}},
		}, nil
	default:
		return &schemaProbeRows{columns: []string{"empty"}}, nil
	}
}

func (r *schemaProbeRows) Columns() []string { return r.columns }

func (r *schemaProbeRows) Close() error { return nil }

func (r *schemaProbeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}

func (s *schemaProbeState) informationQueryCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.informationQueries
}

func (s *schemaProbeState) alterTableExecCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.alterTableExecs)
}

func (s *schemaProbeState) alterTableSQL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.alterTableExecs, "\n")
}

func (s *schemaProbeState) execCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.execs)
}

func (s *schemaProbeState) executedSQL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.execs, "\n")
}

func (s *schemaProbeState) queriedSQL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.queries, "\n")
}

func (s *schemaProbeState) execArgValueSeen(value string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, args := range s.execArgs {
		for _, arg := range args {
			if got, ok := arg.Value.(string); ok && got == value {
				return true
			}
		}
	}
	return false
}

func TestEnsureSchemaBatchesColumnIntrospection(t *testing.T) {
	existing := map[string][]string{
		"sessions": {
			"owner_marker",
			"created_at", "deleted_at",
			"total_output_tokens", "peak_context_tokens",
			"has_total_output_tokens",
			"has_peak_context_tokens", "is_automated",
			"tool_failure_signal_count", "tool_retry_count",
			"edit_churn_count", "consecutive_failure_max",
			"outcome", "outcome_confidence",
			"ended_with_role", "final_failure_streak",
			"signals_pending_since", "compaction_count",
			"mid_task_compaction_count",
			"context_pressure_max", "health_score",
			"health_grade", "has_tool_calls",
			"has_context_data", "data_version", "cwd",
			"quality_signal_version", "short_prompt_count",
			"unstructured_start",
			"missing_success_criteria_count",
			"missing_verification_count",
			"duplicate_prompt_count", "no_code_context_count",
			"runaway_tool_loop_count",
			"git_branch", "source_session_id",
			"source_version", "parser_malformed_lines",
			"is_truncated",
		},
		"messages": {
			"model", "token_usage", "context_tokens",
			"output_tokens", "has_context_tokens",
			"has_output_tokens", "claude_message_id",
			"claude_request_id", "source_type",
			"source_subtype", "source_uuid",
			"source_parent_uuid", "is_sidechain",
			"is_compact_boundary", "thinking_text", "dialogue_text",
		},
		"tool_calls": {
			"call_index",
		},
	}
	db, state := newSchemaProbeDB(t, existing)

	require.NoError(t, EnsureSchema(t.Context(), db, "agentsview"))

	assert.Equal(t, 3, state.informationQueryCount(),
		"information_schema.columns queries")
}

func TestEnsureSchemaMigratesSessionDeletionCause(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"owner_marker", "created_at", "deleted_at",
			"source_display_name", "source_deleted_at",
			"total_output_tokens", "peak_context_tokens",
			"has_total_output_tokens", "has_peak_context_tokens",
			"is_automated", "tool_failure_signal_count", "tool_retry_count",
			"edit_churn_count", "consecutive_failure_max", "outcome",
			"outcome_confidence", "ended_with_role", "final_failure_streak",
			"signals_pending_since", "compaction_count",
			"mid_task_compaction_count", "context_pressure_max", "health_score",
			"health_grade", "has_tool_calls", "has_context_data", "data_version",
			"cwd", "quality_signal_version", "short_prompt_count",
			"unstructured_start", "missing_success_criteria_count",
			"missing_verification_count", "duplicate_prompt_count",
			"no_code_context_count", "runaway_tool_loop_count", "git_branch",
			"source_session_id", "source_version", "parser_malformed_lines",
			"is_truncated", "termination_status", "secret_leak_count",
			"secrets_rules_version", "session_name",
		},
		"messages": {
			"model", "token_usage", "context_tokens", "output_tokens",
			"has_context_tokens", "has_output_tokens", "claude_message_id",
			"claude_request_id", "source_type", "source_subtype", "source_uuid",
			"source_parent_uuid", "is_sidechain", "is_compact_boundary",
			"thinking_text", "dialogue_text",
		},
		"tool_calls": {"call_index", "file_path"},
	})

	require.NoError(t, EnsureSchema(t.Context(), pg, "agentsview"))

	assert.Contains(t, state.alterTableSQL(),
		"ADD COLUMN IF NOT EXISTS deletion_cause TEXT")
}

func TestEnsureSchemaBackfillsCurationBaselinesWhenAdded(t *testing.T) {
	existing := map[string][]string{
		"sessions": {
			"owner_marker",
			"created_at", "deleted_at", "display_name",
			"total_output_tokens", "peak_context_tokens",
			"has_total_output_tokens",
			"has_peak_context_tokens", "is_automated",
			"tool_failure_signal_count", "tool_retry_count",
			"edit_churn_count", "consecutive_failure_max",
			"outcome", "outcome_confidence",
			"ended_with_role", "final_failure_streak",
			"signals_pending_since", "compaction_count",
			"mid_task_compaction_count",
			"context_pressure_max", "health_score",
			"health_grade", "has_tool_calls",
			"has_context_data", "data_version", "cwd",
			"quality_signal_version", "short_prompt_count",
			"unstructured_start",
			"missing_success_criteria_count",
			"missing_verification_count",
			"duplicate_prompt_count", "no_code_context_count",
			"runaway_tool_loop_count",
			"git_branch", "source_session_id",
			"source_version", "parser_malformed_lines",
			"is_truncated", "termination_status",
			"secret_leak_count", "secrets_rules_version",
			"session_name",
		},
		"messages": {
			"model", "token_usage", "context_tokens",
			"output_tokens", "has_context_tokens",
			"has_output_tokens", "claude_message_id",
			"claude_request_id", "source_type",
			"source_subtype", "source_uuid",
			"source_parent_uuid", "is_sidechain",
			"is_compact_boundary", "thinking_text", "dialogue_text",
		},
		"tool_calls": {
			"call_index", "file_path",
		},
	}
	pg, state := newSchemaProbeDB(t, existing)

	require.NoError(t, EnsureSchema(t.Context(), pg, "agentsview"))

	executed := strings.ToLower(state.executedSQL())
	assert.Contains(t, executed,
		"set source_display_name = display_name")
	assert.Contains(t, executed,
		"where source_display_name is null")
	assert.Contains(t, executed,
		"set source_deleted_at = deleted_at")
	assert.Contains(t, executed,
		"where source_deleted_at is null")
}

func TestEnsureSchemaRetriesCurationBaselineBackfillUntilMarked(t *testing.T) {
	existing := map[string][]string{
		"sessions": {
			"source_display_name",
			"source_deleted_at",
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"has_context_tokens",
			"has_output_tokens",
		},
	}
	pg, state := newSchemaProbeDB(t, existing)
	state.syncMetadataKeys = map[string]bool{
		tokenCoverageRepairMetadataKey: true,
	}

	require.NoError(t, EnsureSchema(t.Context(), pg, "agentsview"))

	executed := strings.ToLower(state.executedSQL())
	assert.Contains(t, executed,
		"set source_display_name = display_name")
	assert.Contains(t, executed,
		"set source_deleted_at = deleted_at")
	assert.True(t, state.execArgValueSeen("source_curation_baseline_backfill_v1"),
		"source curation backfill completion marker should be written")
}

func TestCheckDataVersionCompatRejectsNewerPGRows(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.maxDataVersion = localdb.CurrentDataVersion() + 10

	err := CheckDataVersionCompat(t.Context(), pg)

	require.Error(t, err, "newer PG data version must be rejected")
	assert.True(t, localdb.IsDataVersionTooNew(err),
		"expected too-new data version error")
}

func TestCheckDataVersionCompatAllowsMissingDataVersionColumn(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.maxDataVersionErr = &pgconn.PgError{Code: "42703", Message: `column "data_version" does not exist`}

	err := CheckDataVersionCompat(t.Context(), pg)

	require.NoError(t, err,
		"legacy PG schemas without sessions.data_version should migrate")
}

func TestEnsureSchemaChecksDataVersionBeforeDDL(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.maxDataVersion = localdb.CurrentDataVersion() + 10

	err := EnsureSchema(t.Context(), pg, "agentsview")

	require.Error(t, err, "newer PG data version must be rejected")
	assert.True(t, localdb.IsDataVersionTooNew(err),
		"expected too-new data version error")
	assert.Equal(t, 0, state.execCount(),
		"EnsureSchema must not mutate PG before data-version refusal")
}

func setPushSchemaProbeCurrent(state *schemaProbeState) {
	state.existingTables = map[string]bool{
		"retained_commit_links":                           true,
		"commit_links":                                    true,
		"model_pricing":                                   true,
		"model_pricing_bands":                             true,
		"genai_pricing":                                   true,
		"source_archives":                                 true,
		"source_project_identity_observations":            true,
		"source_project_identity_observation_scopes":      true,
		"source_session_project_identity_snapshots":       true,
		"source_session_project_identity_snapshot_scopes": true,
		"source_worktree_project_mappings":                true,
		"source_worktree_project_mapping_scopes":          true,
		"cursor_usage_events":                             true,
		"cursor_usage_conversations":                      true,
		"friction_findings":                               true,
		"friction_digests":                                true,
		"friction_digest_sessions":                        true,
		"friction_patterns":                               true,
		"friction_issue_links":                            true,
		"friction_filing_state":                           true,
		"diagnostic_events":                               true,
	}
	state.existingIndexes = map[string]bool{
		"idx_cursor_usage_events_dedup":        true,
		"idx_cursor_usage_conversations_dedup": true,
		"idx_tool_result_events_terminal":      true,
		"idx_sessions_id_tail":                 true,
		"idx_sessions_data_version":            true,
		"idx_sessions_parentless_workers":      true,
		"idx_sessions_source_missing":          true,
	}
}

func TestSyncEnsureSchemaSkipsLegacyDDLWhenSchemaCompatible(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	setPushSchemaProbeCurrent(state)
	syncer := &Sync{pg: pg, schema: "agentsview"}

	require.NoError(t, syncer.EnsureSchema(t.Context()))

	executed := strings.ToLower(state.executedSQL())
	assert.NotContains(t, executed, "create table if not exists sessions",
		"compatible PG schema must skip legacy table DDL")
	assert.NotContains(t, executed, "create index if not exists idx_sessions_parent",
		"compatible PG schema must skip legacy index DDL")
	assert.NotContains(t, executed, "alter index",
		"compatible PG schema must skip legacy index migrations")
	assert.Equal(t, 0, state.alterTableExecCount(),
		"compatible PG schema must not run column migrations")
	assert.Contains(t, executed, "create table if not exists raw_objects",
		"raw custody tables must be bootstrapped independently")
	assert.Contains(t, executed, "create index if not exists idx_raw_ingest_jobs_ready",
		"raw custody indexes must be bootstrapped independently")
	assert.Contains(t, executed, "insert into sync_metadata",
		"compatible PG schema must still run row-level data repairs")
}

func TestEnsureSchemaScrubsProjectIdentityGitRemoteCredentials(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.existingTables = map[string]bool{
		"retained_commit_links":                           true,
		"commit_links":                                    true,
		"model_pricing":                                   true,
		"model_pricing_bands":                             true,
		"genai_pricing":                                   true,
		"source_archives":                                 true,
		"source_project_identity_observations":            true,
		"source_project_identity_observation_scopes":      true,
		"source_session_project_identity_snapshots":       true,
		"source_session_project_identity_snapshot_scopes": true,
		"source_worktree_project_mappings":                true,
		"source_worktree_project_mapping_scopes":          true,
		"cursor_usage_events":                             true,
		"friction_findings":                               true,
		"friction_digests":                                true,
		"friction_digest_sessions":                        true,
		"friction_patterns":                               true,
		"friction_issue_links":                            true,
		"friction_filing_state":                           true,
		"diagnostic_events":                               true,
	}
	state.existingIndexes = map[string]bool{
		"idx_cursor_usage_events_dedup":   true,
		"idx_tool_result_events_terminal": true,
	}
	state.syncMetadataKeys = map[string]bool{
		sourceCurationBackfillMetadataKey: true,
		tokenCoverageRepairMetadataKey:    true,
	}
	syncer := &Sync{pg: pg, schema: "agentsview"}

	require.NoError(t, syncer.EnsureSchema(t.Context()))

	queried := strings.ToLower(state.queriedSQL())
	assert.Contains(t, queried, "source_project_identity_observations",
		"schema repair must touch project identity observations")
	assert.True(t,
		state.execArgValueSeen(projectIdentityRemoteScrubMetadataKey),
		"schema repair must store the scrub marker only after the scan")
}

func TestCheckSchemaCompatIgnoresPushOnlySchema(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{
		{contains: "prompt_evidence_discarded", err: &pgconn.PgError{Code: "42703", Message: `column "prompt_evidence_discarded" does not exist`}},
	}

	require.NoError(t, CheckSchemaCompat(t.Context(), pg),
		"read compatibility must not require push-only schema")
}

func TestCheckSchemaCompatRequiresMachineLabelMetadata(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from sync_metadata",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "sync_metadata" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "sync_metadata table missing required columns")
}

// Usage reads take message counters only from the stored columns, so a schema
// no current push has upgraded must fail the read check.
func TestCheckSchemaCompatRequiresMessageUsageCounters(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "usage_web_search_requests",
		err:      &pgconn.PgError{Code: "42703", Message: `column "usage_web_search_requests" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "messages table missing required columns")
}

func TestCheckSchemaCompatRequiresCurationBaselineColumns(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "source_display_name",
		err:      &pgconn.PgError{Code: "42703", Message: `column "source_display_name" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "sessions table missing curation columns")
}

func TestCheckSchemaCompatRequiresSessionColumns(t *testing.T) {
	for _, column := range []string{"deletion_cause", "external_parent_session_id"} {
		t.Run(column, func(t *testing.T) {
			pg, state := newSchemaProbeDB(t, nil)
			state.execErrors = []schemaProbeQueryError{{
				contains: column,
				err:      &pgconn.PgError{Code: "42703", Message: `column "` + column + `" does not exist`},
			}}
			err := CheckSchemaCompat(t.Context(), pg)
			require.ErrorContains(t, err, column)
		})
	}
}

func TestCheckSchemaCompatRequiresParserParentSessionID(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "parser_parent_session_id",
		err:      &pgconn.PgError{Code: "42703", Message: `column "parser_parent_session_id" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "sessions table missing required columns")
}

func TestCheckSchemaCompatRequiresUsageEventMicrodollars(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "cost_microdollars",
		err:      &pgconn.PgError{Code: "42703", Message: `column "cost_microdollars" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"usage_events table missing required columns")
}

func TestCheckSchemaCompatRequiresPlanUsage(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from session_plan_usage",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "session_plan_usage" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "session_plan_usage table missing required columns")
}

func TestCheckSchemaCompatRequiresMessageProviderID(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "provider_id",
		err:      &pgconn.PgError{Code: "42703", Message: `column "provider_id" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"messages table missing required columns")
}

func TestCheckSchemaCompatRequiresUsageEventProviderID(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "id, provider_id, cost_microdollars",
		err:      &pgconn.PgError{Code: "42703", Message: `column "provider_id" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"usage_events table missing required columns")
}

func TestCheckSchemaCompatRequiresModelPricingMicrodollarsWhenPresent(
	t *testing.T,
) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "input_microdollars_per_mtok",
		err:      &pgconn.PgError{Code: "42703", Message: `column "input_microdollars_per_mtok" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"model_pricing table missing required columns")
}

func TestCheckSchemaCompatAllowsMissingOptionalModelPricing(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from model_pricing",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "model_pricing" does not exist`},
	}}

	require.NoError(t, CheckSchemaCompat(t.Context(), pg))
}

func TestCheckSchemaCompatPropagatesModelPricingPermissionFailure(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from model_pricing",
		err:      &pgconn.PgError{Code: "42501", Message: `permission denied for table model_pricing`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"model_pricing table missing required columns")
	assert.Contains(t, err.Error(), "permission denied")
}

func TestCheckSchemaCompatRequiresExcludedSessions(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from excluded_sessions",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "excluded_sessions" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "excluded_sessions table missing")
}

func TestCheckSchemaCompatRequiresSessionAliases(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from session_aliases",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "session_aliases" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "session_aliases table missing")
}

func TestCheckSchemaCompatRequiresProjectIdentityObservations(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from source_project_identity_observations",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "source_project_identity_observations" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"source_project_identity_observations table missing required columns")
}

func TestCheckSchemaCompatRequiresSessionProjectIdentitySnapshots(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from source_session_project_identity_snapshots",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "source_session_project_identity_snapshots" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"source session project identity snapshots missing required columns")
}

func TestCheckSchemaCompatRequiresSourceArchives(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from source_archives",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "source_archives" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"source_archives table missing required columns")
}

func TestCheckSchemaCompatRequiresSessionProvenanceColumns(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "source_archive_id, source_database_generation, file_path",
		err:      &pgconn.PgError{Code: "42703", Message: `column "source_archive_id" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"sessions table missing provenance columns")
}

func TestCheckSchemaCompatRequiresWorktreeProjectMappings(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{
		contains: "from source_worktree_project_mappings",
		err:      &pgconn.PgError{Code: "42P01", Message: `relation "source_worktree_project_mappings" does not exist`},
	}}

	err := CheckSchemaCompat(t.Context(), pg)

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"source_worktree_project_mappings table missing required columns")
}

func TestSyncEnsureSchemaRunsDDLWhenPushMetadataMissing(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"has_context_tokens",
			"has_output_tokens",
		},
	})
	state.existingTables = map[string]bool{
		"commit_links":        true,
		"model_pricing":       true,
		"cursor_usage_events": true,
	}
	state.existingTables["retained_commit_links"] = true
	state.existingIndexes = map[string]bool{
		"idx_cursor_usage_events_dedup":   true,
		"idx_tool_result_events_terminal": true,
	}
	// Read-compatible with tables and index present, but the push-only
	// owner_marker column is absent, so the push fast path must fall back
	// to EnsureSchema.
	state.queryErrors = []schemaProbeQueryError{{
		contains: "owner_marker",
		err:      &pgconn.PgError{Code: "42703", Message: `column "owner_marker" does not exist`},
	}}
	syncer := &Sync{pg: pg, schema: "agentsview"}

	require.NoError(t, syncer.EnsureSchema(t.Context()))

	assert.Positive(t, state.execCount(),
		"missing push-only column must fall back to migration DDL")
}

func TestSyncEnsureSchemaRunsDDLWhenPushTableMissing(t *testing.T) {
	for _, missing := range []string{"model_pricing", "retained_commit_links", "cursor_usage_conversations"} {
		t.Run(missing, func(t *testing.T) {
			pg, state := newSchemaProbeDB(t, map[string][]string{
				"sessions": {
					"has_total_output_tokens",
					"has_peak_context_tokens",
				},
				"messages": {
					"has_context_tokens",
					"has_output_tokens",
				},
			})
			setPushSchemaProbeCurrent(state)
			require.True(t, pushSchemaCurrent(t.Context(), pg))
			delete(state.existingTables, missing)
			require.False(t, pushSchemaCurrent(t.Context(), pg))
			syncer := &Sync{pg: pg, schema: "agentsview"}

			require.NoError(t, syncer.EnsureSchema(t.Context()))

			assert.Positive(t, state.execCount(),
				"missing push-written table must fall back to migration DDL")
			assert.Contains(t, strings.ToLower(state.executedSQL()),
				"create table",
				"fallback must create missing push tables")
		})
	}
}

func TestCursorConversationSchemaCompatibility(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	setPushSchemaProbeCurrent(state)
	delete(state.existingIndexes, "idx_cursor_usage_conversations_dedup")
	require.False(t, pushSchemaCurrent(t.Context(), pg))
	state.queryErrors = []schemaProbeQueryError{{contains: "FROM cursor_usage_conversations", err: &pgconn.PgError{Code: "42703"}}}
	require.ErrorContains(t, CheckSchemaCompat(t.Context(), pg), "cursor_usage_conversations table missing required columns")
}

func TestSyncEnsureSchemaRunsDDLWhenMappingTableMissing(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"has_context_tokens",
			"has_output_tokens",
		},
	})
	// Read-compatible with every other push table and the dedup index
	// present, but source_worktree_project_mappings is absent: the push
	// fast path must fall back to EnsureSchema so mapping publication has
	// a table to write into.
	state.existingTables = map[string]bool{
		"retained_commit_links":                     true,
		"commit_links":                              true,
		"model_pricing":                             true,
		"model_pricing_bands":                       true,
		"genai_pricing":                             true,
		"source_archives":                           true,
		"source_project_identity_observations":      true,
		"source_session_project_identity_snapshots": true,
		"cursor_usage_events":                       true,
	}
	state.existingIndexes = map[string]bool{
		"idx_cursor_usage_events_dedup":   true,
		"idx_tool_result_events_terminal": true,
	}
	syncer := &Sync{pg: pg, schema: "agentsview"}

	require.NoError(t, syncer.EnsureSchema(t.Context()))

	assert.Positive(t, state.execCount(),
		"missing mapping table must fall back to migration DDL")
	assert.Contains(t, strings.ToLower(state.executedSQL()),
		"create table",
		"fallback must create the missing mapping table")
}

func TestSyncEnsureSchemaRunsDDLWhenDedupIndexMissing(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"has_context_tokens",
			"has_output_tokens",
		},
	})
	// Tables present but the cursor dedup unique index is absent, so the
	// read probe passes yet ON CONFLICT DO NOTHING would not dedup cursor
	// usage rows. The fast path must fall back to EnsureSchema.
	state.existingTables = map[string]bool{
		"commit_links":        true,
		"model_pricing":       true,
		"model_pricing_bands": true,
		"genai_pricing":       true,
		"cursor_usage_events": true,
	}
	state.existingTables["retained_commit_links"] = true
	syncer := &Sync{pg: pg, schema: "agentsview"}

	require.NoError(t, syncer.EnsureSchema(t.Context()))

	assert.Positive(t, state.execCount(),
		"missing dedup index must fall back to migration DDL")
	assert.Contains(t, strings.ToLower(state.executedSQL()),
		"idx_cursor_usage_events_dedup",
		"fallback must recreate the cursor dedup index")
}

func TestSyncEnsureSchemaRunsDDLWhenSchemaIncompatible(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"has_context_tokens",
			"has_output_tokens",
		},
	})
	state.queryErrors = []schemaProbeQueryError{{
		contains: "data_version",
		err:      &pgconn.PgError{Code: "42703", Message: `column "data_version" does not exist`},
	}}
	syncer := &Sync{pg: pg, schema: "agentsview"}

	require.NoError(t, syncer.EnsureSchema(t.Context()))

	assert.Positive(t, state.execCount(),
		"incompatible PG schema should fall back to migration DDL")
}

func TestEnsureSchemaCreatesAnalyticsCoveringIndexes(t *testing.T) {
	db, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"owner_marker",
			"total_output_tokens", "peak_context_tokens",
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"context_tokens", "output_tokens",
			"has_context_tokens", "has_output_tokens",
		},
		"tool_calls": {},
	})

	require.NoError(t, EnsureSchema(t.Context(), db, "agentsview"))

	sql := state.executedSQL()
	assert.Contains(t, sql,
		"CREATE INDEX IF NOT EXISTS idx_tool_calls_session_category")
	assert.Contains(t, sql,
		"CREATE INDEX IF NOT EXISTS idx_messages_velocity")
	assert.Contains(t, sql,
		"CREATE INDEX IF NOT EXISTS idx_messages_usage_covering")
	assert.Contains(t, sql,
		"DROP INDEX IF EXISTS idx_messages_usage_timestamp")
}

func TestEnsureSchemaCreatesSessionTraversalIndex(t *testing.T) {
	db, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"owner_marker",
			"total_output_tokens", "peak_context_tokens",
			"has_total_output_tokens",
			"has_peak_context_tokens",
		},
		"messages": {
			"context_tokens", "output_tokens",
			"has_context_tokens", "has_output_tokens",
		},
		"tool_calls": {},
	})

	require.NoError(t, EnsureSchema(t.Context(), db, "agentsview"))

	assert.Contains(t, state.executedSQL(),
		"CREATE INDEX IF NOT EXISTS idx_sessions_parent")
}

func TestEnsureSchemaGroupsMissingColumnMigrationsByTable(t *testing.T) {
	db, state := newSchemaProbeDB(t, map[string][]string{
		"sessions": {
			"owner_marker",
			"created_at", "deleted_at",
			"total_output_tokens", "peak_context_tokens",
			"has_total_output_tokens",
			"has_peak_context_tokens", "is_automated",
			"tool_failure_signal_count", "tool_retry_count",
			"edit_churn_count", "consecutive_failure_max",
			"outcome", "outcome_confidence",
			"ended_with_role", "final_failure_streak",
			"signals_pending_since", "compaction_count",
			"mid_task_compaction_count",
			"context_pressure_max", "health_score",
			"health_grade", "has_tool_calls",
			"has_context_data", "data_version", "cwd",
			"quality_signal_version", "short_prompt_count",
			"unstructured_start",
			"missing_success_criteria_count",
			"missing_verification_count",
			"duplicate_prompt_count", "no_code_context_count",
			"runaway_tool_loop_count",
			"git_branch", "source_session_id",
			"source_version", "parser_malformed_lines",
			"is_truncated",
		},
		"messages": {
			"model", "token_usage", "context_tokens",
			"output_tokens", "has_context_tokens",
			"has_output_tokens", "claude_message_id",
			"claude_request_id", "source_type",
			"source_subtype", "source_uuid",
		},
		"tool_calls": {
			"call_index", "file_path",
		},
		"model_pricing": {
			"cache_creation_1h_microdollars_per_mtok",
		},
		"model_pricing_bands": {
			"cache_creation_1h_microdollars_per_mtok",
		},
	})

	require.NoError(t, EnsureSchema(t.Context(), db, "agentsview"))

	// Ten tables have missing columns (commit_links: origin;
	// retained_commit_links: origin; source_worktree_project_mappings:
	// pattern; sessions: termination_status;
	// messages: source_parent_uuid, is_sidechain, is_compact_boundary,
	// thinking_text; usage_events: provider_id; cursor_usage_events: agent;
	// source_project_identity_observations: repository/worktree/checkout/remote
	// context; excluded_sessions: include_codex_pages; tool_calls: the tool
	// observation columns). Per-table batching means one ALTER each.
	// Already-present raw job columns are probed without issuing a redundant ALTER.
	assert.Equal(t, 10, state.alterTableExecCount(), "ALTER TABLE execs")
	assert.Contains(t, state.alterTableSQL(), "ADD COLUMN IF NOT EXISTS observed_outcome TEXT, ADD COLUMN IF NOT EXISTS observed_repeat TEXT, ADD COLUMN IF NOT EXISTS sequence_ending TEXT")
}

func TestServeSchemaErrorAsksForAGrantWhenReadIsDenied(t *testing.T) {
	denied := fmt.Errorf("session_plan_usage table missing required columns: %w",
		&pgconn.PgError{Code: "42501", Message: "permission denied for table session_plan_usage"})

	err := serveSchemaError(denied, "agentsview")

	require.ErrorIs(t, err, denied)
	assert.Contains(t, err.Error(), `GRANT USAGE ON SCHEMA "agentsview" TO <serve role>;`,
		"a denial on the schema itself needs USAGE, not only SELECT")
	assert.Contains(t, err.Error(), `GRANT SELECT ON ALL TABLES IN SCHEMA "agentsview" TO <serve role>;`)
	assert.NotContains(t, err.Error(), "Drop and recreate")
}

func TestServeSchemaErrorAsksForARebuildWhenColumnsAreMissing(t *testing.T) {
	missing := fmt.Errorf("session_plan_usage table missing required columns: %w",
		&pgconn.PgError{Code: "42703", Message: `column "credits" does not exist`})

	assert.Contains(t, serveSchemaError(missing, "agentsview").Error(), "Drop and recreate the PG schema")
}

func TestCheckSchemaCompatRequiresImageText(t *testing.T) {
	pg, state := newSchemaProbeDB(t, nil)
	state.execErrors = []schemaProbeQueryError{{contains: "from image_text", err: &pgconn.PgError{Code: "42P01", Message: "relation image_text does not exist"}}}
	require.ErrorContains(t, CheckSchemaCompat(t.Context(), pg), "image_text table missing required columns")
}
