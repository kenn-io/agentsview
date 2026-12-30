package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestEnsureServeBaseSchemaSkipsHeavyIndexesAndBackfills(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions":          {"id", "project", "data_version"},
		"messages":          {"id", "session_id", "content"},
		"tool_calls":        {"id", "session_id"},
		"excluded_sessions": {"id", "include_codex_pages"},
	})

	base, err := EnsureServeBaseSchema(t.Context(), pg, "agentsview")
	require.NoError(t, err)
	assert.True(t, base.usageCountersPending, "populated archive without usage counter columns must mark usageCountersPending")

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	state.mu.Unlock()
	joined := strings.ToLower(strings.Join(execs, "\n"))
	joinedQueries := strings.ToLower(strings.Join(queries, "\n"))

	// Minimal schema/column DDL and curation baseline backfill must run before listen.
	assert.Contains(t, joined, "create schema if not exists")
	assert.Contains(t, joined, "add column if not exists")
	assert.Contains(t, joined, "create unique index if not exists idx_tool_calls_dedup")
	assert.Contains(t, joined, "source_display_name = display_name", "source curation baseline backfill must run synchronously before listen")

	// Non-unique secondary indexes, GIN trigram indexes, and O(N) backfills must stay off the pre-listen path.
	assert.NotContains(t, joined, "create index if not exists idx_messages_velocity", "core secondary indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "create index if not exists idx_tool_calls_session", "core secondary indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "create index if not exists idx_friction_findings_session", "friction secondary indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "gin_trgm_ops", "GIN trigram indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "idx_messages_usage_covering", "partial indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "idx_sessions_data_version", "preparation indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "set dialogue_text = null", "dialogue dedupe UPDATE must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joinedQueries, "deletion_cause = 'source_missing'", "source_missing probe must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "deletion_cause = 'source_missing'", "source_missing repair must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "usage_output_tokens is null", "usage counter backfill must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "trg_sessions_automation_audit", "automation audit trigger install must not run in EnsureServeBaseSchema")
}

func TestCreateServeIndexesUsesConcurrentlyOnPostgres(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	require.NoError(t, createServeBTreeIndexesPG(t.Context(), pg, "agentsview"))
	require.NoError(t, createServeTrigramIndexesPG(t.Context(), pg, "agentsview"))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	state.mu.Unlock()

	joinedExecs := strings.ToLower(strings.Join(execs, "\n"))
	joinedQueries := strings.ToLower(strings.Join(queries, "\n"))

	assert.Contains(t, joinedQueries, "pg_try_advisory_lock")
	assert.Contains(t, joinedExecs, "create index concurrently if not exists idx_messages_velocity")
	assert.Contains(t, joinedExecs, "create index concurrently if not exists idx_sessions_automation_audit")
	assert.Contains(t, joinedExecs, "create index concurrently if not exists idx_sessions_data_version")
	assert.Contains(t, joinedExecs, "create index concurrently if not exists idx_messages_usage_covering")
	assert.Contains(t, joinedExecs, "drop index concurrently if exists")
	for _, stmt := range execs {
		lower := strings.ToLower(stmt)
		if strings.Contains(lower, "create index ") {
			assert.Contains(t, lower, "concurrently", "every PG serve index build must be CONCURRENTLY: %s", stmt)
		}
	}
}

func TestCreateServeIndexesUsesOnlineIndexOnCockroachDB(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	state.serverVersion = "CockroachDB CCL v24.1.0"
	require.NoError(t, createServeBTreeIndexesPG(t.Context(), pg, "agentsview"))
	require.NoError(t, createServeTrigramIndexesPG(t.Context(), pg, "agentsview"))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	state.mu.Unlock()

	joinedExecs := strings.ToLower(strings.Join(execs, "\n"))
	joinedQueries := strings.ToLower(strings.Join(queries, "\n"))

	assert.NotContains(t, joinedQueries, "pg_try_advisory_lock", "CockroachDB does not support pg_try_advisory_lock")
	assert.NotContains(t, joinedExecs, "concurrently", "CockroachDB uses standard online CREATE INDEX without CONCURRENTLY")
	assert.NotContains(t, joinedExecs, "pg_trgm", "CockroachDB does not support pg_trgm")
	assert.Contains(t, joinedExecs, "create index if not exists idx_messages_velocity")
	assert.Contains(t, joinedExecs, "create index if not exists idx_sessions_data_version")
	assert.Contains(t, joinedExecs, "create index if not exists idx_messages_usage_covering")
}

