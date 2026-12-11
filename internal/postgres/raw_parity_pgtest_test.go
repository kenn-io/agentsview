//go:build pgtest

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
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

// TestRawParityColumnCoverage proves two things against live PostgreSQL tables:
//  1. Every non-excluded column across all nine persisted content tables is
//     actually loaded and compared by CompareRawParity (mutating its value on
//     the hosted row produces the expected discrepancy path).
//  2. Every column present in information_schema.columns is either live-verified
//     above or listed in deliberateExclusions, so future schema migrations
//     cannot silently escape parity coverage.
func TestRawParityColumnCoverage(t *testing.T) {
	t.Parallel()
	dsn := testPGURL(t)
	const version = "parser-data-colcov-v1"

	// 1. Provision separate legacy and hosted schemas with one synced Claude session.
	legacySchema := newRandomParitySchema(t, "legacy_colcov")
	legacyAdmin, err := Open(t.Context(), dsn, legacySchema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, dropErr := legacyAdmin.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+legacySchema+`" CASCADE`)
		assert.NoError(t, dropErr)
		assert.NoError(t, legacyAdmin.Close())
	})
	require.NoError(t, EnsureSchema(t.Context(), legacyAdmin, legacySchema))

	hosted := newHostedFixture(t, "tenant-parity-cols")

	claudeRoot := t.TempDir()
	rawtest.Claude(t, claudeRoot)
	claudeOracle, claudeEngine := rawtest.Oracle(t, parser.AgentClaude, claudeRoot, "", "")
	require.Equal(t, 1, rawtest.SyncOracle(t, claudeEngine))

	syncer, err := New(t.Context(), dsn, legacySchema, claudeOracle, "capture-device", false, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), true, nil)
	require.NoError(t, err)

	captureAndProjectToHosted(t, hosted, version, parser.AgentClaude, claudeRoot)

	var hostedID string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT b.session_id FROM raw_session_branches b WHERE b.member_id = $1 AND b.active`,
		rawtest.ClaudeID,
	).Scan(&hostedID))

	// 2. Seed deterministic baseline rows across all nine tables on both sides
	// so every non-excluded column has a real value to mutate.
	seedSide := func(targetDB *sql.DB, sid string) {
		t.Helper()
		_, execErr := targetDB.ExecContext(t.Context(), `
			UPDATE sessions SET
				project = 'colcov-proj',
				agent_label = 'Claude Code',
				entrypoint = 'cli',
				session_kind = 'interactive',
				first_message = 'hello colcov',
				started_at = '2026-06-01T12:00:00Z',
				ended_at = '2026-06-01T12:05:00Z',
				message_count = 1,
				user_message_count = 1,
				relationship_type = '',
				total_output_tokens = 100,
				peak_context_tokens = 1000,
				has_total_output_tokens = true,
				has_peak_context_tokens = true,
				is_automated = false,
				tool_failure_signal_count = 1,
				tool_retry_count = 2,
				edit_churn_count = 3,
				consecutive_failure_max = 1,
				outcome = 'completed',
				outcome_confidence = 'high',
				ended_with_role = 'assistant',
				final_failure_streak = 0,
				signals_pending_since = NULL,
				compaction_count = 1,
				mid_task_compaction_count = 0,
				context_pressure_max = 0.5,
				health_score = 90,
				health_grade = 'A',
				has_tool_calls = true,
				has_context_data = true,
				quality_signal_version = 3,
				short_prompt_count = 1,
				unstructured_start = false,
				missing_success_criteria_count = 0,
				missing_verification_count = 1,
				duplicate_prompt_count = 0,
				no_code_context_count = 0,
				runaway_tool_loop_count = 0,
				cwd = '/work/colcov',
				git_branch = 'main',
				source_session_id = 'colcov-src-1',
				forked_from_session_id = $2,
				source_version = '2.0.0',
				group_key = 'grp-colcov',
				transcript_fidelity = 'full',
				parser_malformed_lines = 0,
				is_truncated = false,
				secret_leak_count = 1,
				secrets_rules_version = 'sec-v1',
				termination_status = 'completed',
				pr_links = '[{"url":"https://github.com/org/repo/pull/1","repo":"org/repo","number":1,"host":"github.com"}]',
				friction_count = 1,
				friction_rules_version = 'fric-v1'
			WHERE id = $1`, sid, rawtest.ClaudeID)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO messages (
				session_id, ordinal, role, content, thinking_text, timestamp,
				has_thinking, has_tool_use, content_length, is_system, model,
				reasoning_effort, token_usage, context_tokens, output_tokens,
				usage_output_tokens, usage_web_search_requests, provider_id,
				has_context_tokens, has_output_tokens, claude_message_id,
				claude_request_id, source_type, source_subtype, prompt_source,
				source_uuid, source_parent_uuid, is_sidechain, is_compact_boundary
			) VALUES (
				$1, 0, 'assistant', 'hello', 'think', '2026-06-01T12:00:01Z',
				true, true, 5, false, 'claude-opus',
				'high', '{"a":1}', 500, 100,
				100, 1, 'anthropic',
				true, true, 'cmsg-1',
				'creq-1', 'assistant', 'text', 'interactive',
				'uuid-1', 'uuid-0', false, false
			)`, sid)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM tool_calls WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO tool_calls (
				session_id, message_ordinal, call_index, tool_name, category,
				tool_use_id, input_json, skill_name, file_path,
				result_content_length, result_content, subagent_session_id,
				observed_outcome, observed_repeat, sequence_ending
			) VALUES (
				$1, 0, 0, 'Bash', 'shell',
				'tu-1', '{"cmd":"ls"}', 'go', '/work/a.go',
				2, 'ok', NULL,
				'success', 'none', 'done'
			)`, sid)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM tool_result_events WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO tool_result_events (
				session_id, tool_call_message_ordinal, call_index, event_index,
				tool_use_id, agent_id, subagent_session_id, source, status,
				content, content_length, timestamp
			) VALUES (
				$1, 0, 0, 0,
				'tu-1', 'agent-1', NULL, 'tool_result', 'ok',
				'ok', 2, '2026-06-01T12:00:02Z'
			)`, sid)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM usage_events WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO usage_events (
				session_id, message_ordinal, source, model, provider_id,
				input_tokens, output_tokens, cache_creation_input_tokens,
				cache_read_input_tokens, reasoning_tokens, cost_microdollars,
				cost_status, cost_source, occurred_at, dedup_key
			) VALUES (
				$1, 0, 'assistant', 'claude-opus', 'anthropic',
				10, 20, 5,
				3, 2, 1500,
				'calculated', 'catalog', '2026-06-01T12:00:02Z', 'dk-1'
			)`, sid)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM session_plan_usage WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO session_plan_usage (
				session_id, has_plan_usage, data_as_of, data_status, usage_source,
				weekly_percent, five_hour_percent, credits, groups_json, is_final,
				outcome_kind, outcome_at, counted_under, has_coverage,
				last_capture_at, uncaptured_turns
			) VALUES (
				$1, true, '2026-06-01T12:05:00Z', 'complete', 'codex-cloud',
				12.5, 3.25, '4.50', '[{"model":"gpt-5"}]', true,
				'complete', '2026-06-01T12:05:00Z', '', true,
				'2026-06-01T12:05:00Z', 0
			)`, sid)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM session_usage_totals WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		require.NoError(t, insertSessionUsageTotal(t.Context(), targetDB, sid, &db.SessionUsageTotal{
			Source:        "claude-cost-state",
			SubagentScope: "included",
			Cost:          &money.Money{Microdollars: 4200},
			Incomplete:    false,
			Models: []db.SessionUsageTotalModel{
				{Model: "claude-opus", InputTokens: 10, OutputTokens: 20, Cost: &money.Money{Microdollars: 4200}},
			},
		}))

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM secret_findings WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO secret_findings (
				session_id, rule_name, confidence, location_kind, message_ordinal,
				call_index, event_index, match_start, match_end, match_index,
				redacted_match, rules_version
			) VALUES (
				$1, 'generic-token', 'high', 'message', 0,
				0, 0, 1, 5, 0,
				'tok_***', 'sec-v1'
			)`, sid)
		require.NoError(t, execErr)

		_, execErr = targetDB.ExecContext(t.Context(), `DELETE FROM friction_findings WHERE session_id = $1`, sid)
		require.NoError(t, execErr)
		errTitle := "[friction/error] Bash: exit 1"
		_, execErr = targetDB.ExecContext(t.Context(), `
			INSERT INTO friction_findings (
				session_id, kind, detector, message_ordinal, call_index,
				tool_name, label, text, evidence, title, fingerprint,
				occurred_at, seq, rules_version
			) VALUES (
				$1, 'error', 'tool.error', 0, 0,
				'Bash', 'lbl', 'exit 1', 'ev', $2, $3,
				'2026-06-01T12:00:03Z', 1, 'fric-v1'
			)`, sid, errTitle, friction.FingerprintTitle(errTitle))
		require.NoError(t, execErr)
	}
	seedSide(legacyAdmin, rawtest.ClaudeID)
	seedSide(hosted.runtime, hostedID)
	// The seeded fork source needs a source-owned link to resolve on hosted.
	_, err = hosted.runtime.ExecContext(t.Context(),
		`INSERT INTO raw_session_links (branch_id, kind, ordinal, call_index, event_index, target_alias)
		SELECT branch_id, 'forked_from', -1, -1, -1, $2 FROM raw_session_branches WHERE session_id = $1 AND active`,
		hostedID, rawtest.ClaudeID,
	)
	require.NoError(t, err)

	baseline, err := CompareRawParity(t.Context(), legacyAdmin, hosted.runtime, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	require.True(t, baseline.Pass, "seeded column-coverage baseline must pass: %+v", baseline.Discrepancies)

	verifiedCols := map[string]map[string]bool{
		"sessions":             {},
		"messages":             {},
		"tool_calls":           {},
		"tool_result_events":   {},
		"usage_events":         {},
		"session_plan_usage":   {},
		"session_usage_totals": {},
		"secret_findings":      {},
		"friction_findings":    {},
	}

	// checkMutation runs one SQL mutation on hosted, runs CompareRawParity,
	// confirms every expected diff path appears, marks each col verified ONLY
	// if its diff path was actually reported, and restores the hosted baseline.
	checkMutation := func(table, updateSQL string, colToDiff map[string]string) {
		t.Helper()
		_, execErr := hosted.runtime.ExecContext(t.Context(), updateSQL, hostedID)
		require.NoError(t, execErr, "mutating %s", table)
		rep, cmpErr := CompareRawParity(t.Context(), legacyAdmin, hosted.runtime, RawParityOptions{ProcessingVersion: version})
		require.NoError(t, cmpErr, "comparing %s", table)
		require.False(t, rep.Pass, "mutation on %s must fail parity", table)
		require.Len(t, rep.Discrepancies, 1, "mutation on %s expected 1 discrepancy", table)
		diffSet := make(map[string]bool, len(rep.Discrepancies[0].Differing))
		for _, d := range rep.Discrepancies[0].Differing {
			diffSet[d] = true
		}
		for col, wantDiff := range colToDiff {
			if assert.Truef(t, diffSet[wantDiff], "mutating %s.%s did not report %q (got %v)", table, col, wantDiff, rep.Discrepancies[0].Differing) {
				verifiedCols[table][col] = true
			}
		}
		seedSide(hosted.runtime, hostedID)
	}

	// 3. Exercise live PG loading + comparison for every non-excluded column.
	checkMutation("sessions", `
		UPDATE sessions SET
			project = 'changed-proj',
			agent_label = 'Changed',
			entrypoint = 'ide',
			session_kind = 'batch',
			first_message = 'changed msg',
			started_at = '2026-06-02T12:00:00Z',
			ended_at = '2026-06-02T12:05:00Z',
			message_count = 9,
			user_message_count = 9,
			relationship_type = 'subagent',
			total_output_tokens = 999,
			peak_context_tokens = 9999,
			has_total_output_tokens = false,
			has_peak_context_tokens = false,
			is_automated = true,
			tool_failure_signal_count = 9,
			tool_retry_count = 9,
			edit_churn_count = 9,
			consecutive_failure_max = 9,
			outcome = 'failed',
			outcome_confidence = 'low',
			ended_with_role = 'user',
			final_failure_streak = 9,
			compaction_count = 9,
			mid_task_compaction_count = 9,
			context_pressure_max = 0.9,
			health_score = 10,
			health_grade = 'F',
			has_tool_calls = false,
			has_context_data = false,
			short_prompt_count = 9,
			unstructured_start = true,
			missing_success_criteria_count = 9,
			missing_verification_count = 9,
			duplicate_prompt_count = 9,
			no_code_context_count = 9,
			runaway_tool_loop_count = 9,
			cwd = '/work/changed',
			git_branch = 'other',
			source_session_id = 'changed-src',
			forked_from_session_id = 'changed-fork',
			source_version = '9.9.9',
			group_key = 'grp-changed',
			transcript_fidelity = 'partial',
			parser_malformed_lines = 4,
			is_truncated = true,
			secret_leak_count = 7,
			termination_status = 'failed',
			pr_links = '[{"url":"https://github.com/org/repo/pull/2","repo":"org/repo","number":2,"host":"github.com"}]',
			friction_count = 7
		WHERE id = $1`,
		map[string]string{
			"project":                        "sessions.project",
			"agent_label":                    "sessions.agent_label",
			"entrypoint":                     "sessions.entrypoint",
			"session_kind":                   "sessions.session_kind",
			"first_message":                  "sessions.first_message",
			"started_at":                     "sessions.started_at",
			"ended_at":                       "sessions.ended_at",
			"message_count":                  "sessions.message_count",
			"user_message_count":             "sessions.user_message_count",
			"relationship_type":              "relationships.relationship_type",
			"total_output_tokens":            "sessions.total_output_tokens",
			"peak_context_tokens":            "sessions.peak_context_tokens",
			"has_total_output_tokens":        "sessions.has_total_output_tokens",
			"has_peak_context_tokens":        "sessions.has_peak_context_tokens",
			"is_automated":                   "sessions.is_automated",
			"tool_failure_signal_count":      "sessions.tool_failure_signal_count",
			"tool_retry_count":               "sessions.tool_retry_count",
			"edit_churn_count":               "sessions.edit_churn_count",
			"consecutive_failure_max":        "sessions.consecutive_failure_max",
			"outcome":                        "sessions.outcome",
			"outcome_confidence":             "sessions.outcome_confidence",
			"ended_with_role":                "sessions.ended_with_role",
			"final_failure_streak":           "sessions.final_failure_streak",
			"compaction_count":               "sessions.compaction_count",
			"mid_task_compaction_count":      "sessions.mid_task_compaction_count",
			"context_pressure_max":           "sessions.context_pressure_max",
			"health_score":                   "sessions.health_score",
			"health_grade":                   "sessions.health_grade",
			"has_tool_calls":                 "sessions.has_tool_calls",
			"has_context_data":               "sessions.has_context_data",
			"short_prompt_count":             "sessions.short_prompt_count",
			"unstructured_start":             "sessions.unstructured_start",
			"missing_success_criteria_count": "sessions.missing_success_criteria_count",
			"missing_verification_count":     "sessions.missing_verification_count",
			"duplicate_prompt_count":         "sessions.duplicate_prompt_count",
			"no_code_context_count":          "sessions.no_code_context_count",
			"runaway_tool_loop_count":        "sessions.runaway_tool_loop_count",
			"cwd":                            "sessions.cwd",
			"git_branch":                     "sessions.git_branch",
			"source_session_id":              "sessions.source_session_id",
			"forked_from_session_id":         "sessions.forked_from_session_id",
			"source_version":                 "sessions.source_version",
			"group_key":                      "sessions.group_key",
			"transcript_fidelity":            "sessions.transcript_fidelity",
			"parser_malformed_lines":         "sessions.parser_malformed_lines",
			"is_truncated":                   "sessions.is_truncated",
			"secret_leak_count":              "sessions.secret_leak_count",
			"termination_status":             "sessions.termination_status",
			"pr_links":                       "sessions.pr_links",
			"friction_count":                 "sessions.friction_count",
		},
	)
	checkMutation("sessions",
		`UPDATE sessions SET parent_session_id = 'ghost-parent' WHERE id = $1`,
		map[string]string{"parent_session_id": "relationships.parent"},
	)

	checkMutation("messages", `
		UPDATE messages SET
			role = 'user',
			content = 'changed',
			thinking_text = 'changed-think',
			timestamp = '2026-06-02T12:00:01Z',
			has_thinking = false,
			has_tool_use = false,
			content_length = 99,
			is_system = true,
			model = 'other-model',
			reasoning_effort = 'low',
			token_usage = '{"a":2}',
			context_tokens = 999,
			output_tokens = 999,
			provider_id = 'other-provider',
			has_context_tokens = false,
			has_output_tokens = false,
			claude_message_id = 'cmsg-2',
			claude_request_id = 'creq-2',
			source_type = 'user',
			source_subtype = 'other',
			prompt_source = 'batch',
			source_uuid = 'uuid-2',
			source_parent_uuid = 'uuid-9',
			is_sidechain = true,
			is_compact_boundary = true
		WHERE session_id = $1 AND ordinal = 0`,
		map[string]string{
			"role":                "messages.role",
			"content":             "messages.content",
			"thinking_text":       "messages.thinking_text",
			"timestamp":           "messages.timestamp",
			"has_thinking":        "messages.has_thinking",
			"has_tool_use":        "messages.has_tool_use",
			"content_length":      "messages.content_length",
			"is_system":           "messages.is_system",
			"model":               "messages.model",
			"reasoning_effort":    "messages.reasoning_effort",
			"token_usage":         "messages.token_usage",
			"context_tokens":      "messages.context_tokens",
			"output_tokens":       "messages.output_tokens",
			"provider_id":         "messages.provider_id",
			"has_context_tokens":  "messages.has_context_tokens",
			"has_output_tokens":   "messages.has_output_tokens",
			"claude_message_id":   "messages.claude_message_id",
			"claude_request_id":   "messages.claude_request_id",
			"source_type":         "messages.source_type",
			"source_subtype":      "messages.source_subtype",
			"prompt_source":       "messages.prompt_source",
			"source_uuid":         "messages.source_uuid",
			"source_parent_uuid":  "messages.source_parent_uuid",
			"is_sidechain":        "messages.is_sidechain",
			"is_compact_boundary": "messages.is_compact_boundary",
		},
	)
	// Verify persisted usage counters independently while output_tokens stays unchanged.
	checkMutation("messages",
		`UPDATE messages SET usage_output_tokens = 999 WHERE session_id = $1 AND ordinal = 0`,
		map[string]string{"usage_output_tokens": "messages.usage_output_tokens"},
	)
	checkMutation("messages",
		`UPDATE messages SET usage_web_search_requests = 9 WHERE session_id = $1 AND ordinal = 0`,
		map[string]string{"usage_web_search_requests": "messages.usage_web_search_requests"},
	)
	checkMutation("messages",
		`UPDATE messages SET ordinal = 5 WHERE session_id = $1 AND ordinal = 0`,
		map[string]string{"ordinal": "messages.ordinal"},
	)

	checkMutation("tool_calls", `
		UPDATE tool_calls SET
			tool_name = 'Edit',
			category = 'file',
			tool_use_id = 'tu-2',
			input_json = '{"cmd":"pwd"}',
			skill_name = 'rust',
			file_path = '/work/b.go',
			result_content_length = 99,
			result_content = 'err',
			subagent_session_id = 'ghost-sub',
			observed_outcome = 'failure',
			observed_repeat = 'retry',
			sequence_ending = 'aborted'
		WHERE session_id = $1 AND message_ordinal = 0 AND call_index = 0`,
		map[string]string{
			"tool_name":             "tool_calls.tool_name",
			"category":              "tool_calls.category",
			"tool_use_id":           "tool_calls.tool_use_id",
			"input_json":            "tool_calls.input_json",
			"skill_name":            "tool_calls.skill_name",
			"file_path":             "tool_calls.file_path",
			"result_content_length": "tool_calls.result_content_length",
			"result_content":        "tool_calls.result_content",
			"subagent_session_id":   "relationships.call_subagent",
			"observed_outcome":      "tool_calls.observed_outcome",
			"observed_repeat":       "tool_calls.observed_repeat",
			"sequence_ending":       "tool_calls.sequence_ending",
		},
	)
	checkMutation("tool_calls",
		`UPDATE tool_calls SET message_ordinal = 9 WHERE session_id = $1`,
		map[string]string{"message_ordinal": "tool_calls.orphan"},
	)
	checkMutation("tool_calls",
		`UPDATE tool_calls SET call_index = 9 WHERE session_id = $1`,
		map[string]string{"call_index": "tool_calls.call_index"},
	)

	checkMutation("tool_result_events", `
		UPDATE tool_result_events SET
			tool_use_id = 'tu-9',
			agent_id = 'agent-9',
			subagent_session_id = 'ghost-evt-sub',
			source = 'other',
			status = 'error',
			content = 'changed-evt',
			content_length = 99,
			timestamp = '2026-06-02T12:00:02Z'
		WHERE session_id = $1 AND tool_call_message_ordinal = 0 AND call_index = 0 AND event_index = 0`,
		map[string]string{
			"tool_use_id":         "tool_result_events.tool_use_id",
			"agent_id":            "tool_result_events.agent_id",
			"subagent_session_id": "relationships.event_subagent",
			"source":              "tool_result_events.source",
			"status":              "tool_result_events.status",
			"content":             "tool_result_events.content",
			"content_length":      "tool_result_events.content_length",
			"timestamp":           "tool_result_events.timestamp",
		},
	)
	checkMutation("tool_result_events",
		`UPDATE tool_result_events SET tool_call_message_ordinal = 9 WHERE session_id = $1`,
		map[string]string{"tool_call_message_ordinal": "tool_result_events.orphan"},
	)
	checkMutation("tool_result_events",
		`UPDATE tool_result_events SET call_index = 9 WHERE session_id = $1`,
		map[string]string{"call_index": "tool_result_events.orphan"},
	)
	checkMutation("tool_result_events",
		`UPDATE tool_result_events SET event_index = 9 WHERE session_id = $1`,
		map[string]string{"event_index": "tool_result_events.event_index"},
	)

	checkMutation("usage_events", `
		UPDATE usage_events SET
			message_ordinal = 9,
			source = 'subagent',
			model = 'other-model',
			provider_id = 'other-provider',
			input_tokens = 99,
			output_tokens = 99,
			cache_creation_input_tokens = 99,
			cache_read_input_tokens = 99,
			reasoning_tokens = 99,
			cost_microdollars = 9999,
			cost_status = 'estimated',
			cost_source = 'fallback',
			occurred_at = '2026-06-02T12:00:02Z',
			dedup_key = 'dk-9'
		WHERE session_id = $1`,
		map[string]string{
			"message_ordinal":             "usage_events.message_ordinal",
			"source":                      "usage_events.source",
			"model":                       "usage_events.model",
			"provider_id":                 "usage_events.provider_id",
			"input_tokens":                "usage_events.input_tokens",
			"output_tokens":               "usage_events.output_tokens",
			"cache_creation_input_tokens": "usage_events.cache_creation_input_tokens",
			"cache_read_input_tokens":     "usage_events.cache_read_input_tokens",
			"reasoning_tokens":            "usage_events.reasoning_tokens",
			"cost_microdollars":           "usage_events.cost",
			"cost_status":                 "usage_events.cost_status",
			"cost_source":                 "usage_events.cost_source",
			"occurred_at":                 "usage_events.occurred_at",
			"dedup_key":                   "usage_events.dedup_key",
		},
	)

	checkMutation("session_plan_usage", `
		UPDATE session_plan_usage SET
			has_plan_usage = false,
			data_as_of = '2026-06-02T12:05:00Z',
			data_status = 'partial',
			usage_source = 'other',
			weekly_percent = 50.0,
			five_hour_percent = 25.0,
			credits = '9.99',
			groups_json = '[{"model":"gpt-6"}]',
			is_final = false,
			outcome_kind = 'incomplete',
			outcome_at = '2026-06-02T12:05:00Z',
			counted_under = 'ghost-root',
			has_coverage = false,
			last_capture_at = '2026-06-02T12:05:00Z',
			uncaptured_turns = 5
		WHERE session_id = $1`,
		map[string]string{
			"has_plan_usage":    "session_plan_usage.has_plan_usage",
			"data_as_of":        "session_plan_usage.data_as_of",
			"data_status":       "session_plan_usage.data_status",
			"usage_source":      "session_plan_usage.usage_source",
			"weekly_percent":    "session_plan_usage.weekly_percent",
			"five_hour_percent": "session_plan_usage.five_hour_percent",
			"credits":           "session_plan_usage.credits",
			"groups_json":       "session_plan_usage.groups",
			"is_final":          "session_plan_usage.final",
			"outcome_kind":      "session_plan_usage.outcome_kind",
			"outcome_at":        "session_plan_usage.outcome_at",
			"counted_under":     "relationships.usage_root",
			"has_coverage":      "session_plan_usage.has_coverage",
			"last_capture_at":   "session_plan_usage.last_capture_at",
			"uncaptured_turns":  "session_plan_usage.uncaptured_turns",
		},
	)

	checkMutation("session_usage_totals", `
		UPDATE session_usage_totals SET
			source = 'other-source',
			subagent_scope = 'excluded',
			cost_microdollars = 9999,
			incomplete = true,
			models_json = '[{"model":"other","input_tokens":1}]'
		WHERE session_id = $1`,
		map[string]string{
			"source":            "session_usage_totals.source",
			"subagent_scope":    "session_usage_totals.subagent_scope",
			"cost_microdollars": "session_usage_totals.cost",
			"incomplete":        "session_usage_totals.incomplete",
			"models_json":       "session_usage_totals.models",
		},
	)

	checkMutation("secret_findings", `
		UPDATE secret_findings SET
			rule_name = 'other-rule',
			confidence = 'low',
			location_kind = 'tool_call',
			message_ordinal = 2,
			call_index = 2,
			event_index = 2,
			match_start = 10,
			match_end = 20,
			match_index = 2,
			redacted_match = 'other_***',
			rules_version = 'sec-v9'
		WHERE session_id = $1`,
		map[string]string{
			"rule_name":       "secret_findings.rule_name",
			"confidence":      "secret_findings.confidence",
			"location_kind":   "secret_findings.location_kind",
			"message_ordinal": "secret_findings.message_ordinal",
			"call_index":      "secret_findings.call_index",
			"event_index":     "secret_findings.event_index",
			"match_start":     "secret_findings.match_start",
			"match_end":       "secret_findings.match_end",
			"match_index":     "secret_findings.match_index",
			"redacted_match":  "secret_findings.redacted_match",
			"rules_version":   "secret_findings.rules_version",
		},
	)

	checkMutation("friction_findings", `
		UPDATE friction_findings SET
			kind = 'workaround',
			detector = 'other.detector',
			message_ordinal = 2,
			call_index = 2,
			tool_name = 'Edit',
			label = 'changed-lbl',
			text = 'changed-text',
			evidence = 'changed-ev',
			title = '[friction/workaround] changed-lbl: changed-text',
			fingerprint = 'fl1:changed',
			occurred_at = '2026-06-02T12:00:03Z',
			seq = 9,
			rules_version = 'fric-v9'
		WHERE session_id = $1`,
		map[string]string{
			"kind":            "friction_findings.kind",
			"detector":        "friction_findings.detector",
			"message_ordinal": "friction_findings.message_ordinal",
			"call_index":      "friction_findings.call_index",
			"tool_name":       "friction_findings.tool_name",
			"label":           "friction_findings.label",
			"text":            "friction_findings.text",
			"evidence":        "friction_findings.evidence",
			"title":           "friction_findings.title",
			"fingerprint":     "friction_findings.fingerprint",
			"occurred_at":     "friction_findings.occurred_at",
			"seq":             "friction_findings.seq",
			"rules_version":   "friction_findings.rules_version",
		},
	)

	// 4. Deliberate exclusions: columns that are transport/physical keys,
	// custody paths, clocks, curation metadata, version-gating preconditions,
	// or candidate match keys (agent). Every other column in PostgreSQL must
	// have been live-verified above.
	deliberateExclusions := map[string]map[string]bool{
		"sessions": {
			// Physical/match/transport/custody identity
			"id": true, "tenant_id": true, "machine": true, "agent": true,
			"file_path": true, "owner_marker": true, "provenance_kind": true,
			"raw_group_id": true, "raw_content_revision": true,
			"source_archive_id": true, "source_database_generation": true,
			// Clocks, sync bookkeeping, and curation state
			"created_at": true, "updated_at": true, "transcript_revision": true,
			"display_name": true, "source_display_name": true, "session_name": true,
			"deleted_at": true, "source_deleted_at": true, "deletion_cause": true,
			"trash_includes_codex_pages": true, "source_trash_includes_codex_pages": true,
			"labels": true, "project_assigned": true,
			"prompt_evidence_discarded": true, "automation_audit_hash": true,
			// Version stamps, recency gates, and session-ID-dependent hashes
			"data_version": true, "quality_signal_version": true,
			"signals_pending_since": true, "secrets_rules_version": true,
			"friction_rules_version": true, "friction_hash": true,
			// Auxiliary relationship & push-receipt bookkeeping (relationships compared via parent_session_id + raw_session_links)
			"parser_parent_session_id": true, "external_parent_session_id": true,
			"parser_relationship_type": true, "relationship_inferred": true,
			"spawn_linked": true, "received_by_push": true,
		},
		"messages": {
			"tenant_id": true, "session_id": true, "dialogue_text": true,
		},
		"tool_calls": {
			"id": true, "tenant_id": true, "session_id": true,
		},
		"tool_result_events": {
			"id": true, "tenant_id": true, "session_id": true,
		},
		"usage_events": {
			"id": true, "tenant_id": true, "session_id": true,
		},
		"session_plan_usage": {
			"tenant_id": true, "session_id": true,
		},
		"session_usage_totals": {
			"tenant_id": true, "session_id": true,
		},
		"secret_findings": {
			"id": true, "tenant_id": true, "session_id": true, "created_at": true,
		},
		"friction_findings": {
			"id": true, "tenant_id": true, "session_id": true, "created_at": true,
			// Ordinary source pushes carry this derived key; hosted raw projection does not.
			"error_group_key": true,
		},
	}

	for table, excluded := range deliberateExclusions {
		rows, queryErr := hosted.admin.QueryContext(
			t.Context(),
			`SELECT column_name FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2`,
			hosted.schema, table,
		)
		require.NoError(t, queryErr)
		var actual []string
		for rows.Next() {
			var col string
			require.NoError(t, rows.Scan(&col))
			actual = append(actual, col)
			inVerified := verifiedCols[table][col]
			inExcluded := excluded[col]
			assert.Falsef(t, inVerified && inExcluded, "table %s column %s is both live-verified and listed in deliberateExclusions", table, col)
			assert.Truef(t, inVerified || inExcluded, "table %s column %s is neither live-verified by CompareRawParity nor explicitly excluded", table, col)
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
	return captureAndProjectToHostedAsDevice(t, f, version, agent, root, "")
}

func captureAndProjectToHostedAsDevice(
	t *testing.T, f hostedFixture, version string, agent parser.AgentType, root, deviceID string,
) string {
	t.Helper()
	metadata, err := NewHostedRawIngestStore(f.runtime, f.tenant, version)
	require.NoError(t, err)
	identity := rawIngestIdentity(t, f.tenant)
	if deviceID != "" {
		identity.DeviceID = deviceID
	}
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

	// 7b. A fork source resolves through its own source-owned link, and losing
	// that link is detected while the stored column still matches.
	const copyParentToFork = `UPDATE sessions SET forked_from_session_id = parent_session_id WHERE id = $1`
	_, err = legacyAdmin.ExecContext(t.Context(), copyParentToFork, rawtest.ClaudeChildID)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), copyParentToFork, hostedChildID)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(),
		`INSERT INTO raw_session_links (branch_id, kind, ordinal, call_index, event_index, target_alias)
		SELECT branch_id, 'forked_from', ordinal, call_index, event_index, target_alias FROM raw_session_links
		WHERE kind = 'parent' AND branch_id IN (SELECT branch_id FROM raw_session_branches WHERE session_id = $1)`,
		hostedChildID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.NotContains(t, fmt.Sprint(report.Discrepancies), "forked_from")
	_, err = hosted.runtime.ExecContext(t.Context(),
		`DELETE FROM raw_session_links WHERE kind = 'forked_from' AND branch_id IN (SELECT branch_id FROM raw_session_branches WHERE session_id = $1)`,
		hostedChildID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	require.Len(t, report.Discrepancies, 1)
	assert.Equal(t, []string{"relationships.forked_from"}, report.Discrepancies[0].Differing)
	const clearFork = `UPDATE sessions SET forked_from_session_id = '' WHERE id = $1`
	_, err = legacyAdmin.ExecContext(t.Context(), clearFork, rawtest.ClaudeChildID)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), clearFork, hostedChildID)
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

	// 8b. Delete a hosted session's public-ID alias mapping -> detected under public_id.lookup.
	var claudeGroupID string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT raw_group_id FROM sessions WHERE id = $1`, hostedClaudeID,
	).Scan(&claudeGroupID))
	_, err = hosted.runtime.ExecContext(t.Context(),
		`DELETE FROM raw_session_public_aliases WHERE group_id = $1`, claudeGroupID,
	)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyRO, hostedRO, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	var sawPublicIDDiff bool
	for _, d := range report.Discrepancies {
		if d.Class == "differs" && len(d.Legacy) == 1 && d.Legacy[0].ID == rawtest.ClaudeID {
			assert.Contains(t, d.Differing, "public_id.lookup")
			sawPublicIDDiff = true
		}
	}
	assert.True(t, sawPublicIDDiff, "expected public_id.lookup discrepancy for standalone Claude session with missing alias")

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

