//go:build pgtest

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/artifact"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawtest"
	"go.kenn.io/agentsview/internal/storage"
)

// TestRawParityColumnCoverage fails whenever a column is added to any of the
// nine persisted content tables in PostgreSQL without either wiring it into
// the parity loader/comparator or explicitly excluding it with a reason.
func TestRawParityColumnCoverage(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-parity-cols")

	accounted := map[string]map[string]bool{
		"sessions": {
			// Selected by scanRawParitySession (pgSessionCols + friction summary)
			"id": true, "project": true, "project_assigned": true, "machine": true,
			"agent": true, "agent_label": true, "entrypoint": true, "session_kind": true,
			"first_message": true, "display_name": true, "session_name": true,
			"created_at": true, "started_at": true, "ended_at": true,
			"message_count": true, "user_message_count": true,
			"parent_session_id": true, "parser_parent_session_id": true, "relationship_type": true,
			"total_output_tokens": true, "peak_context_tokens": true,
			"has_total_output_tokens": true, "has_peak_context_tokens": true,
			"is_automated":              true,
			"tool_failure_signal_count": true, "tool_retry_count": true,
			"edit_churn_count": true, "consecutive_failure_max": true,
			"outcome": true, "outcome_confidence": true,
			"ended_with_role": true, "final_failure_streak": true,
			"signals_pending_since": true,
			"compaction_count":      true, "mid_task_compaction_count": true,
			"context_pressure_max": true,
			"health_score":         true, "health_grade": true,
			"has_tool_calls": true, "has_context_data": true,
			"quality_signal_version": true,
			"short_prompt_count":     true, "unstructured_start": true,
			"missing_success_criteria_count": true, "missing_verification_count": true,
			"duplicate_prompt_count": true, "no_code_context_count": true,
			"runaway_tool_loop_count": true,
			"data_version":            true, "cwd": true, "git_branch": true,
			"source_session_id": true, "source_version": true,
			"group_key": true, "transcript_fidelity": true,
			"parser_malformed_lines": true, "is_truncated": true,
			"secret_leak_count": true, "secrets_rules_version": true,
			"deleted_at": true, "deletion_cause": true,
			"termination_status": true, "transcript_revision": true,
			"trash_includes_codex_pages": true, "pr_links": true, "labels": true,
			"file_path":      true,
			"friction_count": true, "friction_rules_version": true, "friction_hash": true,
			// Explicitly excluded PG-only transport/custody/curation/bookkeeping columns
			"tenant_id": true, "updated_at": true, "owner_marker": true,
			"provenance_kind": true, "raw_group_id": true, "raw_content_revision": true,
			"source_display_name": true, "source_deleted_at": true,
			"source_trash_includes_codex_pages": true,
			"source_archive_id":                 true, "source_database_generation": true,
			"prompt_evidence_discarded": true, "automation_audit_hash": true,
			"external_parent_session_id": true, "parser_relationship_type": true,
			"relationship_inferred": true, "spawn_linked": true,
		},
		"messages": {
			// Selected by pgMessageCols + usage counters
			"session_id": true, "ordinal": true, "role": true, "content": true,
			"thinking_text": true, "timestamp": true, "has_thinking": true,
			"has_tool_use": true, "content_length": true, "is_system": true,
			"model": true, "reasoning_effort": true, "token_usage": true,
			"context_tokens": true, "output_tokens": true, "provider_id": true,
			"has_context_tokens": true, "has_output_tokens": true,
			"claude_message_id": true, "claude_request_id": true,
			"source_type": true, "source_subtype": true, "prompt_source": true,
			"source_uuid": true, "source_parent_uuid": true,
			"is_sidechain": true, "is_compact_boundary": true,
			"usage_output_tokens": true, "usage_web_search_requests": true,
			// Explicitly excluded PG-only derived/tenant columns
			"tenant_id": true, "dialogue_text": true,
		},
		"tool_calls": {
			"id": true, "tenant_id": true, "session_id": true,
			"message_ordinal": true, "call_index": true, "tool_name": true,
			"category": true, "tool_use_id": true, "input_json": true,
			"skill_name": true, "file_path": true, "result_content_length": true,
			"result_content": true, "subagent_session_id": true,
			"observed_outcome": true, "observed_repeat": true, "sequence_ending": true,
		},
		"tool_result_events": {
			"id": true, "tenant_id": true, "session_id": true,
			"tool_call_message_ordinal": true, "call_index": true, "event_index": true,
			"tool_use_id": true, "agent_id": true, "subagent_session_id": true,
			"source": true, "status": true, "content": true, "content_length": true,
			"timestamp": true,
		},
		"usage_events": {
			"id": true, "tenant_id": true, "session_id": true,
			"message_ordinal": true, "source": true, "model": true, "provider_id": true,
			"input_tokens": true, "output_tokens": true,
			"cache_creation_input_tokens": true, "cache_read_input_tokens": true,
			"reasoning_tokens": true, "cost_microdollars": true,
			"cost_status": true, "cost_source": true, "occurred_at": true, "dedup_key": true,
		},
		"session_plan_usage": {
			"tenant_id": true, "session_id": true, "has_plan_usage": true,
			"data_as_of": true, "data_status": true, "usage_source": true,
			"weekly_percent": true, "five_hour_percent": true, "credits": true,
			"groups_json": true, "is_final": true, "outcome_kind": true,
			"outcome_at": true, "counted_under": true, "has_coverage": true,
			"last_capture_at": true, "uncaptured_turns": true,
		},
		"session_usage_totals": {
			"tenant_id": true, "session_id": true, "source": true,
			"subagent_scope": true, "cost_microdollars": true,
			"incomplete": true, "models_json": true,
		},
		"secret_findings": {
			"id": true, "tenant_id": true, "session_id": true,
			"rule_name": true, "confidence": true, "location_kind": true,
			"message_ordinal": true, "call_index": true, "event_index": true,
			"match_start": true, "match_end": true, "match_index": true,
			"redacted_match": true, "rules_version": true, "created_at": true,
		},
		"friction_findings": {
			"id": true, "tenant_id": true, "session_id": true,
			"kind": true, "detector": true, "message_ordinal": true,
			"call_index": true, "tool_name": true, "label": true,
			"text": true, "evidence": true, "title": true, "fingerprint": true,
			"occurred_at": true, "seq": true, "rules_version": true, "created_at": true,
		},
	}

	for table, cols := range accounted {
		rows, err := f.admin.QueryContext(
			t.Context(),
			`SELECT column_name FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2`,
			f.schema, table,
		)
		require.NoError(t, err)
		var actual []string
		for rows.Next() {
			var col string
			require.NoError(t, rows.Scan(&col))
			actual = append(actual, col)
			assert.Truef(t, cols[col], "table %s column %s is neither compared by raw parity nor explicitly excluded", table, col)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.NotEmpty(t, actual, "table %s must exist", table)
	}
}

func newReadOnlyRoleDB(
	t *testing.T, admin *sql.DB, dsn, schema, tenant string,
) *sql.DB {
	t.Helper()
	nonce := make([]byte, 8)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	role := schema + "_ro_" + hex.EncodeToString(nonce)
	pwBytes := make([]byte, 24)
	_, err = rand.Read(pwBytes)
	require.NoError(t, err)
	pw := hex.EncodeToString(pwBytes)

	_, err = admin.ExecContext(t.Context(),
		`CREATE ROLE "`+role+`" LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD '`+pw+`';`+
			`GRANT USAGE ON SCHEMA "`+schema+`" TO "`+role+`";`+
			`GRANT SELECT ON ALL TABLES IN SCHEMA "`+schema+`" TO "`+role+`"`,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, dropErr := admin.ExecContext(ctx,
			`REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA "`+schema+`" FROM "`+role+`";`+
				`REVOKE USAGE ON SCHEMA "`+schema+`" FROM "`+role+`";`+
				`DROP ROLE "`+role+`"`,
		)
		assert.NoError(t, dropErr)
	})

	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword(role, pw)
	var dbConn *sql.DB
	if tenant != "" {
		dbConn, err = OpenHosted(t.Context(), u.String(), schema, tenant, false)
	} else {
		dbConn, err = Open(t.Context(), u.String(), schema, false)
	}
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbConn.Close()) })
	return dbConn
}

