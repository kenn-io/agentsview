package postgres

// schemaColumnMigrations is shared by legacy setup and atomic hosted provisioning.
func schemaColumnMigrations() []columnMigration {
	return []columnMigration{
		{"source_worktree_project_mappings", "pattern", `pattern TEXT NOT NULL DEFAULT ''`},
		{"commit_links", "origin", `origin TEXT NOT NULL DEFAULT ''`},
		{"retained_commit_links", "origin", `origin TEXT NOT NULL DEFAULT ''`},
		{"cursor_usage_events", "agent", `agent TEXT NOT NULL DEFAULT 'cursor'`},
		{"tool_calls", "observed_outcome", `observed_outcome TEXT`},
		{"tool_calls", "observed_repeat", `observed_repeat TEXT`},
		{"tool_calls", "sequence_ending", `sequence_ending TEXT`},

		{"sessions", "provenance_kind", `provenance_kind TEXT NOT NULL DEFAULT 'legacy'`},
		{"sessions", "raw_group_id", `raw_group_id TEXT NOT NULL DEFAULT ''`},
		{"sessions", "raw_content_revision", `raw_content_revision TEXT NOT NULL DEFAULT ''`},
		{
			"model_pricing", "cache_creation_1h_microdollars_per_mtok",
			`cache_creation_1h_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0`,
		},
		{
			"model_pricing_bands", "cache_creation_1h_microdollars_per_mtok",
			`cache_creation_1h_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "project_assigned",
			`project_assigned BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "transcript_revision",
			`transcript_revision TEXT NOT NULL DEFAULT '0'`,
		},
		{
			"sessions", "owner_marker",
			`owner_marker TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "deleted_at",
			`deleted_at TIMESTAMPTZ`,
		},
		{
			"sessions", "created_at",
			`created_at TIMESTAMPTZ`,
		},
		{
			"sessions", "source_display_name",
			`source_display_name TEXT`,
		},
		{
			"sessions", "source_deleted_at",
			`source_deleted_at TIMESTAMPTZ`,
		},
		{
			"sessions", "deletion_cause",
			`deletion_cause TEXT`,
		},
		{"sessions", "external_parent_session_id", `external_parent_session_id TEXT`},
		{
			"sessions", "parser_parent_session_id",
			`parser_parent_session_id TEXT`,
		},
		{"sessions", "parser_relationship_type", `parser_relationship_type TEXT`},
		{
			"sessions", "relationship_inferred",
			`relationship_inferred BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "spawn_linked",
			`spawn_linked BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "received_by_push",
			`received_by_push BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "offered_curation",
			`offered_curation TEXT[] NOT NULL DEFAULT '{}'`,
		},
		{
			"sessions", "total_output_tokens",
			`total_output_tokens BIGINT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "peak_context_tokens",
			`peak_context_tokens BIGINT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "has_total_output_tokens",
			`has_total_output_tokens BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "has_peak_context_tokens",
			`has_peak_context_tokens BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"messages", "model",
			`model TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "reasoning_effort",
			`reasoning_effort TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "token_usage",
			`token_usage TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "context_tokens",
			`context_tokens INT NOT NULL DEFAULT 0`,
		},
		{
			"messages", "output_tokens",
			`output_tokens INT NOT NULL DEFAULT 0`,
		},
		{
			"messages", "usage_output_tokens",
			`usage_output_tokens BIGINT`,
		},
		{
			"messages", "usage_web_search_requests",
			`usage_web_search_requests BIGINT`,
		},
		{
			"messages", "provider_id",
			`provider_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"usage_events", "provider_id",
			`provider_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "has_context_tokens",
			`has_context_tokens BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"messages", "has_output_tokens",
			`has_output_tokens BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"messages", "claude_message_id",
			`claude_message_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "claude_request_id",
			`claude_request_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"tool_calls", "call_index",
			`call_index INT NOT NULL DEFAULT 0`,
		},
		{
			"tool_calls", "file_path",
			`file_path TEXT`,
		},
		{
			"sessions", "prompt_evidence_discarded",
			`prompt_evidence_discarded BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "is_automated",
			`is_automated BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "tool_failure_signal_count",
			`tool_failure_signal_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "tool_retry_count",
			`tool_retry_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "edit_churn_count",
			`edit_churn_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "consecutive_failure_max",
			`consecutive_failure_max INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "outcome",
			`outcome TEXT NOT NULL DEFAULT 'unknown'`,
		},
		{
			"sessions", "outcome_confidence",
			`outcome_confidence TEXT NOT NULL DEFAULT 'low'`,
		},
		{
			"sessions", "ended_with_role",
			`ended_with_role TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "final_failure_streak",
			`final_failure_streak INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "signals_pending_since",
			`signals_pending_since TEXT`,
		},
		{
			"sessions", "compaction_count",
			`compaction_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "mid_task_compaction_count",
			`mid_task_compaction_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "context_pressure_max",
			`context_pressure_max DOUBLE PRECISION`,
		},
		{
			"sessions", "health_score",
			`health_score INT`,
		},
		{
			"sessions", "health_grade",
			`health_grade TEXT`,
		},
		{
			"sessions", "has_tool_calls",
			`has_tool_calls BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "has_context_data",
			`has_context_data BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "quality_signal_version",
			`quality_signal_version INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "short_prompt_count",
			`short_prompt_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "unstructured_start",
			`unstructured_start BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "missing_success_criteria_count",
			`missing_success_criteria_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "missing_verification_count",
			`missing_verification_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "duplicate_prompt_count",
			`duplicate_prompt_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "no_code_context_count",
			`no_code_context_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "runaway_tool_loop_count",
			`runaway_tool_loop_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "data_version",
			`data_version INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "cwd",
			`cwd TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "git_branch",
			`git_branch TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "source_session_id",
			`source_session_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "forked_from_session_id",
			`forked_from_session_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "source_version",
			`source_version TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "group_key",
			`group_key TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "transcript_fidelity",
			`transcript_fidelity TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "parser_malformed_lines",
			`parser_malformed_lines INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "is_truncated",
			`is_truncated BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"messages", "source_type",
			`source_type TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "source_subtype",
			`source_subtype TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "prompt_source",
			`prompt_source TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "direct_skills",
			`direct_skills TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "source_uuid",
			`source_uuid TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "source_parent_uuid",
			`source_parent_uuid TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "is_sidechain",
			`is_sidechain BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"messages", "is_compact_boundary",
			`is_compact_boundary BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"messages", "thinking_text",
			`thinking_text TEXT NOT NULL DEFAULT ''`,
		},
		{
			"messages", "dialogue_text",
			`dialogue_text TEXT`,
		},
		{
			"messages", "dialogue_is_content",
			`dialogue_is_content BOOLEAN NOT NULL DEFAULT FALSE`,
		},
		{
			"sessions", "termination_status",
			`termination_status TEXT`,
		},
		{
			"sessions", "secret_leak_count",
			`secret_leak_count INTEGER NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "secrets_rules_version",
			`secrets_rules_version TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "friction_count",
			`friction_count INTEGER NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "friction_rules_version",
			`friction_rules_version TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "friction_hash",
			`friction_hash TEXT NOT NULL DEFAULT ''`,
		},
		{
			"friction_findings", "error_group_key",
			`error_group_key TEXT`,
		},
		{
			"sessions", "session_name",
			`session_name TEXT`,
		},
		{
			"sessions", "agent_label",
			`agent_label TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "entrypoint",
			`entrypoint TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "session_kind",
			`session_kind TEXT NOT NULL DEFAULT ''`,
		},
		{
			"source_project_identity_observations", "source_archive_id",
			`source_archive_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"source_project_identity_observations", "source_archive_salt",
			`source_archive_salt TEXT NOT NULL DEFAULT ''`,
		},
		{
			"source_project_identity_observations", "repository_path",
			`repository_path TEXT NOT NULL DEFAULT ''`,
		},
		{
			"source_project_identity_observations", "worktree_relationship",
			`worktree_relationship TEXT NOT NULL DEFAULT 'unknown'`,
		},
		{
			"source_project_identity_observations", "checkout_state",
			`checkout_state TEXT NOT NULL DEFAULT 'unknown'`,
		},
		{
			"source_project_identity_observations", "git_branch",
			`git_branch TEXT NOT NULL DEFAULT ''`,
		},
		{
			"source_project_identity_observations", "remote_resolution",
			`remote_resolution TEXT NOT NULL DEFAULT 'unknown'`,
		},
		{
			"source_project_identity_observations", "remote_candidate_count",
			`remote_candidate_count INT NOT NULL DEFAULT 0`,
		},
		{
			"sessions", "source_archive_id",
			`source_archive_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "source_database_generation",
			`source_database_generation TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "file_path",
			`file_path TEXT`,
		},
		{"sessions", "trash_includes_codex_pages", `trash_includes_codex_pages BOOLEAN NOT NULL DEFAULT FALSE`},
		{"sessions", "source_trash_includes_codex_pages", `source_trash_includes_codex_pages BOOLEAN NOT NULL DEFAULT FALSE`},
		{"excluded_sessions", "include_codex_pages", `include_codex_pages BOOLEAN NOT NULL DEFAULT FALSE`},
		{"excluded_sessions", "owner_marker", `owner_marker TEXT`},
		{"excluded_sessions", "machine", `machine TEXT`},
		{"excluded_sessions", "agent", `agent TEXT`},
		{
			"sessions", "pr_links",
			`pr_links TEXT NOT NULL DEFAULT ''`,
		},
		{
			"sessions", "labels",
			`labels TEXT[] NOT NULL DEFAULT '{}'`,
		},
	}
}