func TestCompareRawParityMultiDeviceFoldedUsageRoot(t *testing.T) {
	t.Parallel()
	dsn := testPGURL(t)
	const version = "parser-data-folded-usage-v1"

	legacySchema := newRandomParitySchema(t, "legacy_folded_usage")
	legacyAdmin, err := Open(t.Context(), dsn, legacySchema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, dropErr := legacyAdmin.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+legacySchema+`" CASCADE`)
		assert.NoError(t, dropErr)
		assert.NoError(t, legacyAdmin.Close())
	})
	require.NoError(t, EnsureSchema(t.Context(), legacyAdmin, legacySchema))

	hosted := newHostedFixture(t, "tenant-parity-folded-usage")

	claudeRoot := t.TempDir()
	rawtest.Claude(t, claudeRoot)
	const usageRootID = "captured-usage-root"
	require.NoError(t, os.WriteFile(
		filepath.Join(claudeRoot, "project", usageRootID+".jsonl"),
		[]byte(
			`{"type":"user","uuid":"ru1","sessionId":"`+usageRootID+`","timestamp":"2026-07-06T12:00:00Z","cwd":"/workspace/project","message":{"content":"usage root"}}`+"\n"+
				`{"type":"assistant","uuid":"ra1","parentUuid":"ru1","timestamp":"2026-07-06T12:00:01Z","message":{"id":"resp-r1","model":"claude-sonnet-4-6","content":"done","usage":{"input_tokens":10,"output_tokens":5}}}`+"\n",
		),
		0o600,
	))
	claudeOracle, claudeEngine := rawtest.Oracle(t, parser.AgentClaude, claudeRoot, "", "")
	require.Equal(t, 2, rawtest.SyncOracle(t, claudeEngine))

	syncer, err := New(t.Context(), dsn, legacySchema, claudeOracle, "capture-device", false, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), true, nil)
	require.NoError(t, err)

	// Capture the same thread from two distinct devices so two active branches
	// fold onto the same physical hosted session.
	deviceA := captureAndProjectToHostedAsDevice(t, hosted, version, parser.AgentClaude, claudeRoot, "device-a")
	deviceB := captureAndProjectToHostedAsDevice(t, hosted, version, parser.AgentClaude, claudeRoot, "device-b")
	require.NotEqual(t, deviceA, deviceB)

	var hostedClaudeID string
	require.NoError(t, hosted.runtime.QueryRowContext(t.Context(),
		`SELECT DISTINCT session_id FROM raw_session_branches WHERE member_id = $1 AND active`,
		rawtest.ClaudeID,
	).Scan(&hostedClaudeID))

	rows, err := hosted.runtime.QueryContext(t.Context(), `
		SELECT b.branch_id, p.device_id
		FROM raw_session_branches b
		JOIN raw_source_projections p ON p.source_id = b.source_id
		WHERE b.session_id = $1 AND b.active
		ORDER BY p.device_id`, hostedClaudeID)
	require.NoError(t, err)
	branchesByDevice := map[string]string{}
	for rows.Next() {
		var branchID, devID string
		require.NoError(t, rows.Scan(&branchID, &devID))
		branchesByDevice[devID] = branchID
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, branchesByDevice, 2, "expected two active branches from two devices folded onto one session")
	branchA := branchesByDevice[deviceA]
	branchB := branchesByDevice[deviceB]

	// Seed direct usage (counted_under = '') on both legacy and hosted while
	// device A's folded branch still holds a stale usage_root link.
	for _, target := range []struct {
		db  *sql.DB
		sid string
	}{{legacyAdmin, rawtest.ClaudeID}, {hosted.runtime, hostedClaudeID}} {
		_, err = target.db.ExecContext(t.Context(), `
			INSERT INTO session_plan_usage (
				session_id, has_plan_usage, data_as_of, data_status, usage_source,
				groups_json, is_final, outcome_kind, counted_under, has_coverage, uncaptured_turns
			) VALUES ($1, true, '2026-06-01T12:05:00Z', 'complete', 'codex-cloud', '[]', true, 'complete', '', true, 0)`,
			target.sid)
		require.NoError(t, err)
	}
	_, err = hosted.runtime.ExecContext(t.Context(), `
		INSERT INTO raw_session_links (branch_id, kind, ordinal, call_index, event_index, target_alias)
		VALUES ($1, 'usage_root', -1, -1, -1, $2)`, branchA, usageRootID)
	require.NoError(t, err)

	// 1. Both unscoped and scoped to device B must pass despite device A's stale usage_root link.
	report, err := CompareRawParity(t.Context(), legacyAdmin, hosted.runtime, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.True(t, report.Pass, "unscoped direct usage must ignore stale usage_root link: %+v", report.Discrepancies)

	scopedReport, err := CompareRawParity(t.Context(), legacyAdmin, hosted.runtime, RawParityOptions{
		Machine:           "capture-device",
		Device:            deviceB,
		ProcessingVersion: version,
	})
	require.NoError(t, err)
	assert.True(t, scopedReport.Pass, "scoped direct usage on device B must ignore device A's stale usage_root link: %+v", scopedReport.Discrepancies)

	// 2. When materialized counted_under is non-empty, only its matching target_alias
	// resolves (ignoring device A's stale alias on the same physical session).
	_, err = legacyAdmin.ExecContext(t.Context(), `UPDATE session_plan_usage SET counted_under = $2 WHERE session_id = $1`, rawtest.ClaudeID, usageRootID)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE session_plan_usage SET counted_under = $2 WHERE session_id = $1`, hostedClaudeID, usageRootID)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), `UPDATE raw_session_links SET target_alias = 'stale-other-root' WHERE branch_id = $1 AND kind = 'usage_root'`, branchA)
	require.NoError(t, err)
	_, err = hosted.runtime.ExecContext(t.Context(), `
		INSERT INTO raw_session_links (branch_id, kind, ordinal, call_index, event_index, target_alias)
		VALUES ($1, 'usage_root', -1, -1, -1, $2)`, branchB, usageRootID)
	require.NoError(t, err)

	report, err = CompareRawParity(t.Context(), legacyAdmin, hosted.runtime, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.True(t, report.Pass, "active usage_root alias must resolve cleanly alongside stale alias on another branch: %+v", report.Discrepancies)

	// 3. Deleting branch B's matching link leaves materialized counted_under unresolved -> fails.
	_, err = hosted.runtime.ExecContext(t.Context(), `DELETE FROM raw_session_links WHERE branch_id = $1 AND kind = 'usage_root'`, branchB)
	require.NoError(t, err)
	report, err = CompareRawParity(t.Context(), legacyAdmin, hosted.runtime, RawParityOptions{ProcessingVersion: version})
	require.NoError(t, err)
	assert.False(t, report.Pass)
	require.Len(t, report.Discrepancies, 1)
	assert.Contains(t, report.Discrepancies[0].Differing, "relationships.usage_root")
}