func TestRepairLegacySourceMissingDeletionIfNeededSkipsUpdateWhenEmpty(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	require.NoError(t, repairLegacySourceMissingDeletionIfNeededPG(t.Context(), pg))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	state.mu.Unlock()

	assert.Contains(t, strings.ToLower(strings.Join(queries, "\n")), "deletion_cause = 'source_missing'")
	assert.Empty(t, execs, "no UPDATE should run when no legacy source_missing rows exist")
}

func TestRepairLegacySourceMissingDeletionRunsUpdateWhenRowsExist(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	state.hasLegacySourceMissing = true
	require.NoError(t, repairLegacySourceMissingDeletionIfNeededPG(t.Context(), pg))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	state.mu.Unlock()

	joined := strings.ToLower(strings.Join(execs, "\n"))
	assert.Contains(t, joined, "update sessions", "legacy source_missing rows must trigger UPDATE repair")
}

func TestCreateServeIndexesRecoversInvalidIndex(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	state.invalidIndexes = map[string]bool{
		"idx_sessions_data_version": true,
	}
	require.NoError(t, createServeBTreeIndexesPG(t.Context(), pg, "agentsview"))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	state.mu.Unlock()

	dropPos, createPos := -1, -1
	for i, stmt := range execs {
		lower := strings.ToLower(stmt)
		if strings.Contains(lower, "drop index concurrently if exists") && strings.Contains(lower, "idx_sessions_data_version") {
			dropPos = i
		}
		if strings.Contains(lower, "create index concurrently if not exists idx_sessions_data_version") {
			createPos = i
		}
	}
	assert.NotEqual(t, -1, dropPos, "invalid index must be dropped concurrently before rebuild")
	assert.NotEqual(t, -1, createPos, "invalid index must be rebuilt concurrently")
	assert.Less(t, dropPos, createPos)
}

func TestCreateServeIndexesSkipsWhenAdvisoryLockBusy(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	state.advisoryLockBusy = true
	require.ErrorIs(t, createServeBTreeIndexesPG(t.Context(), pg, "agentsview"), errServeIndexLockBusy)
	require.ErrorIs(t, createServeTrigramIndexesPG(t.Context(), pg, "agentsview"), errServeIndexLockBusy)
	require.ErrorIs(t, RunServeMaintenance(t.Context(), pg, "agentsview", serveBaseSchemaResult{}), errServeIndexLockBusy)

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	state.mu.Unlock()
	assert.Empty(t, execs, "maintenance must defer without running index or automation-audit DDL when advisory lock is held")
}

func TestRunServeMaintenanceRunsDataRepairsBeforeTrigramIndexes(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	usageReady := false
	require.NoError(t, runServeMaintenanceWithHooks(t.Context(), pg, "agentsview", serveBaseSchemaResult{}, func() {
		usageReady = true
	}))
	assert.True(t, usageReady, "onUsageCountersReady hook must fire once message usage counters finish")

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	state.mu.Unlock()

	btreePos, dialoguePos, trigramPos := -1, -1, -1
	for i, stmt := range execs {
		lower := strings.ToLower(stmt)
		if btreePos == -1 && strings.Contains(lower, "create index concurrently if not exists idx_sessions_data_version") {
			btreePos = i
		}
		if dialoguePos == -1 && strings.Contains(lower, "set dialogue_text = null") {
			dialoguePos = i
		}
		if trigramPos == -1 && strings.Contains(lower, "idx_messages_content_trgm") {
			trigramPos = i
		}
	}
	assert.NotEqual(t, -1, btreePos)
	assert.NotEqual(t, -1, dialoguePos)
	assert.NotEqual(t, -1, trigramPos)
	assert.Less(t, btreePos, dialoguePos, "B-tree indexes must precede data repairs")
	assert.Less(t, dialoguePos, trigramPos, "data repairs must precede slow GIN trigram index builds")
}

