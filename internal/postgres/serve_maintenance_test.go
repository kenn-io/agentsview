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
	state.mu.Unlock()
	joined := strings.ToLower(strings.Join(execs, "\n"))

	// Minimal schema/column DDL must still run so queries never hit missing tables/columns.
	assert.Contains(t, joined, "create schema if not exists")
	assert.Contains(t, joined, "add column if not exists")

	// Heavy index builds and O(N) backfills must stay off the pre-listen path.
	assert.NotContains(t, joined, "gin_trgm_ops", "GIN trigram indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "idx_messages_usage_covering", "partial indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "idx_sessions_data_version", "preparation indexes must not run in EnsureServeBaseSchema")
	assert.NotContains(t, joined, "dialogue_dedupe_v1", "dialogue dedupe must not run in EnsureServeBaseSchema")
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
