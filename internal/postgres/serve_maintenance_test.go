package postgres

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureServeBaseSchemaSkipsHeavyIndexesAndBackfills(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{
		"sessions":          {"id", "project", "data_version"},
		"messages":          {"id", "session_id", "content"},
		"tool_calls":        {"id", "session_id"},
		"excluded_sessions": {"id", "include_codex_pages"},
	})

	_, err := EnsureServeBaseSchema(t.Context(), pg, "agentsview")
	require.NoError(t, err)

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	hasDialogueMarker := state.syncMetadataKeys["dialogue_dedupe_v1"]
	state.mu.Unlock()
	joined := strings.ToLower(strings.Join(execs, "\n"))
	joinedQueries := strings.ToLower(strings.Join(queries, "\n"))

	// Minimal schema/column DDL must still run so queries never hit missing tables/columns.
	assert.Contains(t, joined, "create schema if not exists")
	assert.Contains(t, joined, "add column if not exists")

	// Heavy index builds and O(N) backfills must stay off the pre-listen path.
	assert.NotContains(t, joined, "gin_trgm_ops", "GIN trigram indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "idx_messages_usage_covering", "partial indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "idx_sessions_data_version", "preparation indexes must not run in EnsureServeBaseSchema")
	assert.False(t, hasDialogueMarker, "dialogue dedupe must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "set dialogue_text = null", "dialogue dedupe UPDATE must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joinedQueries, "deletion_cause = 'source_missing'", "source_missing probe must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "deletion_cause = 'source_missing'", "source_missing repair must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "source_display_name = display_name", "source curation backfill must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "usage_output_tokens is null", "usage counter backfill must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "trg_sessions_automation_audit", "automation audit trigger install must not run in EnsureServeBaseSchema")
}

func TestCreateServeIndexesUsesConcurrentlyOnPostgres(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	require.NoError(t, createServeIndexesPG(t.Context(), pg, "agentsview"))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	state.mu.Unlock()

	joinedExecs := strings.ToLower(strings.Join(execs, "\n"))
	joinedQueries := strings.ToLower(strings.Join(queries, "\n"))

	assert.Contains(t, joinedQueries, "pg_try_advisory_lock")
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
	require.NoError(t, createServeIndexesPG(t.Context(), pg, "agentsview"))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	queries := append([]string(nil), state.queries...)
	state.mu.Unlock()

	joinedExecs := strings.ToLower(strings.Join(execs, "\n"))
	joinedQueries := strings.ToLower(strings.Join(queries, "\n"))

	assert.NotContains(t, joinedQueries, "pg_try_advisory_lock", "CockroachDB does not support pg_try_advisory_lock")
	assert.NotContains(t, joinedExecs, "concurrently", "CockroachDB uses standard online CREATE INDEX without CONCURRENTLY")
	assert.NotContains(t, joinedExecs, "pg_trgm", "CockroachDB does not support pg_trgm")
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
	require.NoError(t, createServeIndexesPG(t.Context(), pg, "agentsview"))

	state.mu.Lock()
	execs := append([]string(nil), state.execs...)
	state.mu.Unlock()
	assert.Empty(t, execs, "index pass must be skipped without error when advisory lock is held")
}

func TestRunServeMaintenanceRunsDataRepairsBeforeTrigramIndexes(t *testing.T) {
	pg, state := newSchemaProbeDB(t, map[string][]string{})
	require.NoError(t, RunServeMaintenance(t.Context(), pg, "agentsview", serveBaseSchemaResult{}))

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