func TestPGStoreGuardsUsageAndActivityWhileCountersPending(t *testing.T) {
	ctx := t.Context()
	pg, _ := newSchemaProbeDB(t, map[string][]string{})
	store := &Store{pg: pg, ownedDB: pg}
	store.scheduleServeMaintenance("agentsview", serveBaseSchemaResult{usageCountersPending: true})

	_, err := store.GetDailyUsage(ctx, usagedb.UsageFilter{})
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.GetTopSessionsByCost(ctx, usagedb.UsageFilter{}, 10)
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.GetActivityReport(ctx, db.AnalyticsFilter{}, activity.Query{})
	require.ErrorIs(t, err, db.ErrDataPreparing)
	_, err = store.BuildActivityReportArtifacts(ctx, db.AnalyticsFilter{}, activity.Query{}, nil)
	require.ErrorIs(t, err, db.ErrDataPreparing)
}

func TestPGStoreStartBackgroundUnlocksUsageCountersWhileLockBusy(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	state.advisoryLockBusy = true
	state.existingIndexes = map[string]bool{
		"idx_messages_usage_counters_missing": true,
	}
	state.noUnfilledUsageCounters = true

	store := &Store{pg: pg, ownedDB: pg}
	store.scheduleServeMaintenance("agentsview", serveBaseSchemaResult{usageCountersPending: true})
	t.Cleanup(store.stopServeMaintenance)

	require.ErrorIs(t, store.checkUsageCountersReady(), db.ErrDataPreparing)
	store.StartBackground(t.Context())
	require.Eventually(t, func() bool {
		return store.checkUsageCountersReady() == nil
	}, 5*time.Second, 10*time.Millisecond,
		"re-probing unfilled counters during advisory-lock contention must unlock usage views once another server finishes backfilling")
}