func captureAndProjectToHosted(
	t *testing.T, f hostedFixture, version string, agent parser.AgentType, root string,
) string {
	t.Helper()
	metadata, err := NewHostedRawIngestStore(f.runtime, f.tenant, version)
	require.NoError(t, err)
	identity := rawIngestIdentity(t, f.tenant)
	credHash := make([]byte, 32)
	_, err = rand.Read(credHash)
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(
		t.Context(),
		`INSERT INTO raw_devices(device_id,display_name,credential_sha256,created_at) VALUES($1,'synthetic device',$2,clock_timestamp()) ON CONFLICT (tenant_id, device_id) DO NOTHING`,
		identity.DeviceID, credHash,
	)
	require.NoError(t, err)

	provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, sources.Complete)
	require.NotEmpty(t, sources.Sources)

	cpDir := t.TempDir()
	cp, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(cpDir, "checkpoint.db"), rawcheckpoint.Options{
		SpoolDir: filepath.Join(cpDir, "spool"), MaxOutboxBytes: 4 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cp.Close()) })
	require.NoError(t, cp.SetDevice(t.Context(), identity.DeviceID))

	repo, err := artifact.OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repo.Close()) })
	objects, err := rawsync.NewArtifactObjectStore(repo.Content())
	require.NoError(t, err)
	limits := rawsync.DefaultManifestLimits()
	service, err := rawsync.NewService(objects, metadata, limits, version)
	require.NoError(t, err)

	dispatch, err := rawderive.NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)
	sink, err := NewRawProjectionStore(t.Context(), f.runtime, RawProjectionOptions{Tenant: f.tenant})
	require.NoError(t, err)
	worker, err := rawderive.NewWorker(rawderive.WorkerConfig{
		Queue: metadata, Manifests: rawderive.ManifestLoader{Store: objects, Limits: limits},
		Materializer: rawderive.Materializer{Store: objects, BaseDir: t.TempDir(), MaxTotalBytes: 4 << 20},
		Parser:       dispatch, Projection: sink, Owner: "worker-parity", BatchSize: 1,
		LeaseDuration: time.Minute, HeartbeatInterval: 10 * time.Second, AttemptTimeout: time.Minute,
		RetryBase: time.Second, RetryMax: time.Minute, MaxAttempts: 3,
	})
	require.NoError(t, err)

	for _, source := range sources.Sources {
		capture, err := rawcapture.New(cp).Capture(t.Context(), provider, source)
		require.NoError(t, err)
		require.Equal(t, rawcapture.StatusCaptured, capture.Status)
		manifest, found, err := cp.FinalizeNextManifest(t.Context(), identity.DeviceID)
		require.NoError(t, err)
		require.True(t, found)
		for _, entry := range manifest.Entries {
			for _, obj := range entry.Objects {
				missing, err := service.MissingObjects(t.Context(), identity, agent, []rawsync.ObjectRef{obj})
				require.NoError(t, err)
				if len(missing) == 0 {
					continue
				}
				file, err := os.Open(cp.ObjectPath(obj))
				require.NoError(t, err)
				_, uploadErr := service.FinalizeObject(t.Context(), identity, agent, obj, file)
				require.NoError(t, file.Close())
				require.NoError(t, uploadErr)
			}
		}
		commit, err := service.CommitManifest(t.Context(), identity, manifest)
		require.NoError(t, err)
		require.NoError(t, cp.BindFinalizedCommit(t.Context(), identity.DeviceID, manifest.CaptureID, commit))
		_, err = cp.AcknowledgeGeneration(t.Context(), identity.DeviceID, manifest.CaptureID, commit)
		require.NoError(t, err)

		res, err := worker.RunBatch(t.Context())
		require.NoError(t, err)
		require.Equal(t, rawderive.BatchResult{Claimed: 1, Succeeded: 1}, res)
	}
	return identity.DeviceID
}

func newRandomParitySchema(t *testing.T, prefix string) string {
	t.Helper()
	nonce := make([]byte, 8)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	return prefix + "_" + hex.EncodeToString(nonce)
}

func TestCompareRawParityTwoSchemaEndToEnd(t *testing.T) {
	t.Parallel()
	dsn := testPGURL(t)
	const version = "parser-data-parity-v1"

	// 1. Provision separate legacy and hosted schemas.
	legacySchema := newRandomParitySchema(t, "legacy_parity")
	legacyAdmin, err := Open(t.Context(), dsn, legacySchema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, err := legacyAdmin.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+legacySchema+`" CASCADE`)
		assert.NoError(t, err)
		assert.NoError(t, legacyAdmin.Close())
	})
	require.NoError(t, EnsureSchema(t.Context(), legacyAdmin, legacySchema))

	hosted := newHostedFixture(t, "tenant-parity-e2e")

	// 2. Sync Claude (parent + child) and Codex (no SourceSessionID on main)
	// through the local oracle, push to legacy, and capture+derive to hosted.
	claudeRoot := t.TempDir()
	rawtest.Claude(t, claudeRoot)
	rawtest.ClaudeChild(t, claudeRoot)
	claudeOracle, claudeEngine := rawtest.Oracle(t, parser.AgentClaude, claudeRoot, "", "")
	require.Equal(t, 2, rawtest.SyncOracle(t, claudeEngine))

	codexRoot := t.TempDir()
	rawtest.CodexTools(t, codexRoot)
	codexOracle, codexEngine := rawtest.Oracle(t, parser.AgentCodex, codexRoot, "", "")
	require.Equal(t, 1, rawtest.SyncOracle(t, codexEngine))

	for _, oracle := range []*db.DB{claudeOracle, codexOracle} {
		syncer, err := New(t.Context(), dsn, legacySchema, oracle, "capture-device", false, storage.PusherOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, syncer.Close()) })
		_, err = syncer.Push(t.Context(), true, nil)
		require.NoError(t, err)
	}

	captureAndProjectToHosted(t, hosted, version, parser.AgentClaude, claudeRoot)
	captureAndProjectToHosted(t, hosted, version, parser.AgentCodex, codexRoot)

	// Add identical session_usage_totals row on both sides to prove total-row parity.
	var hostedClaudeID string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT b.session_id FROM raw_session_branches b WHERE b.member_id = $1 AND b.active`,
		rawtest.ClaudeID,
	).Scan(&hostedClaudeID))
	total := &db.SessionUsageTotal{
		Source:        "claude-cost-state",
		SubagentScope: "included",
		Cost:          &money.Money{Microdollars: 9900},
		Models: []db.SessionUsageTotalModel{
			{Model: "claude-sonnet", InputTokens: 10, OutputTokens: 20, Cost: &money.Money{Microdollars: 9900}},
		},
	}
	require.NoError(t, insertSessionUsageTotal(t.Context(), legacyAdmin, rawtest.ClaudeID, total))
	require.NoError(t, insertSessionUsageTotal(t.Context(), hosted.runtime, hostedClaudeID, total))

	// Open least-privilege SELECT-only roles on both schemas.
	legacyRO := newReadOnlyRoleDB(t, legacyAdmin, dsn, legacySchema, "")
	hostedRO := newReadOnlyRoleDB(t, hosted.admin, dsn, hosted.schema, hosted.tenant)

	// 3. Verify clean pass across both schemas with read-only roles.
	report, err := CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.True(t, report.Pass, "discrepancies: %+v, readiness: %+v", report.Discrepancies, report.Readiness)
	assert.Equal(t, RawParityCounts{Equal: 3}, report.Counts)
	assert.Empty(t, report.Discrepancies)

	// 4. Mutate a persisted session metadata field dropped by #2573 (git_branch).
	var origGitBranch string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(), `SELECT git_branch FROM sessions WHERE id = $1`, hostedClaudeID).Scan(&origGitBranch))
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET git_branch = 'drifted-branch' WHERE id = $1`, hostedClaudeID)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Equal(t, "differs", report.Discrepancies[0].Class)
	assert.Contains(t, report.Discrepancies[0].Differing, "sessions.git_branch")
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET git_branch = $2 WHERE id = $1`, hostedClaudeID, origGitBranch)
	require.NoError(t, err)

	// 4b. Malformed pr_links on hosted must not compare equal to empty.
	var origPRLinks string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(), `SELECT pr_links FROM sessions WHERE id = $1`, hostedClaudeID).Scan(&origPRLinks))
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET pr_links = 'broken' WHERE id = $1`, hostedClaudeID)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "sessions.pr_links")
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET pr_links = $2 WHERE id = $1`, hostedClaudeID, origPRLinks)
	require.NoError(t, err)

	// 4c. Persisted message usage counters (usage_web_search_requests) and friction_count are detected.
	var origWebSearch sql.NullInt64
	require.NoError(t, hosted.admin.QueryRowContext(t.Context(),
		`SELECT usage_web_search_requests FROM "`+hosted.schema+`".messages WHERE session_id = $1 AND ordinal = 0`, hostedClaudeID,
	).Scan(&origWebSearch))
	_, err = hosted.admin.ExecContext(t.Context(),
		`UPDATE "`+hosted.schema+`".messages SET usage_web_search_requests = 99 WHERE session_id = $1 AND ordinal = 0`, hostedClaudeID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "messages.usage_web_search_requests")
	_, err = hosted.admin.ExecContext(t.Context(),
		`UPDATE "`+hosted.schema+`".messages SET usage_web_search_requests = $2 WHERE session_id = $1 AND ordinal = 0`, hostedClaudeID, origWebSearch,
	)
	require.NoError(t, err)

	var origFrictionCount int
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(), `SELECT friction_count FROM sessions WHERE id = $1`, hostedClaudeID).Scan(&origFrictionCount))
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET friction_count = $2 WHERE id = $1`, hostedClaudeID, origFrictionCount+7)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "sessions.friction_count")
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET friction_count = $2 WHERE id = $1`, hostedClaudeID, origFrictionCount)
	require.NoError(t, err)

	// 4d. Quality signal version skew on an equal session surfaces in report-level Notes.
	var origQualityVer int
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(), `SELECT quality_signal_version FROM sessions WHERE id = $1`, hostedClaudeID).Scan(&origQualityVer))
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET quality_signal_version = $2 WHERE id = $1`, hostedClaudeID, origQualityVer+1)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.True(t, report.Pass)
	assert.Equal(t, 1, report.Notes["quality_signal_version_skew"])
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET quality_signal_version = $2 WHERE id = $1`, hostedClaudeID, origQualityVer)
	require.NoError(t, err)

	// 4e. Friction finding title and fingerprint are loaded and compared from PostgreSQL.
	var origFrictionVer string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(), `SELECT friction_rules_version FROM sessions WHERE id = $1`, hostedClaudeID).Scan(&origFrictionVer))
	legacyTitle := "[friction/correction] " + rawtest.ClaudeID + ": fix it"
	hostedTitle := "[friction/correction] " + hostedClaudeID + ": fix it"
	errTitle := "[friction/error] Bash: exit 1"
	insertFindings := func(targetDB *sql.DB, sid, corrTitle string) {
		t.Helper()
		_, execErr := targetDB.ExecContext(t.Context(), `DELETE FROM friction_findings WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		for _, row := range []struct {
			seq   int
			kind  string
			title string
			fp    string
		}{
			{0, string(friction.KindCorrection), corrTitle, friction.FingerprintTitle(corrTitle)},
			{1, string(friction.KindError), errTitle, friction.FingerprintTitle(errTitle)},
		} {
			_, execErr = targetDB.ExecContext(t.Context(),
				`INSERT INTO friction_findings
				(session_id, kind, detector, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
				VALUES ($1, $2, 'test', 'Bash', '', 'fix it', '', $3, $4, $5, $6)`,
				sid, row.kind, row.title, row.fp, row.seq, origFrictionVer,
			)
			require.NoError(t, execErr)
		}
		_, execErr = targetDB.ExecContext(t.Context(), `UPDATE sessions SET friction_count = 2 WHERE id = $1`, sid)
		require.NoError(t, execErr)
	}
	insertFindings(legacyAdmin, rawtest.ClaudeID, legacyTitle)
	insertFindings(hosted.runtime, hostedClaudeID, hostedTitle)

	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.True(t, report.Pass)

	_, err = hosted.runtime.ExecContext(t.Context(),
		`UPDATE friction_findings SET title = '', fingerprint = '' WHERE session_id = $1 AND seq = 0`,
		hostedClaudeID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "friction_findings.title")
	assert.Contains(t, report.Discrepancies[0].Differing, "friction_findings.fingerprint")

	_, err = legacyAdmin.ExecContext(t.Context(), `DELETE FROM friction_findings WHERE session_id = $1`, rawtest.ClaudeID)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), `DELETE FROM friction_findings WHERE session_id = $1`, hostedClaudeID)
	require.NoError(t, err)
	_, err = legacyAdmin.ExecContext(t.Context(), `UPDATE sessions SET friction_count = $2 WHERE id = $1`, rawtest.ClaudeID, origFrictionCount)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET friction_count = $2 WHERE id = $1`, hostedClaudeID, origFrictionCount)
	require.NoError(t, err)

	// 5. Mutate a hidden tool_calls column (file_path) on Codex session.
	var hostedCodexID string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT b.session_id FROM raw_session_branches b WHERE b.member_id = $1 AND b.active`,
		"codex:"+rawtest.CodexToolsID,
	).Scan(&hostedCodexID))
	var origFilePath sql.NullString
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT file_path FROM tool_calls WHERE session_id = $1 ORDER BY message_ordinal, call_index LIMIT 1`,
		hostedCodexID,
	).Scan(&origFilePath))
	_, err = hosted.runtime.ExecContext(t.Context(),
		`UPDATE tool_calls SET file_path = '/mutated/path.go' WHERE id = (SELECT id FROM tool_calls WHERE session_id = $1 ORDER BY message_ordinal, call_index LIMIT 1)`,
		hostedCodexID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "tool_calls.file_path")
	_, err = hosted.runtime.ExecContext(t.Context(),
		`UPDATE tool_calls SET file_path = $2 WHERE id = (SELECT id FROM tool_calls WHERE session_id = $1 ORDER BY message_ordinal, call_index LIMIT 1)`,
		hostedCodexID, origFilePath,
	)
	require.NoError(t, err)

	// 6. Delete only the session_usage_totals row on hosted -> detected.
	_, err = hosted.admin.ExecContext(t.Context(),
		`DELETE FROM "`+hosted.schema+`".session_usage_totals WHERE session_id = $1`, hostedClaudeID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Equal(t, []string{"session_usage_totals.present"}, report.Discrepancies[0].Differing)
	require.NoError(t, insertSessionUsageTotal(t.Context(), hosted.runtime, hostedClaudeID, total))

	// 7. Clear materialized parent_session_id while keeping raw_session_links -> detected.
	var hostedChildID string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT b.session_id FROM raw_session_branches b WHERE b.member_id = $1 AND b.active`,
		rawtest.ClaudeChildID,
	).Scan(&hostedChildID))
	var origParent sql.NullString
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT parent_session_id FROM sessions WHERE id = $1`, hostedChildID,
	).Scan(&origParent))
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = NULL WHERE id = $1`, hostedChildID)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "relationships.parent")
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = $2 WHERE id = $1`, hostedChildID, origParent)
	require.NoError(t, err)

	// 8. Break a source-owned parent link on hosted -> detected under relationships.parent.
	_, err = hosted.runtime.ExecContext(t.Context(),
		`DELETE FROM raw_session_links WHERE kind = 'parent' AND branch_id IN (SELECT branch_id FROM raw_session_branches WHERE session_id = $1)`,
		hostedChildID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "relationships.parent")

	// 9. Readiness detects non-projected (pending / failed) heads against real tables.
	_, err = hosted.admin.ExecContext(t.Context(),
		`UPDATE "`+hosted.schema+`".raw_ingest_jobs SET state = 'ready' WHERE state = 'complete' AND id = (SELECT id FROM "`+hosted.schema+`".raw_ingest_jobs WHERE state = 'complete' LIMIT 1)`,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	pendingSum := 0
	for _, r := range report.Readiness {
		pendingSum += r.Pending
	}
	assert.Equal(t, 1, pendingSum)

	_, err = hosted.admin.ExecContext(t.Context(),
		`UPDATE "`+hosted.schema+`".raw_ingest_jobs SET state = 'failed' WHERE state = 'ready'`,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	failedSum := 0
	for _, r := range report.Readiness {
		failedSum += r.Failed
	}
	assert.Equal(t, 1, failedSum)
}

func TestCompareRawParitySameSchemaAdopted(t *testing.T) {
	t.Parallel()
	dsn := testPGURL(t)
	const version = "parser-data-adopted-v1"

	// Start with a legacy schema, push a session, then adopt it as a hosted tenant.
	schema := newRandomParitySchema(t, "adopted_parity")
	admin, err := Open(t.Context(), dsn, schema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, err := admin.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
		assert.NoError(t, err)
		assert.NoError(t, admin.Close())
	})
	require.NoError(t, EnsureSchema(t.Context(), admin, schema))

	root := t.TempDir()
	rawtest.Claude(t, root)
	oracle, engine := rawtest.Oracle(t, parser.AgentClaude, root, "", "")
	require.Equal(t, 1, rawtest.SyncOracle(t, engine))

	syncer, err := New(t.Context(), dsn, schema, oracle, "capture-device", false, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), true, nil)
	require.NoError(t, err)

	const tenant = "tenant-adopted"
	require.NoError(t, EnsureHostedTenant(t.Context(), admin, schema, tenant))

	nonce := make([]byte, 8)
	_, err = rand.Read(nonce)
	require.NoError(t, err)
	role := schema + "_rt_" + hex.EncodeToString(nonce)
	pwBytes := make([]byte, 24)
	_, err = rand.Read(pwBytes)
	require.NoError(t, err)
	pw := hex.EncodeToString(pwBytes)
	_, err = admin.ExecContext(t.Context(),
		`CREATE ROLE "`+role+`" LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD '`+pw+`';`+
			`GRANT USAGE ON SCHEMA "`+schema+`" TO "`+role+`";`+
			`GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "`+schema+`" TO "`+role+`";`+
			`GRANT USAGE ON ALL SEQUENCES IN SCHEMA "`+schema+`" TO "`+role+`"`,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, dropErr := admin.ExecContext(ctx,
			`REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA "`+schema+`" FROM "`+role+`";`+
				`REVOKE ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA "`+schema+`" FROM "`+role+`";`+
				`REVOKE USAGE ON SCHEMA "`+schema+`" FROM "`+role+`";`+
				`DROP ROLE "`+role+`"`,
		)
		assert.NoError(t, dropErr)
	})
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword(role, pw)
	runtimeDB, err := OpenHosted(t.Context(), u.String(), schema, tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtimeDB.Close()) })

	f := hostedFixture{admin: admin, runtime: runtimeDB, schema: schema, tenant: tenant}
	captureAndProjectToHosted(t, f, version, parser.AgentClaude, root)

	// Verify adopted-schema parity works with a SELECT-only role in one shared tx.
	adoptedRO := newReadOnlyRoleDB(t, admin, dsn, schema, tenant)
	report, err := CompareRawParity(t.Context(), adoptedRO, adoptedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.True(t, report.Pass, "discrepancies: %+v", report.Discrepancies)
	assert.Equal(t, RawParityCounts{Equal: 1}, report.Counts)

	// Introduce drift and verify the reported raw_ids[0] opens unambiguously in HostedStore.
	_, err = runtimeDB.ExecContext(t.Context(), `UPDATE sessions SET git_branch = 'adopted-drift' WHERE provenance_kind = 'raw'`)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), adoptedRO, adoptedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	require.Len(t, report.Discrepancies[0].RawIDs, 1)

	hostedStore, err := NewHostedStore(t.Context(), u.String(), schema, tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hostedStore.Close()) })
	got, err := hostedStore.GetSession(t.Context(), report.Discrepancies[0].RawIDs[0])
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "adopted-drift", got.GitBranch)
}