func TestSplitServeDDLPreservesCommentsAndLiterals(t *testing.T) {
	sample := `
CREATE TABLE IF NOT EXISTS example (
	-- comment with semicolon; '' when none.
	id TEXT PRIMARY KEY,
	/* block /* nested ; */ comment */
	sep TEXT NOT NULL DEFAULT 'a;b',
	"col;name" TEXT NOT NULL DEFAULT $$x;y$$
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_example_unique ON example(id);
-- leading comment; still an index
CREATE INDEX IF NOT EXISTS idx_example_secondary ON example(sep);
`
	baseDDL, indexes := splitServeDDL(sample)
	require.Len(t, indexes, 1)
	assert.Equal(t, "idx_example_secondary", indexes[0].name)
	assert.Contains(t, indexes[0].ddl, "CREATE INDEX IF NOT EXISTS idx_example_secondary ON example(sep)")

	baseStmts := splitSQLStatementsPG(baseDDL)
	var nonEmpty []string
	for _, s := range baseStmts {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	require.Len(t, nonEmpty, 2)
	assert.Contains(t, nonEmpty[0], "-- comment with semicolon; '' when none.")
	assert.Contains(t, nonEmpty[0], "DEFAULT 'a;b'")
	assert.Contains(t, nonEmpty[0], "DEFAULT $$x;y$$")
	assert.Equal(t, "CREATE UNIQUE INDEX IF NOT EXISTS idx_example_unique ON example(id)", nonEmpty[1])

	// Verify production DDL splits cleanly without breaking comments or table statements.
	for name, ddl := range map[string]string{
		"coreDDL":           serveCoreBaseDDL,
		"frictionDDL":       serveFrictionBaseDDL,
		"frictionReviewDDL": serveFrictionReviewBaseDDL,
	} {
		stmts := splitSQLStatementsPG(ddl)
		count := 0
		for _, raw := range stmts {
			header := strings.ToUpper(stripLeadingSQLComments(raw))
			if header == "" {
				continue
			}
			count++
			assert.True(t,
				strings.HasPrefix(header, "CREATE TABLE ") ||
					strings.HasPrefix(header, "CREATE UNIQUE INDEX "),
				"%s emitted unexpected base DDL fragment: %q", name, header,
			)
		}
		assert.Positive(t, count, "%s must contain base DDL statements", name)
	}
}

func TestPrepareServeStoreReadOnlyGuardsIncompleteUsageCounters(t *testing.T) {
	readOnlyErr := &pgconn.PgError{Code: "42501", Message: "permission denied for schema agentsview"}

	t.Run("incomplete read-only mirror returns ErrDataPreparing until writer finishes backfill", func(t *testing.T) {
		ctx := t.Context()
		pg, state := newSchemaProbeDB(t, map[string][]string{})
		state.execErrors = []schemaProbeQueryError{
			{contains: "create schema", err: readOnlyErr},
		}
		state.queryErrors = []schemaProbeQueryError{
			{contains: "insert into insights", err: readOnlyErr},
		}
		state.existingIndexes = map[string]bool{
			"idx_messages_usage_counters_missing": true,
		}
		state.noUnfilledUsageCounters = false

		store := &Store{pg: pg, ownedDB: pg}
		store.runtimeState().serveMaintenance.retryBase = 10 * time.Millisecond
		t.Cleanup(store.stopServeMaintenance)

		require.NoError(t, prepareServeStore(ctx, store, "agentsview"))
		_, err := store.GetDailyUsage(ctx, usagedb.UsageFilter{})
		require.ErrorIs(t, err, db.ErrDataPreparing)
		_, err = store.GetActivityReport(ctx, db.AnalyticsFilter{}, activity.Query{})
		require.ErrorIs(t, err, db.ErrDataPreparing)

		store.StartBackground(ctx)
		// Simulate the writable server completing the backfill.
		state.mu.Lock()
		state.noUnfilledUsageCounters = true
		state.mu.Unlock()

		require.Eventually(t, func() bool {
			return store.checkUsageCountersReady() == nil
		}, 5*time.Second, 10*time.Millisecond,
			"read-only pg serve must clear ErrDataPreparing once the writer finishes backfilling usage counters")
	})

	t.Run("filled read-only mirror without partial index unlocks in background", func(t *testing.T) {
		ctx := t.Context()
		pg, state := newSchemaProbeDB(t, map[string][]string{})
		state.execErrors = []schemaProbeQueryError{
			{contains: "create schema", err: readOnlyErr},
		}
		state.queryErrors = []schemaProbeQueryError{
			{contains: "insert into insights", err: readOnlyErr},
		}
		state.noUnfilledUsageCounters = true

		store := &Store{pg: pg, ownedDB: pg}
		store.runtimeState().serveMaintenance.retryBase = 10 * time.Millisecond
		t.Cleanup(store.stopServeMaintenance)

		require.NoError(t, prepareServeStore(ctx, store, "agentsview"))
		store.StartBackground(ctx)
		require.Eventually(t, func() bool {
			return store.checkUsageCountersReady() == nil
		}, 5*time.Second, 10*time.Millisecond,
			"read-only pg serve must unlock when all usage counters are filled even if idx_messages_usage_counters_missing is absent")
	})

	t.Run("prepared read-only mirror serves usage immediately without guard", func(t *testing.T) {
		ctx := t.Context()
		pg, state := newSchemaProbeDB(t, map[string][]string{})
		state.execErrors = []schemaProbeQueryError{
			{contains: "create schema", err: readOnlyErr},
		}
		state.queryErrors = []schemaProbeQueryError{
			{contains: "insert into insights", err: readOnlyErr},
		}
		state.existingIndexes = map[string]bool{
			"idx_messages_usage_counters_missing": true,
		}
		state.noUnfilledUsageCounters = true

		store := &Store{pg: pg, ownedDB: pg}
		t.Cleanup(store.stopServeMaintenance)

		require.NoError(t, prepareServeStore(ctx, store, "agentsview"))
		require.NoError(t, store.checkUsageCountersReady())
	})
}
