package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/searchtext"
)

const (
	tokenCoverageRepairMetadataKey           = "token_coverage_repair_v1"
	sourceCurationBackfillMetadataKey        = "source_curation_baseline_backfill_v1"
	codexThreadScopeMetadataKey              = "codex_thread_scope_v1"
	dialogueDedupeMetadataKey                = "dialogue_dedupe_v1"
	projectIdentityRemoteScrubMetadataKey    = "git_remote_credentials_scrub_v1"
	frictionDigestSkippedBackfillMetadataKey = "friction_digest_skipped_backfill_v1"
	tokenCoverageBackfillBatchSize           = 1000
)

type columnMigration struct {
	table  string
	column string
	def    string
}

// sessionPlanUsageDDL mirrors SQLite's session_plan_usage. Times stay
// the archive's RFC 3339 text and groups its JSON text, so every backend
// returns the same values; nothing range-queries these columns.
const sessionPlanUsageDDL = `
CREATE TABLE IF NOT EXISTS session_plan_usage (
    session_id TEXT PRIMARY KEY,
    has_plan_usage BOOLEAN NOT NULL DEFAULT FALSE,
    data_as_of TEXT,
    data_status TEXT NOT NULL DEFAULT '',
    usage_source TEXT NOT NULL DEFAULT '',
    weekly_percent DOUBLE PRECISION,
    five_hour_percent DOUBLE PRECISION,
    credits TEXT,
    groups_json TEXT NOT NULL DEFAULT '[]',
    is_final BOOLEAN NOT NULL DEFAULT FALSE,
    outcome_kind TEXT NOT NULL DEFAULT '',
    outcome_at TEXT,
    counted_under TEXT NOT NULL DEFAULT '',
    has_coverage BOOLEAN NOT NULL DEFAULT FALSE,
    last_capture_at TEXT,
    uncaptured_turns INT NOT NULL DEFAULT 0,
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);
`

// pricingMetaDDL holds pricing bookkeeping that is not a price, such as
// the OpenRouter ownership list.
const pricingMetaDDL = `
CREATE TABLE IF NOT EXISTS pricing_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`

const commitLinksDDL = `
CREATE TABLE IF NOT EXISTS commit_links (
    session_id TEXT NOT NULL, sha TEXT NOT NULL,
    branch TEXT NOT NULL, subject TEXT NOT NULL, repository TEXT NOT NULL,
    origin TEXT NOT NULL DEFAULT '',
    message_ordinal INTEGER NOT NULL, call_index INTEGER NOT NULL, tool_use_id TEXT NOT NULL,
    committed_at TEXT NOT NULL, turn_ordinal INTEGER, turn_text TEXT NOT NULL,
    project TEXT NOT NULL, retained BOOLEAN NOT NULL, PRIMARY KEY(session_id,sha)
);
CREATE INDEX IF NOT EXISTS idx_commit_links_sha ON commit_links(sha);
`

// imageTextDDL holds the archive's successful image extractions at portable
// source coordinates, one row per image and processor.
const imageTextDDL = `
CREATE TABLE IF NOT EXISTS image_text (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    source_kind TEXT NOT NULL, message_ordinal INTEGER NOT NULL,
    call_index INTEGER NOT NULL, event_index INTEGER NOT NULL, image_index INTEGER NOT NULL,
    image_hash TEXT NOT NULL, processor TEXT NOT NULL, provider TEXT NOT NULL,
    model TEXT NOT NULL, revision TEXT NOT NULL, text TEXT NOT NULL,
    PRIMARY KEY(session_id,source_kind,message_ordinal,call_index,event_index,image_index,processor)
);
`

const retainedCommitLinksDDL = `
CREATE TABLE IF NOT EXISTS retained_commit_links (
    source_archive_id TEXT NOT NULL, session_id TEXT NOT NULL, sha TEXT NOT NULL,
    branch TEXT NOT NULL, subject TEXT NOT NULL, repository TEXT NOT NULL,
    origin TEXT NOT NULL DEFAULT '',
    message_ordinal INTEGER NOT NULL, call_index INTEGER NOT NULL, tool_use_id TEXT NOT NULL,
    committed_at TEXT NOT NULL, PRIMARY KEY(source_archive_id,session_id,sha)
);
CREATE INDEX IF NOT EXISTS idx_retained_commit_links_session_sha ON retained_commit_links(session_id,sha);
CREATE INDEX IF NOT EXISTS idx_retained_commit_links_sha ON retained_commit_links(sha);
`

const cursorUsageConversationsDDL = `
CREATE TABLE IF NOT EXISTS cursor_usage_conversations (
    id BIGSERIAL PRIMARY KEY,
    agent TEXT NOT NULL DEFAULT 'cursor',
    occurred_at TIMESTAMPTZ NOT NULL,
    model TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cache_write_tokens BIGINT NOT NULL DEFAULT 0,
    cache_read_tokens BIGINT NOT NULL DEFAULT 0,
    charged_microdollars BIGINT NOT NULL DEFAULT 0,
    cursor_token_fee_microdollars BIGINT NOT NULL DEFAULT 0,
    user_id TEXT NOT NULL DEFAULT '',
    user_email TEXT NOT NULL DEFAULT '',
    is_headless BOOLEAN NOT NULL DEFAULT FALSE,
    dedup_key TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_cursor_usage_conversations_dedup
    ON cursor_usage_conversations (dedup_key)
    WHERE dedup_key != '';

CREATE INDEX IF NOT EXISTS idx_cursor_usage_conversations_occurred
    ON cursor_usage_conversations (occurred_at);
`

// coreDDL creates the tables and indexes. It uses unqualified
// names because Open() sets search_path to the target schema.
//
// The sessions table deliberately omits SQLite's machine-local sync
// bookkeeping cluster (next_ordinal, last_entry_uuid,
// claude_linear_parse, last_write_incremental): parsers never run
// against this read-side store, so mirroring those columns would be
// inert plumbing. Their absence from push SQL and
// sessionPushFingerprint is intentional.
const coreDDL = `
CREATE TABLE IF NOT EXISTS sync_metadata (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    id                 TEXT PRIMARY KEY,
    machine            TEXT NOT NULL,
    owner_marker       TEXT NOT NULL DEFAULT '',
    project            TEXT NOT NULL,
    project_assigned   BOOLEAN NOT NULL DEFAULT FALSE,
    agent              TEXT NOT NULL,
    agent_label        TEXT NOT NULL DEFAULT '',
    entrypoint         TEXT NOT NULL DEFAULT '',
    session_kind       TEXT NOT NULL DEFAULT '',
    -- JSON array of parser-derived pull request links; '' when none.
    pr_links           TEXT NOT NULL DEFAULT '',
    -- Sorted user labels pushed from the SQLite archive.
    labels             TEXT[] NOT NULL DEFAULT '{}',
    first_message      TEXT,
    display_name       TEXT,
    source_display_name TEXT,
    session_name       TEXT,
    created_at         TIMESTAMPTZ,
    started_at         TIMESTAMPTZ,
    ended_at           TIMESTAMPTZ,
    deleted_at         TIMESTAMPTZ,
    source_deleted_at  TIMESTAMPTZ,
    trash_includes_codex_pages BOOLEAN NOT NULL DEFAULT FALSE,
    source_trash_includes_codex_pages BOOLEAN NOT NULL DEFAULT FALSE,
    deletion_cause     TEXT,
    message_count      INT NOT NULL DEFAULT 0,
    user_message_count INT NOT NULL DEFAULT 0,
    parent_session_id  TEXT,
    parser_parent_session_id TEXT,
    external_parent_session_id TEXT,
    forked_from_session_id TEXT NOT NULL DEFAULT '',
    parser_relationship_type TEXT,
    relationship_inferred BOOLEAN NOT NULL DEFAULT FALSE,
    spawn_linked       BOOLEAN NOT NULL DEFAULT FALSE,
    received_by_push   BOOLEAN NOT NULL DEFAULT FALSE,
    offered_curation   TEXT[] NOT NULL DEFAULT '{}',
    relationship_type  TEXT NOT NULL DEFAULT '',
    total_output_tokens BIGINT NOT NULL DEFAULT 0,
    peak_context_tokens BIGINT NOT NULL DEFAULT 0,
    has_total_output_tokens BOOLEAN NOT NULL DEFAULT FALSE,
    has_peak_context_tokens BOOLEAN NOT NULL DEFAULT FALSE,
    is_automated       BOOLEAN NOT NULL DEFAULT FALSE,
    prompt_evidence_discarded BOOLEAN NOT NULL DEFAULT FALSE,
    tool_failure_signal_count INT NOT NULL DEFAULT 0,
    tool_retry_count          INT NOT NULL DEFAULT 0,
    edit_churn_count          INT NOT NULL DEFAULT 0,
    consecutive_failure_max   INT NOT NULL DEFAULT 0,
    outcome                   TEXT NOT NULL DEFAULT 'unknown',
    outcome_confidence        TEXT NOT NULL DEFAULT 'low',
    ended_with_role           TEXT NOT NULL DEFAULT '',
    final_failure_streak      INT NOT NULL DEFAULT 0,
    signals_pending_since     TEXT,
    compaction_count          INT NOT NULL DEFAULT 0,
    mid_task_compaction_count INT NOT NULL DEFAULT 0,
    context_pressure_max      DOUBLE PRECISION,
    health_score              INT,
    health_grade              TEXT,
    quality_signal_version    INT NOT NULL DEFAULT 0,
    short_prompt_count        INT NOT NULL DEFAULT 0,
    unstructured_start        BOOLEAN NOT NULL DEFAULT FALSE,
    missing_success_criteria_count INT NOT NULL DEFAULT 0,
    missing_verification_count INT NOT NULL DEFAULT 0,
    duplicate_prompt_count    INT NOT NULL DEFAULT 0,
    no_code_context_count     INT NOT NULL DEFAULT 0,
    runaway_tool_loop_count   INT NOT NULL DEFAULT 0,
    termination_status        TEXT,
    friction_count            INT NOT NULL DEFAULT 0,
    friction_rules_version    TEXT NOT NULL DEFAULT '',
    friction_hash             TEXT NOT NULL DEFAULT '',
    transcript_revision       TEXT NOT NULL DEFAULT '0',
    source_archive_id          TEXT NOT NULL DEFAULT '',
    source_database_generation TEXT NOT NULL DEFAULT '',
    file_path                  TEXT,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sessions_parent
    ON sessions (parent_session_id)
    WHERE parent_session_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS messages (
    session_id     TEXT NOT NULL,
    ordinal        INT NOT NULL,
    role           TEXT NOT NULL,
    content        TEXT NOT NULL,
    thinking_text  TEXT NOT NULL DEFAULT '',
    dialogue_text  TEXT,
    dialogue_is_content BOOLEAN NOT NULL DEFAULT FALSE,
    timestamp      TIMESTAMPTZ,
    has_thinking   BOOLEAN NOT NULL DEFAULT FALSE,
    has_tool_use   BOOLEAN NOT NULL DEFAULT FALSE,
    content_length INT NOT NULL DEFAULT 0,
    is_system      BOOLEAN NOT NULL DEFAULT FALSE,
    model          TEXT NOT NULL DEFAULT '',
    reasoning_effort TEXT NOT NULL DEFAULT '',
    token_usage    TEXT NOT NULL DEFAULT '',
    context_tokens INT NOT NULL DEFAULT 0,
    output_tokens  INT NOT NULL DEFAULT 0,
    usage_output_tokens       BIGINT,
    usage_web_search_requests BIGINT,
    provider_id    TEXT NOT NULL DEFAULT '',
    has_context_tokens BOOLEAN NOT NULL DEFAULT FALSE,
    has_output_tokens  BOOLEAN NOT NULL DEFAULT FALSE,
    claude_message_id  TEXT NOT NULL DEFAULT '',
    claude_request_id  TEXT NOT NULL DEFAULT '',
    source_type        TEXT NOT NULL DEFAULT '',
    source_subtype     TEXT NOT NULL DEFAULT '',
    prompt_source      TEXT NOT NULL DEFAULT '',
    direct_skills      TEXT NOT NULL DEFAULT '',
    source_uuid        TEXT NOT NULL DEFAULT '',
    source_parent_uuid TEXT NOT NULL DEFAULT '',
    is_sidechain       BOOLEAN NOT NULL DEFAULT FALSE,
    is_compact_boundary BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (session_id, ordinal),
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_messages_velocity
    ON messages (session_id, ordinal, role, timestamp, content_length);

CREATE INDEX IF NOT EXISTS idx_messages_activity_timestamp
    ON messages (timestamp, session_id, ordinal)
    WHERE timestamp IS NOT NULL;

CREATE TABLE IF NOT EXISTS usage_events (
    id BIGSERIAL PRIMARY KEY,
    session_id TEXT NOT NULL,
    message_ordinal INT,
    source TEXT NOT NULL,
    model TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cache_creation_input_tokens BIGINT NOT NULL DEFAULT 0,
    cache_read_input_tokens BIGINT NOT NULL DEFAULT 0,
    reasoning_tokens BIGINT NOT NULL DEFAULT 0,
    cost_microdollars BIGINT,
    cost_status TEXT NOT NULL DEFAULT '',
    cost_source TEXT NOT NULL DEFAULT '',
    occurred_at TIMESTAMPTZ,
    dedup_key TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_events_dedup
    ON usage_events (session_id, source, dedup_key)
    WHERE dedup_key != '';

CREATE INDEX IF NOT EXISTS idx_usage_events_session
    ON usage_events (session_id);

CREATE INDEX IF NOT EXISTS idx_usage_events_occurred
    ON usage_events (occurred_at);
` + sessionPlanUsageDDL + sessionUsageTotalsDDL + `
CREATE TABLE IF NOT EXISTS cursor_usage_events (
    id BIGSERIAL PRIMARY KEY,
    agent TEXT NOT NULL DEFAULT 'cursor',
    occurred_at TIMESTAMPTZ NOT NULL,
    model TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cache_write_tokens BIGINT NOT NULL DEFAULT 0,
    cache_read_tokens BIGINT NOT NULL DEFAULT 0,
    charged_microdollars BIGINT NOT NULL DEFAULT 0,
    cursor_token_fee_microdollars BIGINT NOT NULL DEFAULT 0,
    user_id TEXT NOT NULL DEFAULT '',
    user_email TEXT NOT NULL DEFAULT '',
    is_headless BOOLEAN NOT NULL DEFAULT FALSE,
    dedup_key TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_cursor_usage_events_dedup
    ON cursor_usage_events (dedup_key)
    WHERE dedup_key != '';

CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_occurred
    ON cursor_usage_events (occurred_at);

CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_model
    ON cursor_usage_events (model);

` + cursorUsageConversationsDDL + `
CREATE TABLE IF NOT EXISTS starred_sessions (
    session_id TEXT PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS excluded_sessions (
    id         TEXT PRIMARY KEY,
    include_codex_pages BOOLEAN NOT NULL DEFAULT FALSE,
    owner_marker TEXT,
    machine TEXT,
    agent TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS session_aliases (
    session_id TEXT NOT NULL,
    alias_id   TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (session_id, alias_id),
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS pinned_messages (
    id          BIGSERIAL PRIMARY KEY,
    session_id  TEXT NOT NULL,
    message_id  INT NOT NULL,
    ordinal     INT NOT NULL,
    source_uuid TEXT NOT NULL DEFAULT '',
    note        TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE,
    UNIQUE (session_id, message_id)
);

CREATE INDEX IF NOT EXISTS idx_pinned_session
    ON pinned_messages (session_id);

CREATE INDEX IF NOT EXISTS idx_pinned_created
    ON pinned_messages (created_at DESC);

CREATE INDEX IF NOT EXISTS idx_pinned_source_uuid
    ON pinned_messages (session_id, source_uuid)
    WHERE source_uuid <> '';

CREATE TABLE IF NOT EXISTS model_pricing (
    model_pattern TEXT PRIMARY KEY,
    input_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0,
    output_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0,
    cache_creation_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0,
    cache_creation_1h_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0,
    cache_read_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS model_pricing_bands (
    model_pattern TEXT NOT NULL
        REFERENCES model_pricing(model_pattern) ON DELETE CASCADE,
    above_input_tokens BIGINT NOT NULL,
    input_microdollars_per_mtok BIGINT NOT NULL,
    output_microdollars_per_mtok BIGINT NOT NULL,
    cache_creation_microdollars_per_mtok BIGINT NOT NULL,
    cache_creation_1h_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0,
    cache_read_microdollars_per_mtok BIGINT NOT NULL,
    updated_at TIMESTAMPTZ,
    PRIMARY KEY (model_pattern, above_input_tokens)
);

CREATE TABLE IF NOT EXISTS genai_pricing (
    singleton SMALLINT PRIMARY KEY,
    version TEXT NOT NULL,
    source_ref TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL,
    data_json BYTEA NOT NULL,
    updated_at TIMESTAMPTZ
);

` + pricingMetaDDL + `
CREATE TABLE IF NOT EXISTS source_archives (
    source_archive_id   TEXT PRIMARY KEY,
    source_archive_salt TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS source_project_identity_observations (
    source_archive_id   TEXT NOT NULL DEFAULT '',
    source_archive_salt TEXT NOT NULL DEFAULT '',
    project            TEXT NOT NULL,
    machine            TEXT NOT NULL,
    root_path          TEXT NOT NULL DEFAULT '',
    git_remote         TEXT NOT NULL DEFAULT '',
    git_remote_name    TEXT NOT NULL DEFAULT '',
    repository_path    TEXT NOT NULL DEFAULT '',
    worktree_name      TEXT NOT NULL DEFAULT '',
    worktree_root_path TEXT NOT NULL DEFAULT '',
    worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
    checkout_state     TEXT NOT NULL DEFAULT 'unknown',
    git_branch         TEXT NOT NULL DEFAULT '',
    remote_resolution  TEXT NOT NULL DEFAULT 'unknown',
    remote_candidate_count INT NOT NULL DEFAULT 0,
    observed_at        TIMESTAMPTZ NOT NULL,
    normalized_remote  TEXT NOT NULL DEFAULT '',
    key_source         TEXT NOT NULL DEFAULT '',
    key                TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (source_archive_id, project, machine, root_path, git_remote)
);

CREATE INDEX IF NOT EXISTS idx_source_project_identity_observations_project
    ON source_project_identity_observations (project);

CREATE TABLE IF NOT EXISTS source_project_identity_observation_scopes (
    source_archive_id TEXT NOT NULL,
    project           TEXT NOT NULL,
    machine           TEXT NOT NULL,
    root_path         TEXT NOT NULL DEFAULT '',
    git_remote        TEXT NOT NULL DEFAULT '',
    publication_scope TEXT NOT NULL,
    PRIMARY KEY (
        source_archive_id, project, machine, root_path, git_remote,
        publication_scope
    ),
    FOREIGN KEY (
        source_archive_id, project, machine, root_path, git_remote
    ) REFERENCES source_project_identity_observations (
        source_archive_id, project, machine, root_path, git_remote
    ) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_source_project_identity_observation_scopes_scope
    ON source_project_identity_observation_scopes (
        source_archive_id, publication_scope
    );

CREATE TABLE IF NOT EXISTS source_session_project_identity_snapshots (
    source_archive_id          TEXT NOT NULL,
    source_database_generation TEXT NOT NULL,
    source_session_id          TEXT NOT NULL,
    project                    TEXT NOT NULL,
    machine                    TEXT NOT NULL,
    root_path                  TEXT NOT NULL DEFAULT '',
    git_remote                 TEXT NOT NULL DEFAULT '',
    git_remote_name            TEXT NOT NULL DEFAULT '',
    repository_path            TEXT NOT NULL DEFAULT '',
    worktree_name              TEXT NOT NULL DEFAULT '',
    worktree_root_path         TEXT NOT NULL DEFAULT '',
    worktree_relationship      TEXT NOT NULL DEFAULT 'unknown',
    checkout_state             TEXT NOT NULL DEFAULT 'unknown',
    git_branch                 TEXT NOT NULL DEFAULT '',
    remote_resolution          TEXT NOT NULL DEFAULT 'unknown',
    remote_candidate_count     INT NOT NULL DEFAULT 0,
    observed_at                TIMESTAMPTZ NOT NULL,
    normalized_remote          TEXT NOT NULL DEFAULT '',
    key_source                 TEXT NOT NULL DEFAULT '',
    key                        TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (
        source_archive_id, source_database_generation, source_session_id
    )
);

CREATE INDEX IF NOT EXISTS idx_source_session_project_identity_snapshots_project
    ON source_session_project_identity_snapshots (
        source_archive_id, project
    );

CREATE TABLE IF NOT EXISTS source_session_project_identity_snapshot_scopes (
    source_archive_id          TEXT NOT NULL,
    source_database_generation TEXT NOT NULL,
    source_session_id          TEXT NOT NULL,
    publication_scope          TEXT NOT NULL,
    PRIMARY KEY (
        source_archive_id, source_database_generation, source_session_id,
        publication_scope
    ),
    FOREIGN KEY (
        source_archive_id, source_database_generation, source_session_id
    ) REFERENCES source_session_project_identity_snapshots (
        source_archive_id, source_database_generation, source_session_id
    ) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_source_session_project_identity_snapshot_scopes_scope
    ON source_session_project_identity_snapshot_scopes (
        source_archive_id, publication_scope
    );

CREATE TABLE IF NOT EXISTS source_worktree_project_mappings (
    source_archive_id TEXT NOT NULL,
    machine           TEXT NOT NULL,
    path_prefix       TEXT NOT NULL,
    layout            TEXT NOT NULL DEFAULT 'explicit',
    project           TEXT NOT NULL DEFAULT '',
    original_project  TEXT NOT NULL DEFAULT '',
    enabled           BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at        TEXT NOT NULL DEFAULT '',
    pattern           TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (source_archive_id, machine, path_prefix)
);

CREATE TABLE IF NOT EXISTS source_worktree_project_mapping_scopes (
    source_archive_id TEXT NOT NULL,
    machine           TEXT NOT NULL,
    path_prefix       TEXT NOT NULL,
    publication_scope TEXT NOT NULL,
    PRIMARY KEY (
        source_archive_id, machine, path_prefix, publication_scope
    ),
    FOREIGN KEY (
        source_archive_id, machine, path_prefix
    ) REFERENCES source_worktree_project_mappings (
        source_archive_id, machine, path_prefix
    ) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_source_worktree_project_mapping_scopes_scope
    ON source_worktree_project_mapping_scopes (
        source_archive_id, publication_scope
    );

CREATE TABLE IF NOT EXISTS tool_calls (
    observed_outcome TEXT,
    observed_repeat TEXT,
    sequence_ending TEXT,
    id                    BIGSERIAL PRIMARY KEY,
    session_id            TEXT NOT NULL,
    tool_name             TEXT NOT NULL,
    category              TEXT NOT NULL,
    call_index            INT NOT NULL DEFAULT 0,
    tool_use_id           TEXT NOT NULL DEFAULT '',
    input_json            TEXT,
    skill_name            TEXT,
    result_content_length INT,
    result_content        TEXT,
    subagent_session_id   TEXT,
    message_ordinal       INT NOT NULL,
    file_path             TEXT,
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_tool_calls_dedup
    ON tool_calls (session_id, message_ordinal, call_index);

CREATE INDEX IF NOT EXISTS idx_tool_calls_session
    ON tool_calls (session_id);

CREATE INDEX IF NOT EXISTS idx_tool_calls_session_category
    ON tool_calls (session_id, category);

CREATE INDEX IF NOT EXISTS idx_tool_calls_subagent
    ON tool_calls (subagent_session_id)
    WHERE subagent_session_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS tool_result_events (
    id                        BIGSERIAL PRIMARY KEY,
    session_id                TEXT NOT NULL,
    tool_call_message_ordinal INT NOT NULL,
    call_index                INT NOT NULL DEFAULT 0,
    tool_use_id               TEXT,
    agent_id                  TEXT,
    subagent_session_id       TEXT,
    source                    TEXT NOT NULL,
    status                    TEXT NOT NULL,
    content                   TEXT NOT NULL,
    content_length            INT NOT NULL DEFAULT 0,
    timestamp                 TIMESTAMPTZ,
    event_index               INT NOT NULL DEFAULT 0,
    FOREIGN KEY (session_id)
        REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_tool_result_events_session
    ON tool_result_events (session_id);

CREATE UNIQUE INDEX IF NOT EXISTS idx_tool_result_events_dedup
    ON tool_result_events (
        session_id, tool_call_message_ordinal,
        call_index, event_index
    );

` + commitLinksDDL + retainedCommitLinksDDL + imageTextDDL + `

CREATE TABLE IF NOT EXISTS secret_findings (
    id               BIGINT GENERATED ALWAYS AS IDENTITY
                         PRIMARY KEY,
    session_id       TEXT NOT NULL
                         REFERENCES sessions(id)
                         ON DELETE CASCADE,
    rule_name        TEXT NOT NULL,
    confidence       TEXT NOT NULL,
    location_kind    TEXT NOT NULL,
    message_ordinal  INTEGER NOT NULL,
    call_index       INTEGER,
    event_index      INTEGER,
    match_start      INTEGER NOT NULL,
    match_end        INTEGER NOT NULL,
    match_index      INTEGER NOT NULL,
    redacted_match   TEXT NOT NULL,
    rules_version    TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_secret_findings_session
    ON secret_findings (session_id);

CREATE INDEX IF NOT EXISTS idx_secret_findings_rule
    ON secret_findings (rule_name);

CREATE TABLE IF NOT EXISTS insights (
    id               BIGSERIAL PRIMARY KEY,
    type             TEXT NOT NULL DEFAULT '',
    date_from        TEXT NOT NULL DEFAULT '',
    date_to          TEXT NOT NULL DEFAULT '',
    project          TEXT,
    agent            TEXT NOT NULL DEFAULT '',
    model            TEXT,
    prompt           TEXT,
    content          TEXT NOT NULL DEFAULT '',
    kind             TEXT NOT NULL DEFAULT '',
    schema_version   TEXT NOT NULL DEFAULT '',
    template_id      TEXT NOT NULL DEFAULT '',
    template_version TEXT NOT NULL DEFAULT '',
    aggregate_hash   TEXT NOT NULL DEFAULT '',
    cache_key        TEXT NOT NULL DEFAULT '',
    cache_status     TEXT NOT NULL DEFAULT '',
    provenance_json  TEXT NOT NULL DEFAULT '',
    structured_json  TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_insights_lookup
    ON insights (type, date_from, date_to, project);

CREATE INDEX IF NOT EXISTS idx_insights_cache
    ON insights (cache_key, created_at DESC)
    WHERE cache_key <> '';

`

// frictionReviewDDL adds daily state without altering the shipped findings schema.
const frictionReviewDDL = `
CREATE TABLE IF NOT EXISTS diagnostic_events (
    id TEXT PRIMARY KEY,
    source TEXT NOT NULL,
    message TEXT NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL,
    occurred_at_exact TEXT NOT NULL,
    accepted_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_diagnostic_events_occurred ON diagnostic_events (occurred_at);

CREATE INDEX IF NOT EXISTS idx_sessions_friction_activity
    ON sessions(COALESCE(ended_at, started_at))
    WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS friction_digests (
    date             TEXT PRIMARY KEY,
    timezone         TEXT NOT NULL,
    rules_version    TEXT NOT NULL,
    built_at         TIMESTAMPTZ NOT NULL,
    revision         INTEGER NOT NULL DEFAULT 1,
    sessions_scanned INTEGER NOT NULL,
    snapshot_json    TEXT NOT NULL,
    summary_json     TEXT NOT NULL,
    markdown         TEXT NOT NULL,
    markdown_sha256  TEXT NOT NULL,
    run_id           TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS friction_digest_sessions (
    subject_id   TEXT PRIMARY KEY,
    date         TEXT NOT NULL,
    subject_kind TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_friction_digest_sessions_date
    ON friction_digest_sessions (date);

CREATE TABLE IF NOT EXISTS friction_digest_skipped_sessions (
    subject_id TEXT NOT NULL,
    date       TEXT NOT NULL,
    PRIMARY KEY (subject_id, date)
);

CREATE INDEX IF NOT EXISTS idx_friction_digest_skipped_sessions_date
    ON friction_digest_skipped_sessions (date);

CREATE TABLE IF NOT EXISTS friction_patterns (
    fingerprint      TEXT PRIMARY KEY,
    kind             TEXT NOT NULL,
    title            TEXT NOT NULL,
    first_seen_date  TEXT NOT NULL,
    last_seen_date   TEXT NOT NULL,
    occurrence_count INTEGER NOT NULL,
    session_count    INTEGER NOT NULL,
    last_subject_id  TEXT NOT NULL,
    last_ordinal     INTEGER
);

CREATE INDEX IF NOT EXISTS idx_friction_patterns_last_seen
    ON friction_patterns (last_seen_date);
CREATE INDEX IF NOT EXISTS idx_friction_patterns_last_subject
    ON friction_patterns (last_subject_id);

CREATE TABLE IF NOT EXISTS friction_issue_links (
    fingerprint       TEXT PRIMARY KEY,
    kata_instance_uid TEXT NOT NULL,
    kata_project_uid  TEXT NOT NULL,
    issue_uid         TEXT NOT NULL,
    qualified_id      TEXT NOT NULL,
    web_url           TEXT NOT NULL DEFAULT '',
    source            TEXT NOT NULL,
    linked_at         TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS friction_filing_state (
    fingerprint     TEXT PRIMARY KEY,
    state           TEXT NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    first_failed_at TIMESTAMPTZ,
    next_attempt_at TIMESTAMPTZ,
    last_error      TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL
);
`

// movePricingMetaPG moves pricing metadata out of model_pricing. Older
// pushes kept the OpenRouter ownership list as a model_pricing row whose
// pattern starts with "_", with the list in updated_at. A key already in
// pricing_meta was written by a newer push, so it wins. One statement
// deletes and copies the rows, so a reader never sees both layouts or
// neither, inside or outside a caller's transaction.
func movePricingMetaPG(ctx context.Context, conn storeExecutor) error {
	if _, err := conn.ExecContext(ctx, `
		WITH moved AS (
			DELETE FROM model_pricing
			WHERE model_pattern LIKE '\_%' ESCAPE '\'
			RETURNING model_pattern, updated_at
		)
		INSERT INTO pricing_meta (key, value)
		SELECT model_pattern, updated_at FROM moved
		ON CONFLICT (key) DO NOTHING`); err != nil {
		return fmt.Errorf("moving pg pricing metadata to pricing_meta: %w", err)
	}
	return nil
}

// migratePricingLayoutPG moves pricing metadata into pricing_meta and
// then types the pricing times, which the metadata kept as text. It first
// finishes any rename an earlier start left undone, because the move reads
// model_pricing.updated_at and a start that stopped after dropping the text
// column leaves only updated_at_typed.
func migratePricingLayoutPG(ctx context.Context, conn storeExecutor) error {
	types, err := pricingTimeColumnTypesPG(ctx, conn)
	if err != nil {
		return err
	}
	if err := finishPricingTimeRenamesPG(ctx, conn, types); err != nil {
		return err
	}
	if err := movePricingMetaPG(ctx, conn); err != nil {
		return err
	}
	return typePricingTimesPG(ctx, conn, types)
}

// pricingTimeTables are the pricing tables whose updated_at older stores
// kept as text.
var pricingTimeTables = []string{
	"model_pricing", "model_pricing_bands", "genai_pricing",
}

// typePricingTimesPG converts the pricing tables' updated_at columns from
// text to timestamptz. Older stores kept them as text because pricing
// metadata shared model_pricing (see movePricingMetaPG). An empty time
// becomes NULL. CockroachDB converts a column type only outside a
// transaction and behind an experimental setting, so each table copies the
// times into a new column instead. Every step can be repeated, and
// finishPricingTimeRenamesPG completes the last one, so a run that stops
// partway finishes on the next start. types holds the column types from
// pricingTimeColumnTypesPG.
func typePricingTimesPG(
	ctx context.Context, conn storeExecutor, types map[string]map[string]string,
) error {
	for _, table := range pricingTimeTables {
		if types[table]["updated_at"] != "text" {
			continue
		}
		for _, statement := range []string{
			"ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS updated_at_typed TIMESTAMPTZ",
			"UPDATE " + table + " SET updated_at_typed = NULLIF(updated_at, '')::timestamptz",
			"ALTER TABLE " + table + " DROP COLUMN updated_at",
		} {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("typing pg %s.updated_at: %w", table, err)
			}
		}
		if err := renamePricingTimePG(ctx, conn, table); err != nil {
			return err
		}
	}
	return nil
}

// finishPricingTimeRenamesPG renames updated_at_typed to updated_at on
// each pricing table where typePricingTimesPG dropped the text column but
// stopped before the rename. A renamed table has no text column left, so
// typePricingTimesPG skips it.
func finishPricingTimeRenamesPG(
	ctx context.Context, conn storeExecutor, types map[string]map[string]string,
) error {
	for _, table := range pricingTimeTables {
		columns := types[table]
		if columns["updated_at"] != "" || columns["updated_at_typed"] == "" {
			continue
		}
		if err := renamePricingTimePG(ctx, conn, table); err != nil {
			return err
		}
	}
	return nil
}

func renamePricingTimePG(ctx context.Context, conn storeExecutor, table string) error {
	if _, err := conn.ExecContext(ctx,
		"ALTER TABLE "+table+" RENAME COLUMN updated_at_typed TO updated_at",
	); err != nil {
		return fmt.Errorf("renaming pg %s.updated_at: %w", table, err)
	}
	return nil
}

// pricingTimeColumnTypesPG returns the data types of the pricing tables'
// updated_at columns, and of the column typePricingTimesPG copies them
// into, by table and column.
func pricingTimeColumnTypesPG(
	ctx context.Context, conn hostedQuerier,
) (map[string]map[string]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT table_name, column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name IN ('model_pricing', 'model_pricing_bands', 'genai_pricing')
		  AND column_name IN ('updated_at', 'updated_at_typed')`)
	if err != nil {
		return nil, fmt.Errorf("reading pg pricing column types: %w", err)
	}
	defer rows.Close()
	types := make(map[string]map[string]string)
	for rows.Next() {
		var table, column, dataType string
		if err := rows.Scan(&table, &column, &dataType); err != nil {
			return nil, fmt.Errorf("scanning pg pricing column types: %w", err)
		}
		if types[table] == nil {
			types[table] = make(map[string]string)
		}
		types[table][column] = dataType
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading pg pricing column types: %w", err)
	}
	return types, nil
}

func migrateMoneyColumnsPG(
	ctx context.Context,
	conn *sql.DB,
	existingColumns map[string]map[string]bool,
) error {
	legacyColumns := []struct {
		table  string
		column string
		max    string
		ddl    string
	}{
		{"usage_events", "cost_usd", "9223372036854.775", `
			ALTER TABLE usage_events
			ALTER COLUMN cost_usd TYPE BIGINT
			USING CASE WHEN cost_usd IS NULL THEN NULL
			ELSE ROUND((cost_usd::NUMERIC) * 1000000)::BIGINT END;
			ALTER TABLE usage_events RENAME COLUMN cost_usd TO cost_microdollars`},
		{"cursor_usage_events", "charged_cents", "922337203685477.5", `
			ALTER TABLE cursor_usage_events
			ALTER COLUMN charged_cents TYPE BIGINT
			USING ROUND((charged_cents::NUMERIC) * 10000)::BIGINT;
			ALTER TABLE cursor_usage_events
			RENAME COLUMN charged_cents TO charged_microdollars`},
		{"cursor_usage_events", "cursor_token_fee", "922337203685477.5", `
			ALTER TABLE cursor_usage_events
			ALTER COLUMN cursor_token_fee TYPE BIGINT
			USING ROUND((cursor_token_fee::NUMERIC) * 10000)::BIGINT;
			ALTER TABLE cursor_usage_events
			RENAME COLUMN cursor_token_fee TO cursor_token_fee_microdollars`},
		{"model_pricing", "input_per_mtok", "9223372036854.775", `
			ALTER TABLE model_pricing
			ALTER COLUMN input_per_mtok TYPE BIGINT
			USING ROUND((input_per_mtok::NUMERIC) * 1000000)::BIGINT;
			ALTER TABLE model_pricing RENAME COLUMN input_per_mtok TO input_microdollars_per_mtok`},
		{"model_pricing", "output_per_mtok", "9223372036854.775", `
			ALTER TABLE model_pricing
			ALTER COLUMN output_per_mtok TYPE BIGINT
			USING ROUND((output_per_mtok::NUMERIC) * 1000000)::BIGINT;
			ALTER TABLE model_pricing RENAME COLUMN output_per_mtok TO output_microdollars_per_mtok`},
		{"model_pricing", "cache_creation_per_mtok", "9223372036854.775", `
			ALTER TABLE model_pricing
			ALTER COLUMN cache_creation_per_mtok TYPE BIGINT
			USING ROUND((cache_creation_per_mtok::NUMERIC) * 1000000)::BIGINT;
			ALTER TABLE model_pricing RENAME COLUMN cache_creation_per_mtok TO cache_creation_microdollars_per_mtok`},
		{"model_pricing", "cache_read_per_mtok", "9223372036854.775", `
			ALTER TABLE model_pricing
			ALTER COLUMN cache_read_per_mtok TYPE BIGINT
			USING ROUND((cache_read_per_mtok::NUMERIC) * 1000000)::BIGINT;
			ALTER TABLE model_pricing RENAME COLUMN cache_read_per_mtok TO cache_read_microdollars_per_mtok`},
	}

	needsMigration := false
	for _, migration := range legacyColumns {
		if existingColumns[migration.table][migration.column] {
			needsMigration = true
			break
		}
	}
	if !needsMigration {
		return nil
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning PG microdollar migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(
		hashtext(current_database()), hashtext(current_schema())
	)`); err != nil {
		return fmt.Errorf("locking PG microdollar migration: %w", err)
	}
	existingColumns, err = loadExistingColumns(
		ctx, tx, nil,
		"usage_events", "cursor_usage_events", "model_pricing",
		"model_pricing_bands",
	)
	if err != nil {
		return err
	}

	pending := make([]struct {
		table  string
		column string
		max    string
		ddl    string
	}, 0, len(legacyColumns))
	migrateCursorKeys := false
	for _, migration := range legacyColumns {
		if !existingColumns[migration.table][migration.column] {
			continue
		}
		pending = append(pending, migration)
		if migration.table == "cursor_usage_events" {
			migrateCursorKeys = true
		}
	}
	if len(pending) == 0 {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing PG microdollar migration: %w", err)
		}
		return nil
	}
	for _, migration := range pending {
		query := fmt.Sprintf(`SELECT EXISTS (
			SELECT 1 FROM %s WHERE %s IS NOT NULL
			AND NOT (%s >= 0 AND %s <= %s)
		)`, migration.table, migration.column,
			migration.column, migration.column, migration.max)
		var invalid bool
		if err := tx.QueryRowContext(ctx, query).Scan(&invalid); err != nil {
			return fmt.Errorf("validating PG money column %s.%s: %w",
				migration.table, migration.column, err)
		}
		if invalid {
			return fmt.Errorf("PG money column %s.%s contains a negative, non-finite, or out-of-range value",
				migration.table, migration.column)
		}
		if _, err := tx.ExecContext(ctx, migration.ddl); err != nil {
			return fmt.Errorf("migrating PG money column %s.%s: %w",
				migration.table, migration.column, err)
		}
	}
	if migrateCursorKeys {
		if err := rekeyMigratedCursorUsageEventsPG(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing PG microdollar migration: %w", err)
	}
	return nil
}

func rekeyMigratedCursorUsageEventsPG(ctx context.Context, tx *sql.Tx) error {
	type keyUpdate struct {
		id  int64
		key string
	}
	if _, err := tx.ExecContext(ctx,
		`DROP INDEX IF EXISTS idx_cursor_usage_events_dedup`); err != nil {
		return fmt.Errorf("dropping migrated PG cursor usage index: %w", err)
	}
	var lastID int64
	for {
		updates, err := func() ([]keyUpdate, error) {
			rows, err := tx.QueryContext(ctx, `
			SELECT id, occurred_at, model, kind,
				input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
				charged_microdollars, cursor_token_fee_microdollars,
				user_id, user_email, is_headless
			FROM cursor_usage_events
			WHERE id > $1
			ORDER BY id
			LIMIT 1000`, lastID)
			if err != nil {
				return nil, fmt.Errorf("querying migrated PG cursor usage keys: %w", err)
			}
			defer rows.Close()
			updates := make([]keyUpdate, 0, 1000)
			for rows.Next() {
				var id int64
				var occurredAt time.Time
				var ev db.CursorUsageEvent
				if err := rows.Scan(
					&id, &occurredAt, &ev.Model, &ev.Kind,
					&ev.InputTokens, &ev.OutputTokens,
					&ev.CacheWriteTokens, &ev.CacheReadTokens,
					&ev.Charged.Microdollars, &ev.CursorTokenFee.Microdollars,
					&ev.UserID, &ev.UserEmail, &ev.IsHeadless,
				); err != nil {
					rows.Close()
					return nil, fmt.Errorf("scanning migrated PG cursor usage key: %w", err)
				}
				ev.OccurredAt = occurredAt.UTC().Format(time.RFC3339Nano)
				updates = append(updates, keyUpdate{
					id: id, key: db.CursorUsageEventDedupKey(ev),
				})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("iterating migrated PG cursor usage keys: %w", err)
			}
			if err := rows.Close(); err != nil {
				return nil, fmt.Errorf("closing migrated PG cursor usage keys: %w", err)
			}
			return updates, nil
		}()
		if err != nil {
			return err
		}
		if len(updates) == 0 {
			break
		}
		for _, update := range updates {
			if _, err := tx.ExecContext(ctx,
				`UPDATE cursor_usage_events SET dedup_key = $1 WHERE id = $2`,
				update.key, update.id,
			); err != nil {
				return fmt.Errorf("updating migrated PG cursor usage key: %w", err)
			}
		}
		lastID = updates[len(updates)-1].id
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM cursor_usage_events
		WHERE id IN (
			SELECT id FROM (
				SELECT id, ROW_NUMBER() OVER (
					PARTITION BY dedup_key ORDER BY id
				) AS dedup_rank
				FROM cursor_usage_events
				WHERE dedup_key != ''
			) ranked
			WHERE dedup_rank > 1
		);
		CREATE UNIQUE INDEX idx_cursor_usage_events_dedup
			ON cursor_usage_events (dedup_key)
			WHERE dedup_key != ''`); err != nil {
		return fmt.Errorf("deduplicating migrated PG cursor usage keys: %w", err)
	}
	return nil
}

// lockSyncMetadataRow holds a row lock on the sync_metadata row named key
// until tx ends, creating the row first if needed. A row lock is used instead
// of pg_advisory_xact_lock because supported CockroachDB versions do not
// implement advisory locks, and sync_metadata lives in the target schema, so
// the lock is schema-scoped.
func lockSyncMetadataRow(ctx context.Context, tx *sql.Tx, key string) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sync_metadata (key, value) VALUES ($1, '')
		 ON CONFLICT (key) DO NOTHING`,
		key,
	); err != nil {
		return fmt.Errorf("creating sync_metadata lock row %q: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT value FROM sync_metadata WHERE key = $1 FOR UPDATE`,
		key,
	); err != nil {
		return fmt.Errorf("locking sync_metadata row %q: %w", key, err)
	}
	return nil
}

type wideTokenTablePG struct {
	table   string
	columns []string
}

// wideTokenTablesPG lists counters that add up many requests and can pass the 2.1
// billion that INT holds. Counters of one message are limited far below that.
var wideTokenTablesPG = []wideTokenTablePG{
	// A push needs this first one; the others wait for the schema owner.
	{"cursor_usage_events", []string{"input_tokens", "output_tokens", "cache_write_tokens", "cache_read_tokens"}},
	{"usage_events", []string{
		"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "reasoning_tokens",
	}},
	{"sessions", []string{"total_output_tokens", "peak_context_tokens"}},
}

// tokenColumnsWidePG reports whether these counters are all BIGINT, in one query
// for all tables.
func tokenColumnsWidePG(ctx context.Context, db pgProjectIdentityExecer, tables ...wideTokenTablePG) bool {
	count := 0
	var match []string
	for _, t := range tables {
		count += len(t.columns)
		match = append(match, "(table_name = '"+t.table+"' AND column_name IN ('"+strings.Join(t.columns, "', '")+"'))")
	}
	var wide bool
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) = $1 FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND data_type = 'bigint'
		  AND (`+strings.Join(match, " OR ")+`)`, count).Scan(&wide)
	return err == nil && wide
}

// widenTokenColumnsPG rewrites a table once when its counters are still INT.
func widenTokenColumnsPG(ctx context.Context, db pgProjectIdentityExecer) error {
	if tokenColumnsWidePG(ctx, db, wideTokenTablesPG...) {
		return nil
	}
	for _, t := range wideTokenTablesPG {
		if tokenColumnsWidePG(ctx, db, t) {
			continue
		}
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+t.table+
			" ALTER COLUMN "+strings.Join(t.columns, " TYPE BIGINT, ALTER COLUMN ")+" TYPE BIGINT"); err != nil {
			return fmt.Errorf("widening PG %s token counters: %w", t.table, err)
		}
	}
	return nil
}

// EnsureSchema creates the schema (if needed), then runs
// idempotent CREATE TABLE / ALTER TABLE statements. The schema
// parameter is the unquoted schema name (e.g. "agentsview").
//
// After CREATE SCHEMA, all table DDL uses unqualified names
// because Open() sets search_path to the target schema.
func EnsureSchema(
	ctx context.Context, db *sql.DB, schema string,
) error {
	_, err := ensureSchemaPG(ctx, db, schema, nil)
	return err
}

func deferContentIndexesPG(ctx context.Context, db *sql.DB) (bool, error) {
	version, err := sessionVersionColumnPG(ctx, db)
	if err != nil || version == "crdb_internal_mvcc_timestamp" {
		return false, err
	}
	hasRows, err := pgTableHasRows(ctx, db, "messages")
	return !hasRows, err
}

// ensureSchemaPG is EnsureSchema that also reports whether every optional
// setup step succeeded. A step that failed, for example for lack of a
// privilege, may succeed on a later push.
func ensureSchemaPG(
	ctx context.Context, db *sql.DB, schema string, deferred *bool,
) (optional bool, err error) {
	start := time.Now()
	optional = true
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return false, fmt.Errorf("invalid schema name: %w", err)
	}
	if err := CheckDataVersionCompat(ctx, db); err != nil {
		return false, err
	}
	step := time.Now()
	if _, err := db.ExecContext(ctx,
		"CREATE SCHEMA IF NOT EXISTS "+quoted,
	); err != nil {
		return false, fmt.Errorf("creating pg schema: %w", err)
	}
	log.Printf(
		"pg schema: create schema step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)
	step = time.Now()
	if _, err := db.ExecContext(ctx, coreDDL); err != nil {
		return false, fmt.Errorf("creating pg tables: %w", err)
	}
	optional = ensureFrustrationCountsPG(ctx, db) && optional
	if _, err := db.ExecContext(ctx, frictionDDL); err != nil {
		return false, fmt.Errorf("creating pg friction tables: %w", err)
	}
	if _, err := db.ExecContext(ctx, frictionReviewDDL); err != nil {
		return false, fmt.Errorf("creating pg friction review tables: %w", err)
	}
	if err := backfillFrictionDigestSkippedPG(ctx, db); err != nil {
		return false, err
	}
	if err := ensureRawIngestSchemaPG(ctx, db); err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: core DDL step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)

	// Idempotent column additions for forward compatibility.
	alters := schemaColumnMigrations()
	step = time.Now()
	existingColumns, err := loadExistingColumns(
		ctx, db, alters,
		"usage_events", "cursor_usage_events", "model_pricing",
		"model_pricing_bands",
	)
	if err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: loaded existing columns in %s",
		time.Since(step).Round(time.Millisecond),
	)
	if err := migrateMoneyColumnsPG(ctx, db, existingColumns); err != nil {
		return false, err
	}
	if err := migratePricingLayoutPG(ctx, db); err != nil {
		return false, err
	}
	step = time.Now()
	tokenCoverageColumnsAdded := false
	addedColumns, err := ensureColumns(ctx, db, existingColumns, alters)
	if err != nil {
		return false, err
	}
	// An old schema gets some of these columns only just above.
	if err := widenTokenColumnsPG(ctx, db); err != nil {
		return false, err
	}
	for _, column := range addedColumns {
		switch column {
		case "has_total_output_tokens", "has_peak_context_tokens",
			"has_context_tokens", "has_output_tokens":
			tokenCoverageColumnsAdded = true
		}
	}
	log.Printf(
		"pg schema: column migration step completed in %s"+
			" (%d column(s) added)",
		time.Since(step).Round(time.Millisecond),
		len(addedColumns),
	)
	if err := repairLegacySourceMissingDeletionPG(ctx, db); err != nil {
		return false, err
	}
	step = time.Now()
	remoteScrubbed, err := scrubProjectIdentityGitRemoteCredentialsPG(ctx, db)
	if err != nil {
		return false, err
	}
	if remoteScrubbed {
		log.Printf(
			"pg schema: project identity remote scrub completed in %s",
			time.Since(step).Round(time.Millisecond),
		)
	} else {
		log.Printf(
			"pg schema: project identity remote scrub check completed"+
				" in %s (repair skipped)",
			time.Since(step).Round(time.Millisecond),
		)
	}
	step = time.Now()
	if _, err := db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_sessions_termination_status
		 ON sessions(termination_status)`,
	); err != nil {
		return false, fmt.Errorf(
			"creating idx_sessions_termination_status: %w", err,
		)
	}
	if err := dedupeStoredDialoguePG(ctx, db); err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: dialogue deduplication step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)
	step = time.Now()
	if err := createMissingPreparationIndexesPG(ctx, db); err != nil {
		return false, err
	}
	if err := createPartialIndexesPG(ctx, db); err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: partial indexes step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)
	step = time.Now()
	filled, err := fillMessageUsageCountersPG(ctx, db)
	if err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: message usage counter backfill completed in %s"+
			" (%d row(s) filled)",
		time.Since(step).Round(time.Millisecond), filled,
	)
	step = time.Now()
	if err := backfillIsAutomatedPG(ctx, db); err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: automated-session backfill step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)
	step = time.Now()
	if deferred != nil {
		*deferred, err = deferContentIndexesPG(ctx, db)
		if err != nil {
			return false, err
		}
	}
	if deferred == nil || !*deferred {
		optional = ensureKeywordIndexes(ctx, db, schema) && optional
		if err := createContentSearchIndexesPG(ctx, db); err != nil {
			optional = false
			log.Printf("pg schema: content search indexes unavailable, search will scan: %v", err)
		}
	}
	log.Printf(
		"pg schema: content search index step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)
	if _, err := ensureVectorBaseSchemaPG(ctx, db); err != nil {
		optional = false
		log.Printf("pg schema: vector schema setup failed: %v", err)
	}
	step = time.Now()
	runRepair, err := shouldRunTokenCoverageRepair(
		ctx, db, tokenCoverageColumnsAdded,
	)
	if err != nil {
		return false, err
	}
	if !runRepair {
		optional = ensureUsageChangeJournalPG(ctx, db) && optional
		log.Printf(
			"pg schema: token coverage repair check completed"+
				" in %s (repair skipped)",
			time.Since(step).Round(time.Millisecond),
		)
		log.Printf(
			"pg schema: EnsureSchema completed in %s",
			time.Since(start).Round(time.Millisecond),
		)
		return optional, nil
	}
	log.Printf(
		"pg schema: token coverage repair check completed"+
			" in %s (repair needed)",
		time.Since(step).Round(time.Millisecond),
	)
	step = time.Now()
	if err := backfillTokenCoverageFlags(ctx, db); err != nil {
		return false, err
	}
	log.Printf(
		"pg schema: token coverage backfill step completed in %s",
		time.Since(step).Round(time.Millisecond),
	)
	step = time.Now()
	if err := markTokenCoverageRepairDone(ctx, db); err != nil {
		return false, err
	}
	optional = ensureUsageChangeJournalPG(ctx, db) && optional
	log.Printf(
		"pg schema: token coverage repair marker stored in %s",
		time.Since(step).Round(time.Millisecond),
	)
	log.Printf(
		"pg schema: EnsureSchema completed in %s",
		time.Since(start).Round(time.Millisecond),
	)
	return optional, nil
}

var preparationIndexesPG = []struct{ name, ddl string }{
	{"idx_sessions_data_version", `CREATE INDEX IF NOT EXISTS idx_sessions_data_version ON sessions(data_version)`},
	{"idx_sessions_parentless_workers", `CREATE INDEX IF NOT EXISTS idx_sessions_parentless_workers ON sessions(id) WHERE ` + db.ParentlessWorkerSQL},
	{"idx_sessions_source_missing", `CREATE INDEX IF NOT EXISTS idx_sessions_source_missing ON sessions(id) WHERE deletion_cause = 'source_missing'`},
	// Raw session ID lookups seek on the ID tail instead of scanning every
	// session; see Store.FindSessionIDsByRawSuffix.
	{"idx_sessions_id_tail", `CREATE INDEX IF NOT EXISTS idx_sessions_id_tail ON sessions((` + pgSessionIDTailExpr + `))`},
}

// createMissingPreparationIndexesPG serializes publishers upgrading the same
// archive, since concurrent IF NOT EXISTS creation can still collide.
func createMissingPreparationIndexesPG(ctx context.Context, pg *sql.DB) error {
	missing := false
	for _, index := range preparationIndexesPG {
		missing = missing || !pgHasIndex(ctx, pg, index.name)
	}
	if !missing {
		return nil
	}
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning PG preparation index installation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSyncMetadataRow(ctx, tx, "preparation_indexes_lock"); err != nil {
		return err
	}
	for _, index := range preparationIndexesPG {
		if _, err := tx.ExecContext(ctx, index.ddl); err != nil {
			return fmt.Errorf("creating PG preparation index %s: %w", index.name, err)
		}
	}
	return tx.Commit()
}

// createPartialIndexesPG creates partial indexes on the PG schema.
// Idempotent via IF NOT EXISTS.
func createPartialIndexesPG(ctx context.Context, db pgSessionExecer) error {
	for _, index := range partialIndexesPG {
		if index.name == "idx_sessions_termination_status" {
			continue
		}
		if _, err := db.ExecContext(ctx, index.ddl); err != nil {
			return fmt.Errorf("creating PG index: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx,
		`DROP INDEX IF EXISTS idx_messages_usage_timestamp`,
	); err != nil {
		return fmt.Errorf("dropping legacy PG usage index: %w", err)
	}
	return nil
}

type trigramIndexPG struct{ name, table, column string }

var toolSearchIndexesPG = []trigramIndexPG{
	{"idx_tool_calls_input_trgm", "tool_calls", "input_json"},
	{"idx_tool_calls_result_trgm", "tool_calls", "result_content"},
	{"idx_tool_result_events_content_trgm", "tool_result_events", "content"},
}

func pgTrgmSchema(ctx context.Context, pg hostedQuerier) (string, error) {
	var schema string
	err := pg.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_trgm'`).Scan(&schema)
	if err != nil {
		return "", err
	}
	return quoteIdentifier(schema)
}

var contentSearchIndexesPG = []trigramIndexPG{
	{"idx_messages_content_trgm", "messages", "content"},
	{"idx_messages_dialogue_trgm", "messages", "COALESCE(dialogue_text, content)"},
	{"idx_messages_thinking_trgm", "messages", "thinking_text"},
}

// createContentSearchIndexesPG accelerates content, dialogue, and thinking
// substring searches. Callers decide whether unavailable pg_trgm is fatal.
// The opclass is qualified because the extension can live outside search_path.
func createContentSearchIndexesPG(ctx context.Context, pg interface {
	pgSessionExecer
	hostedQuerier
},
) error {
	if _, err := pg.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
		return err
	}
	quotedExt, err := pgTrgmSchema(ctx, pg)
	if err != nil {
		return err
	}
	// Disable the pending list so continuous ingest cannot grow it unbounded.
	for _, index := range contentSearchIndexesPG {
		if _, err := pg.ExecContext(ctx, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON messages USING gin (%s %s.gin_trgm_ops) WITH (fastupdate = off)`, index.name, searchtext.PostgresText(index.column), quotedExt)); err != nil {
			return err
		}
	}
	// Existing content indexes may still have fastupdate enabled.
	_, err = pg.ExecContext(ctx, `ALTER INDEX idx_messages_content_trgm SET (fastupdate = off)`)
	return err
}

// BuildToolSearchIndexes installs or repairs the optional tool-text indexes.
// Without extension installation, pg_trgm must already be in public.
func BuildToolSearchIndexes(ctx context.Context, pg *sql.DB, schema string, installExtension bool) error {
	complete, err := createMissingToolSearchIndexesPG(ctx, pg, schema, installExtension)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("tool search indexes are unavailable or another build is running")
	}
	return nil
}

func createMissingToolSearchIndexesPG(ctx context.Context, pg *sql.DB, schema string, installExtension bool) (complete bool, err error) {
	quotedSchema, err := quoteIdentifier(schema)
	if err != nil {
		return false, err
	}
	ext, err := pgTrgmSchema(ctx, pg)
	if errors.Is(err, sql.ErrNoRows) {
		if !installExtension {
			return false, nil
		}
		version, versionErr := sessionVersionColumnPG(ctx, pg)
		if versionErr != nil {
			return false, versionErr
		}
		if version == "crdb_internal_mvcc_timestamp" {
			return false, nil
		}
		if _, err := pg.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
			return false, err
		}
		ext, err = pgTrgmSchema(ctx, pg)
	}
	if err != nil {
		return false, err
	}
	if !installExtension && ext != `"public"` {
		return false, nil
	}
	if ready, err := toolSearchIndexesReady(ctx, pg, schema); err != nil || ready {
		return ready, err
	}
	conn, err := pg.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	cleanupDone := pgConnCleanupDone(conn)
	const lockSQL = `hashtextextended('agentsview-tool-indexes:' || $1, 0)`
	var locked bool
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(`+lockSQL+`)`, schema).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, nil
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var unlocked bool
		unlockErr := conn.QueryRowContext(cleanupCtx, `SELECT pg_advisory_unlock(`+lockSQL+`)`, schema).Scan(&unlocked)
		if unlockErr != nil || !unlocked {
			discardPGConn(cleanupCtx, conn, cleanupDone)
			if err == nil {
				err = fmt.Errorf("unlock tool search indexes: %w", errors.Join(unlockErr, errors.New("advisory unlock failed")))
				complete = false
			}
		}
	}()
	if err := ensureTrigramIndexesPG(ctx, conn, schema, quotedSchema, ext, toolSearchIndexesPG); err != nil {
		return false, err
	}
	return toolSearchIndexesReady(ctx, conn, schema)
}

func ensureTrigramIndexesPG(ctx context.Context, conn *sql.Conn, schema, quotedSchema, ext string, indexes []trigramIndexPG) error {
	for _, index := range indexes {
		ready, err := trigramIndexReady(ctx, conn, schema, index)
		if err != nil {
			return err
		}
		if ready {
			continue
		}
		if _, err = conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+quotedSchema+`.`+index.name); err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, fmt.Sprintf(`CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s.%s USING gin (%s %s.gin_trgm_ops) WITH (fastupdate = off)`, index.name, quotedSchema, index.table, searchtext.PostgresText(index.column), ext)); err != nil {
			return err
		}
	}
	return nil
}

func toolSearchIndexesReady(ctx context.Context, db hostedQuerier, schema string) (bool, error) {
	ready := true
	for _, index := range toolSearchIndexesPG {
		valid, err := trigramIndexReady(ctx, db, schema, index)
		if err != nil {
			return false, err
		}
		ready = ready && valid
	}
	return ready, nil
}

func trigramIndexReady(ctx context.Context, db hostedQuerier, schema string, index trigramIndexPG) (bool, error) {
	var valid, matches bool
	var expression string
	err := db.QueryRowContext(ctx, `SELECT i.indisvalid,
		COALESCE(am.amname = 'gin' AND tbl.relname = $3
		AND i.indnkeyatts = 1 AND i.indnatts = 1 AND i.indpred IS NULL
		AND opc.opcname = 'gin_trgm_ops', FALSE),
		COALESCE(pg_get_expr(i.indexprs, i.indrelid), a.attname::text, '')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		JOIN pg_class tbl ON tbl.oid = i.indrelid
		JOIN pg_am am ON am.oid = c.relam
		LEFT JOIN pg_attribute a ON a.attrelid = tbl.oid AND a.attnum = i.indkey[0]
		LEFT JOIN pg_opclass opc ON opc.oid = i.indclass[0]
		WHERE n.nspname = $1 AND c.relname = $2`, schema, index.name, index.table).Scan(&valid, &matches, &expression)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Only replace a recognized legacy index or an interrupted build.
	if matches && expression == index.column {
		return false, nil
	}
	if !matches || expression != searchtext.PostgresText(index.column) {
		return false, fmt.Errorf("index %s has a different definition", index.name)
	}
	return valid, nil
}

// backfillIsAutomatedPG corrects stale automation verdicts. Per-row
// classifier stamps track freshness when available; deleting the global
// metadata key requests a complete recheck.
// Run repairs that bump updated_at first, because they clear audit stamps.
func backfillIsAutomatedPG(
	ctx context.Context, pg *sql.DB,
) error {
	_, err := backfillIsAutomatedPGWithProgress(ctx, pg)
	return err
}

// runSchemaDataRepairsPG runs the correctness repairs that
// EnsureSchema performs: it recomputes is_automated, backfills
// source-curation baselines, scrubs stored project remotes, fills message
// usage counters an older binary left empty, and repairs token-coverage
// flags. The one-time automation tracking installation
// holds an exclusive sessions lock until commit, blocking reads and writes.
// Subsequent repairs use row-level writes.
func runSchemaDataRepairsPG(ctx context.Context, db *sql.DB) error {
	if _, err := runSourceCurationBackfill(ctx, db, false); err != nil {
		return err
	}
	if err := backfillCodexThreadScopePG(ctx, db); err != nil {
		return err
	}
	if err := dedupeStoredDialoguePG(ctx, db); err != nil {
		return err
	}
	if err := repairLegacySourceMissingDeletionPG(ctx, db); err != nil {
		return err
	}
	if _, err := scrubProjectIdentityGitRemoteCredentialsPG(ctx, db); err != nil {
		return err
	}
	if _, err := fillMessageUsageCountersPG(ctx, db); err != nil {
		return err
	}
	if err := backfillIsAutomatedPG(ctx, db); err != nil {
		return err
	}
	runRepair, err := shouldRunTokenCoverageRepair(ctx, db, false)
	if err != nil {
		return err
	}
	if !runRepair {
		return nil
	}
	if err := backfillTokenCoverageFlags(ctx, db); err != nil {
		return err
	}
	return markTokenCoverageRepairDone(ctx, db)
}

// dedupeStoredDialoguePG applies db.StoredDialogue to rows pushed before it:
// a dialogue_text that repeats content on a message without thinking text
// becomes a marked NULL, which search already reads as content. Rows already
// deduped by an older release have no classification evidence. The migration
// key and UPDATE share one statement so any failure retries the whole rewrite.
func dedupeStoredDialoguePG(ctx context.Context, pg pgSessionExecer) error {
	_, err := pg.ExecContext(ctx, `
		WITH migration AS (
			INSERT INTO sync_metadata (key, value) VALUES ($1, '1')
			ON CONFLICT (key) DO NOTHING RETURNING key
		)
		UPDATE messages SET dialogue_text = NULL, dialogue_is_content = TRUE
		WHERE dialogue_text = content AND thinking_text = ''
		  AND EXISTS (SELECT 1 FROM migration)`, dialogueDedupeMetadataKey)
	if err != nil {
		return fmt.Errorf("removing duplicate dialogue text: %w", err)
	}
	return nil
}

// codexThreadIDPattern matches the ID of a Codex thread, but not of its pages.
const codexThreadIDPattern = `(^|~)(codex|traex|augure-code):[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`

// Backfill only thread deletion decisions present before per-file identities.
// The marker and updates share one statement so retries cannot widen subsequent
// per-file actions. Hosted raw curation uses separate tables and identities.
func backfillCodexThreadScopePG(ctx context.Context, pg pgSessionExecer) error {
	_, err := pg.ExecContext(ctx, `
		WITH migration AS (
			INSERT INTO sync_metadata (key, value) VALUES ($1, '1')
			ON CONFLICT (key) DO NOTHING RETURNING key
		), exclusions AS (
			UPDATE excluded_sessions SET include_codex_pages = TRUE
			WHERE id ~ $2 AND EXISTS (SELECT 1 FROM migration)
			RETURNING id
		)
		UPDATE sessions SET trash_includes_codex_pages = TRUE,
			source_trash_includes_codex_pages = (source_deleted_at IS NOT NULL)
		WHERE id ~ $2 AND agent IN ('codex', 'traex', 'augure-code')
		  AND provenance_kind = 'legacy' AND deleted_at IS NOT NULL
		  AND deletion_cause IS DISTINCT FROM 'source_missing'
		  AND EXISTS (SELECT 1 FROM migration)`, codexThreadScopeMetadataKey, codexThreadIDPattern)
	if err != nil {
		return fmt.Errorf("preserving legacy Codex deletion scope: %w", err)
	}
	return nil
}

const repairLegacySourceMissingDeletionSQL = `
		UPDATE sessions
		SET deleted_at = NULL,
		    source_deleted_at = NULL,
		    deletion_cause = NULL,
		    updated_at = NOW()
		WHERE deletion_cause = 'source_missing'`

// repairLegacySourceMissingDeletionPG restores mirror rows written while
// source absence was represented as deletion. Source availability is local
// SQLite sync state; PostgreSQL retains only user-owned deletion state.
func repairLegacySourceMissingDeletionPG(ctx context.Context, pg *sql.DB) error {
	_, err := pg.ExecContext(ctx, repairLegacySourceMissingDeletionSQL)
	if err != nil {
		return fmt.Errorf("repairing legacy PG source-missing deletions: %w", err)
	}
	return nil
}

func backfillSourceCurationBaselines(
	ctx context.Context, pg pgSessionExecer,
) error {
	if _, err := pg.ExecContext(ctx,
		`UPDATE sessions
		 SET source_display_name = display_name
		 WHERE source_display_name IS NULL`,
	); err != nil {
		return fmt.Errorf(
			"backfilling PG source display-name baselines: %w", err,
		)
	}
	if _, err := pg.ExecContext(ctx,
		`UPDATE sessions
		 SET source_deleted_at = deleted_at
		 WHERE source_deleted_at IS NULL`,
	); err != nil {
		return fmt.Errorf(
			"backfilling PG source deleted-at baselines: %w", err,
		)
	}
	return nil
}

func runSourceCurationBackfill(
	ctx context.Context, db pgProjectIdentityExecer, sourceCurationColumnsAdded bool,
) (bool, error) {
	runRepair, err := shouldRunSourceCurationBackfill(
		ctx, db, sourceCurationColumnsAdded,
	)
	if err != nil {
		return false, err
	}
	if !runRepair {
		return false, nil
	}
	if err := backfillSourceCurationBaselines(ctx, db); err != nil {
		return false, err
	}
	if err := markSourceCurationBackfillDone(ctx, db); err != nil {
		return false, err
	}
	return true, nil
}

func shouldRunSourceCurationBackfill(
	ctx context.Context, db pgProjectIdentityExecer, sourceCurationColumnsAdded bool,
) (bool, error) {
	if sourceCurationColumnsAdded {
		return true, nil
	}

	var done bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM sync_metadata
			WHERE key = $1
		)`,
		sourceCurationBackfillMetadataKey,
	).Scan(&done); err != nil {
		return false, fmt.Errorf(
			"probing source curation backfill metadata: %w", err,
		)
	}
	return !done, nil
}

func markSourceCurationBackfillDone(
	ctx context.Context, db pgSessionExecer,
) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO sync_metadata (key, value)
		 VALUES ($1, '1')
		 ON CONFLICT (key) DO UPDATE
		 SET value = EXCLUDED.value`,
		sourceCurationBackfillMetadataKey,
	)
	if err != nil {
		return fmt.Errorf(
			"storing source curation backfill metadata: %w", err,
		)
	}
	return nil
}

func scrubProjectIdentityGitRemoteCredentialsPG(
	ctx context.Context, db *sql.DB,
) (bool, error) {
	var done bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM sync_metadata
			WHERE key = $1
		)`,
		projectIdentityRemoteScrubMetadataKey,
	).Scan(&done); err != nil {
		return false, fmt.Errorf(
			"probing project identity remote scrub metadata: %w", err,
		)
	}
	if done {
		return false, nil
	}

	rows, err := db.QueryContext(ctx, `
		SELECT source_archive_id, source_archive_salt,
			project, machine, root_path, git_remote, git_remote_name,
			repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		FROM source_project_identity_observations
		WHERE git_remote != ''
		ORDER BY project, machine, root_path, git_remote`)
	if err != nil {
		return false, fmt.Errorf(
			"listing pg project identity remotes for scrub: %w", err,
		)
	}
	defer rows.Close()

	type pendingScrub struct {
		obs       export.ProjectIdentityObservation
		rawRemote string
	}
	var pending []pendingScrub
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		if err := rows.Scan(
			&obs.SourceArchiveID,
			&obs.SourceArchiveSalt,
			&obs.Project,
			&obs.Machine,
			&obs.RootPath,
			&obs.GitRemote,
			&obs.GitRemoteName,
			&obs.RepositoryPath,
			&obs.WorktreeName,
			&obs.WorktreeRootPath,
			&obs.WorktreeRelationship,
			&obs.CheckoutState,
			&obs.GitBranch,
			&obs.RemoteResolution,
			&obs.RemoteCandidateCount,
			&obs.ObservedAt,
			&obs.NormalizedRemote,
			&obs.KeySource,
			&obs.Key,
		); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf(
				"scanning pg project identity remote for scrub: %w", err,
			)
		}
		sanitized := export.SanitizeGitRemoteForStorage(obs.GitRemote)
		if sanitized == obs.GitRemote {
			continue
		}
		pending = append(pending, pendingScrub{
			obs:       obs,
			rawRemote: obs.GitRemote,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf(
			"iterating pg project identity remotes for scrub: %w", err,
		)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf(
			"closing pg project identity remotes for scrub: %w", err,
		)
	}

	for _, scrub := range pending {
		obs := export.SanitizeStoredProjectIdentityObservation(scrub.obs)
		if err := upsertProjectIdentityObservation(
			ctx, db, obs, scrub.rawRemote,
		); err != nil {
			return false, fmt.Errorf(
				"upserting scrubbed pg project identity remote: %w", err,
			)
		}
		if _, err := db.ExecContext(ctx, `
			DELETE FROM source_project_identity_observations
			WHERE source_archive_id = $1 AND project = $2 AND machine = $3
			  AND root_path = $4 AND git_remote = $5`,
			scrub.obs.SourceArchiveID, scrub.obs.Project, scrub.obs.Machine,
			scrub.obs.RootPath, scrub.rawRemote,
		); err != nil {
			return false, fmt.Errorf(
				"removing raw pg project identity remote: %w", err,
			)
		}
	}
	if err := markProjectIdentityRemoteScrubDone(ctx, db); err != nil {
		return false, err
	}
	return len(pending) > 0, nil
}

func markProjectIdentityRemoteScrubDone(
	ctx context.Context, db *sql.DB,
) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO sync_metadata (key, value)
		 VALUES ($1, '1')
		 ON CONFLICT (key) DO UPDATE
		 SET value = EXCLUDED.value`,
		projectIdentityRemoteScrubMetadataKey,
	)
	if err != nil {
		return fmt.Errorf(
			"storing project identity remote scrub metadata: %w", err,
		)
	}
	return nil
}

func loadExistingColumns(
	ctx context.Context, db pgSessionQueryer, alters []columnMigration,
	extraTables ...string,
) (map[string]map[string]bool, error) {
	tablesSeen := map[string]bool{}
	var tables []string
	for _, table := range extraTables {
		if tablesSeen[table] {
			continue
		}
		tablesSeen[table] = true
		tables = append(tables, table)
	}
	for _, a := range alters {
		if tablesSeen[a.table] {
			continue
		}
		tablesSeen[a.table] = true
		tables = append(tables, a.table)
	}

	existing := map[string]map[string]bool{}
	if len(tables) == 0 {
		return existing, nil
	}

	pb := &paramBuilder{}
	phs := make([]string, len(tables))
	for i, table := range tables {
		phs[i] = pb.add(table)
	}
	rows, err := db.QueryContext(ctx,
		`SELECT table_name, column_name
		 FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name IN (`+strings.Join(phs, ",")+`)`,
		pb.args...,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"loading existing PG columns: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, fmt.Errorf(
				"scanning existing PG columns: %w", err,
			)
		}
		if existing[table] == nil {
			existing[table] = map[string]bool{}
		}
		existing[table][column] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating existing PG columns: %w", err,
		)
	}
	return existing, nil
}

func ensureColumns(
	ctx context.Context, db pgProjectIdentityExecer,
	existing map[string]map[string]bool,
	migrations []columnMigration,
) ([]string, error) {
	type tableAdds struct {
		table      string
		migrations []columnMigration
	}

	byTable := map[string]*tableAdds{}
	var tables []*tableAdds
	for _, migration := range migrations {
		if existing[migration.table][migration.column] {
			continue
		}
		adds := byTable[migration.table]
		if adds == nil {
			adds = &tableAdds{table: migration.table}
			byTable[migration.table] = adds
			tables = append(tables, adds)
		}
		adds.migrations = append(adds.migrations, migration)
	}

	var added []string
	for _, adds := range tables {
		quotedTable, err := quoteIdentifier(adds.table)
		if err != nil {
			return nil, fmt.Errorf(
				"invalid PG migration table %q: %w",
				adds.table, err,
			)
		}
		clauses := make([]string, len(adds.migrations))
		for i, migration := range adds.migrations {
			clauses[i] = "ADD COLUMN IF NOT EXISTS " +
				migration.def
		}
		stmt := "ALTER TABLE " + quotedTable + " " +
			strings.Join(clauses, ", ")
		step := time.Now()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return nil, fmt.Errorf(
				"adding %d column(s) to %s: %w",
				len(adds.migrations), adds.table, err,
			)
		}
		log.Printf(
			"pg schema: added %d column(s) to %s in %s",
			len(adds.migrations), adds.table,
			time.Since(step).Round(time.Millisecond),
		)
		if existing[adds.table] == nil {
			existing[adds.table] = map[string]bool{}
		}
		for _, migration := range adds.migrations {
			existing[adds.table][migration.column] = true
			added = append(added, migration.column)
		}
	}
	if existing["excluded_sessions"]["include_codex_pages"] {
		// Thread scope compares the source deletion baseline, including on
		// hosted upgrades that do not call EnsureSchema.
		sourceCurationColumnsAdded := slices.Contains(added, "source_display_name") ||
			slices.Contains(added, "source_deleted_at")
		step := time.Now()
		sourceBackfilled, err := runSourceCurationBackfill(
			ctx, db, sourceCurationColumnsAdded,
		)
		if err != nil {
			return nil, err
		}
		if sourceBackfilled {
			log.Printf(
				"pg schema: source curation baseline backfill"+
					" completed in %s",
				time.Since(step).Round(time.Millisecond),
			)
		} else {
			log.Printf(
				"pg schema: source curation baseline backfill"+
					" check completed in %s (repair skipped)",
				time.Since(step).Round(time.Millisecond),
			)
		}
		if err := backfillCodexThreadScopePG(ctx, db); err != nil {
			return nil, err
		}
	}
	return added, nil
}

func shouldRunTokenCoverageRepair(
	ctx context.Context, db *sql.DB, tokenCoverageColumnsAdded bool,
) (bool, error) {
	if tokenCoverageColumnsAdded {
		return true, nil
	}

	var done bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM sync_metadata
			WHERE key = $1
		)`,
		tokenCoverageRepairMetadataKey,
	).Scan(&done); err != nil {
		return false, fmt.Errorf(
			"probing token coverage repair metadata: %w", err,
		)
	}
	if done {
		return false, nil
	}

	var hasSessions bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sessions LIMIT 1)`,
	).Scan(&hasSessions); err != nil {
		return false, fmt.Errorf(
			"probing token coverage repair sessions: %w", err,
		)
	}
	return hasSessions, nil
}

func markTokenCoverageRepairDone(
	ctx context.Context, db *sql.DB,
) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO sync_metadata (key, value)
		 VALUES ($1, '1')
		 ON CONFLICT (key) DO UPDATE
		 SET value = EXCLUDED.value`,
		tokenCoverageRepairMetadataKey,
	)
	if err != nil {
		return fmt.Errorf(
			"storing token coverage repair metadata: %w", err,
		)
	}
	return nil
}

func backfillTokenCoverageFlags(
	ctx context.Context, db *sql.DB,
) error {
	if _, err := backfillMessageTokenCoverage(ctx, db); err != nil {
		return err
	}
	if _, err := backfillSessionTokenCoverage(ctx, db); err != nil {
		return err
	}
	return nil
}

func backfillMessageTokenCoverage(
	ctx context.Context, db *sql.DB,
) (int, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT session_id, ordinal, token_usage, context_tokens,
			output_tokens, has_context_tokens, has_output_tokens
		 FROM messages
		 WHERE (has_context_tokens = FALSE OR has_output_tokens = FALSE)
		   AND (token_usage != ''
			OR context_tokens != 0
			OR output_tokens != 0)`,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"querying pg message token backfill candidates: %w", err,
		)
	}
	defer rows.Close()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf(
			"beginning pg message token backfill transaction: %w",
			err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`UPDATE messages
		 SET has_context_tokens = $1, has_output_tokens = $2
		 WHERE session_id = $3 AND ordinal = $4`,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"preparing pg message token backfill update: %w", err,
		)
	}
	defer stmt.Close()

	updated := 0
	for rows.Next() {
		var sessionID, tokenUsage string
		var ordinal, contextTokens, outputTokens int
		var hasContext, hasOutput bool
		if err := rows.Scan(
			&sessionID, &ordinal, &tokenUsage, &contextTokens,
			&outputTokens, &hasContext, &hasOutput,
		); err != nil {
			return updated, fmt.Errorf(
				"scanning pg message token backfill candidate: %w", err,
			)
		}
		backfilledContext, backfilledOutput := inferTokenCoverage(
			[]byte(tokenUsage), contextTokens, outputTokens,
			hasContext, hasOutput,
		)
		if backfilledContext == hasContext &&
			backfilledOutput == hasOutput {
			continue
		}
		if _, err := stmt.ExecContext(
			ctx, backfilledContext, backfilledOutput,
			sessionID, ordinal,
		); err != nil {
			return updated, fmt.Errorf(
				"updating pg message token backfill %s/%d: %w",
				sessionID, ordinal, err,
			)
		}
		updated++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return updated, fmt.Errorf(
			"committing pg message token backfill transaction: %w",
			err,
		)
	}
	return updated, nil
}

func backfillSessionTokenCoverage(
	ctx context.Context, conn *sql.DB,
) (int, error) {
	candidates, err := loadPGSessionCoverageCandidates(ctx, conn)
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	msgCoverage, err := batchLoadPGMessageCoverage(
		ctx, conn, candidates,
	)
	if err != nil {
		return 0, err
	}

	updates := db.ComputeSessionCoverageUpdates(
		candidates, msgCoverage,
	)
	if len(updates) == 0 {
		return 0, nil
	}
	return applyPGSessionCoverageUpdates(ctx, conn, updates)
}

func loadPGSessionCoverageCandidates(
	ctx context.Context, conn *sql.DB,
) ([]db.SessionCoverageCandidate, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT id, total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens
		 FROM sessions
		 WHERE has_total_output_tokens = FALSE
		    OR has_peak_context_tokens = FALSE`,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"querying pg session token backfill candidates: %w",
			err,
		)
	}
	defer rows.Close()

	var candidates []db.SessionCoverageCandidate
	for rows.Next() {
		var c db.SessionCoverageCandidate
		if err := rows.Scan(
			&c.ID, &c.TotalOutputTokens,
			&c.PeakContextTokens, &c.HasTotal, &c.HasPeak,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning pg session token backfill candidate: %w",
				err,
			)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func batchLoadPGMessageCoverage(
	ctx context.Context, conn *sql.DB,
	candidates []db.SessionCoverageCandidate,
) (map[string][2]bool, error) {
	coverage := map[string][2]bool{}
	for start := 0; start < len(candidates); start += tokenCoverageBackfillBatchSize {
		if err := func() error {
			end := min(
				start+tokenCoverageBackfillBatchSize,
				len(candidates),
			)
			batch := candidates[start:end]
			args := make([]any, len(batch))
			placeholders := make([]string, len(batch))
			for i, c := range batch {
				args[i] = c.ID
				placeholders[i] = fmt.Sprintf("$%d", i+1)
			}
			rows, err := conn.QueryContext(ctx,
				`SELECT session_id, has_context_tokens,
				has_output_tokens
			 FROM messages
			 WHERE session_id IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if err != nil {
				return fmt.Errorf(
					"querying pg session message coverage: %w", err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var sessionID string
				var hasContext, hasOutput bool
				if err := rows.Scan(
					&sessionID, &hasContext, &hasOutput,
				); err != nil {
					rows.Close()
					return fmt.Errorf(
						"scanning pg session message coverage: %w",
						err,
					)
				}
				entry := coverage[sessionID]
				entry[0] = entry[0] || hasContext
				entry[1] = entry[1] || hasOutput
				coverage[sessionID] = entry
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return coverage, nil
}

func applyPGSessionCoverageUpdates(
	ctx context.Context, conn *sql.DB,
	updates []db.SessionCoverageUpdate,
) (int, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf(
			"beginning pg session token backfill transaction: %w",
			err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`UPDATE sessions
		 SET has_total_output_tokens = $1,
		     has_peak_context_tokens = $2
		 WHERE id = $3`,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"preparing pg session token backfill update: %w", err,
		)
	}
	defer stmt.Close()

	updated := 0
	for _, u := range updates {
		if _, err := stmt.ExecContext(
			ctx, u.HasTotal, u.HasPeak, u.ID,
		); err != nil {
			return updated, fmt.Errorf(
				"updating pg session token backfill %s: %w",
				u.ID, err,
			)
		}
		updated++
	}
	if err := tx.Commit(); err != nil {
		return updated, fmt.Errorf(
			"committing pg session token backfill transaction: %w",
			err,
		)
	}
	return updated, nil
}

func inferTokenCoverage(
	tokenUsage []byte,
	contextTokens, outputTokens int,
	hasContext, hasOutput bool,
) (bool, bool) {
	return parser.InferTokenPresence(
		tokenUsage, contextTokens, outputTokens,
		hasContext, hasOutput,
	)
}

// CheckSchemaCompat verifies that the PG schema has all columns
func pgHasTable(ctx context.Context, db hostedQuerier, name string) bool {
	var n int
	err := db.QueryRowContext(ctx,
		"SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1",
		name,
	).Scan(&n)
	return err == nil && n == 1
}

// pgHasIndex reports whether an index of the given name exists in the
// current schema.
func pgHasIndex(ctx context.Context, db *sql.DB, name string) bool {
	var n int
	err := db.QueryRowContext(ctx,
		`SELECT 1 FROM pg_indexes
		 WHERE schemaname = current_schema() AND indexname = $1`,
		name,
	).Scan(&n)
	return err == nil && n == 1
}

// required by query paths. This is a read-only probe that works
// against any PG role. Returns nil if compatible, or an error
// describing what is missing.
func CheckSchemaCompat(
	ctx context.Context, db *sql.DB,
) error {
	if _, err := db.ExecContext(ctx, `SELECT id, agent, occurred_at, model, kind, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, charged_microdollars, cursor_token_fee_microdollars, user_id, user_email, is_headless, dedup_key, fingerprint FROM cursor_usage_conversations LIMIT 0`); err != nil {
		return fmt.Errorf("cursor_usage_conversations table missing required columns: %w", err)
	}
	_, err := db.ExecContext(ctx,
		`SELECT updated_at, `+pgSessionCols+`
		 FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing required columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT source_display_name, source_deleted_at, deletion_cause, source_trash_includes_codex_pages, owner_marker, external_parent_session_id, parser_relationship_type, relationship_inferred, spawn_linked, received_by_push
		 FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing curation columns: %w", err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT id, include_codex_pages, owner_marker, machine, agent FROM excluded_sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"excluded_sessions table missing required columns: %w", err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT session_id, alias_id FROM session_aliases LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"session_aliases table missing required columns: %w", err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT call_index, file_path, observed_outcome, observed_repeat, sequence_ending FROM tool_calls LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"tool_calls table missing required columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT session_id, ordinal, role, content, thinking_text, dialogue_text, dialogue_is_content,
			timestamp, has_thinking, has_tool_use,
			content_length, is_system, model, reasoning_effort, token_usage,
			context_tokens, output_tokens, provider_id,
			usage_output_tokens, usage_web_search_requests,
			has_context_tokens, has_output_tokens,
			claude_message_id, claude_request_id,
			source_type, source_subtype, prompt_source, direct_skills, source_uuid,
			source_parent_uuid, is_sidechain,
			is_compact_boundary
		 FROM messages LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"messages table missing required columns: %w",
			err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT source_archive_id, source_archive_salt
		 FROM source_archives LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"source_archives table missing required columns: %w", err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT session_id, created_at
		 FROM starred_sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"starred_sessions table missing required columns: %w",
			err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT id, session_id, message_id, ordinal,
			source_uuid, note, created_at
		 FROM pinned_messages LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"pinned_messages table missing required columns: %w",
			err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens
		 FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing token columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT quality_signal_version, short_prompt_count,
			unstructured_start, missing_success_criteria_count,
			missing_verification_count, duplicate_prompt_count,
			no_code_context_count, runaway_tool_loop_count
		 FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing quality signal columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT event_index FROM tool_result_events LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"tool_result_events table missing required columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT id, provider_id, cost_microdollars FROM usage_events LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"usage_events table missing required columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT session_id, `+planUsageColumns+`
		 FROM session_plan_usage LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"session_plan_usage table missing required columns: %w",
			err,
		)
	}

	_, err = db.ExecContext(ctx,
		`SELECT session_id, `+sessionUsageTotalColumns+`
		 FROM session_usage_totals LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"session_usage_totals table missing required columns: %w",
			err,
		)
	}

	hasModelPricing := true
	_, err = db.ExecContext(ctx,
		`SELECT input_microdollars_per_mtok,
			output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok,
			cache_creation_1h_microdollars_per_mtok,
			cache_read_microdollars_per_mtok
		 FROM model_pricing LIMIT 0`)
	if err != nil {
		if !isUndefinedTable(err) {
			return fmt.Errorf(
				"model_pricing table missing required columns: %w",
				err,
			)
		}
		hasModelPricing = false
	}

	if hasModelPricing {
		types, err := pricingTimeColumnTypesPG(ctx, db)
		if err != nil {
			return err
		}
		for _, table := range pricingTimeTables {
			if types[table]["updated_at"] == "text" {
				return errors.New(
					"pg pricing tables come from an older agentsview version; " +
						"run `agentsview replica pg push` to upgrade them")
			}
		}

		_, err = db.ExecContext(ctx,
			`SELECT model_pattern, above_input_tokens,
				input_microdollars_per_mtok, output_microdollars_per_mtok,
				cache_creation_microdollars_per_mtok,
				cache_creation_1h_microdollars_per_mtok,
				cache_read_microdollars_per_mtok, updated_at
			 FROM model_pricing_bands LIMIT 0`)
		if err != nil {
			return fmt.Errorf(
				"model_pricing_bands table missing required columns: %w",
				err,
			)
		}

		_, err = db.ExecContext(ctx,
			`SELECT singleton, version, source_ref, source, data_json, updated_at
			 FROM genai_pricing LIMIT 0`)
		if err != nil {
			return fmt.Errorf(
				"genai_pricing table missing required columns: %w",
				err,
			)
		}
	}

	_, err = db.ExecContext(ctx,
		`SELECT id, type, date_from, date_to, project, agent,
			model, prompt, content, kind, schema_version,
			template_id, template_version, aggregate_hash,
			cache_key, cache_status, provenance_json,
			structured_json, created_at
		 FROM insights LIMIT 0`)
	if err != nil {
		return fmt.Errorf("insights table missing required columns: %w", err)
	}

	if pgHasTable(ctx, db, "cursor_usage_events") {
		_, err = db.ExecContext(ctx,
			`SELECT id, agent, occurred_at, model, kind,
				input_tokens, output_tokens,
				cache_write_tokens, cache_read_tokens,
				charged_microdollars, cursor_token_fee_microdollars,
				user_id, user_email, is_headless, dedup_key
			 FROM cursor_usage_events LIMIT 0`)
		if err != nil {
			return fmt.Errorf(
				"cursor_usage_events table missing required columns: %w",
				err,
			)
		}
	}

	_, err = db.ExecContext(ctx,
		`SELECT id, session_id, rule_name, confidence, location_kind,
			message_ordinal, call_index, event_index,
			match_start, match_end, match_index,
			redacted_match, rules_version
		 FROM secret_findings LIMIT 0`)
	if err != nil {
		return fmt.Errorf("secret_findings table missing required columns: %w", err)
	}
	_, err = db.ExecContext(ctx,
		`SELECT source_archive_id, source_archive_salt,
			project, machine, root_path, git_remote, git_remote_name,
			repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		 FROM source_project_identity_observations LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"source_project_identity_observations table missing required columns: %w",
			err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT source_archive_id, source_database_generation,
			source_session_id, project, machine, root_path, git_remote,
			git_remote_name, repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		 FROM source_session_project_identity_snapshots LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"source session project identity snapshots missing required columns: %w",
			err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT source_archive_id, source_database_generation, file_path
		 FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing provenance columns: %w", err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT source_archive_id, machine, path_prefix, layout, project,
			pattern, original_project, enabled, updated_at
		 FROM source_worktree_project_mappings LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"source_worktree_project_mappings table missing required columns: %w",
			err,
		)
	}
	_, err = db.ExecContext(ctx,
		`SELECT key, value FROM sync_metadata LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sync_metadata table missing required columns: %w", err)
	}
	_, err = db.ExecContext(ctx,
		`SELECT session_id, source_kind, message_ordinal, call_index, event_index,
			image_index, image_hash, processor, provider, model, revision, text
		 FROM image_text LIMIT 0`)
	if err != nil {
		return fmt.Errorf("image_text table missing required columns: %w", err)
	}
	return nil
}

// checkPushSchemaCompat verifies session columns written only by push.
// CheckSchemaCompat also checks sync_metadata because PG serve reads machine
// display labels from it.
func checkPushSchemaCompat(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		`SELECT prompt_evidence_discarded, offered_curation FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing push columns: %w", err)
	}
	_, err = db.ExecContext(ctx,
		`SELECT friction_count, friction_rules_version, friction_hash FROM sessions LIMIT 0`)
	if err != nil {
		return fmt.Errorf(
			"sessions table missing friction columns: %w", err)
	}
	if _, err = db.ExecContext(ctx, `SELECT error_group_key FROM friction_findings LIMIT 0`); err != nil {
		return fmt.Errorf("friction_findings table missing error group key: %w", err)
	}
	if _, err = db.ExecContext(ctx, `SELECT origin FROM commit_links LIMIT 0`); err != nil {
		return fmt.Errorf("commit_links table missing origin column: %w", err)
	}
	if _, err = db.ExecContext(ctx, `SELECT origin FROM retained_commit_links LIMIT 0`); err != nil {
		return fmt.Errorf("retained_commit_links table missing origin column: %w", err)
	}
	return nil
}

// pushSchemaCurrent reports whether the PG schema has everything a push
// needs. CheckSchemaCompat covers the read and PG serve write paths but does
// not require push-only sessions.prompt_evidence_discarded (verified by
// checkPushSchemaCompat), model_pricing (always queried by syncModelPricing)
// or cursor_usage_events (written by syncCursorUsageEvents), so probe those
// explicitly. Friction findings are also written by push-only paths.
// It also requires the cursor dedup index, which the cursor usage
// insert relies on for ON CONFLICT dedup. When any of these is missing the
// caller must run EnsureSchema so push migrates the schema instead of failing
// or duplicating rows.
func pushSchemaCurrent(ctx context.Context, db *sql.DB) bool {
	if err := CheckSchemaCompat(ctx, db); err != nil {
		return false
	}
	if err := checkPushSchemaCompat(ctx, db); err != nil {
		return false
	}
	if !pgHasTable(ctx, db, "commit_links") ||
		!pgHasTable(ctx, db, "retained_commit_links") ||
		!pgHasTable(ctx, db, "model_pricing") ||
		!pgHasTable(ctx, db, "model_pricing_bands") ||
		!pgHasTable(ctx, db, "genai_pricing") ||
		!pgHasTable(ctx, db, "source_archives") ||
		!pgHasTable(ctx, db, "source_project_identity_observations") ||
		!pgHasTable(ctx, db, "source_project_identity_observation_scopes") ||
		!pgHasTable(ctx, db, "source_session_project_identity_snapshots") ||
		!pgHasTable(ctx, db, "source_session_project_identity_snapshot_scopes") ||
		!pgHasTable(ctx, db, "source_worktree_project_mappings") ||
		!pgHasTable(ctx, db, "source_worktree_project_mapping_scopes") ||
		!pgHasTable(ctx, db, "diagnostic_events") ||
		!pgHasTable(ctx, db, "friction_digests") ||
		!pgHasTable(ctx, db, "friction_digest_sessions") ||
		!pgHasTable(ctx, db, "friction_digest_skipped_sessions") ||
		!pgHasTable(ctx, db, "friction_patterns") ||
		!pgHasTable(ctx, db, "friction_issue_links") ||
		!pgHasTable(ctx, db, "friction_filing_state") ||
		!pgHasTable(ctx, db, "cursor_usage_events") ||
		!pgHasTable(ctx, db, "cursor_usage_conversations") ||
		!pgHasTable(ctx, db, "friction_findings") {
		return false
	}
	// bulkInsertCursorUsageEvents dedups via a targetless ON CONFLICT
	// DO NOTHING, which only suppresses duplicates when this partial
	// unique index exists. Fall back to EnsureSchema when it is missing
	// so repeated pushes cannot duplicate cursor usage rows.
	// A push may provision the schema for a read-only serve role. Include
	// the Activity index so that upgrading through push installs it too.
	return tokenColumnsWidePG(ctx, db, wideTokenTablesPG[0]) &&
		pgHasIndex(ctx, db, "idx_cursor_usage_events_dedup") &&
		pgHasIndex(ctx, db, "idx_cursor_usage_conversations_dedup") &&
		pgHasIndex(ctx, db, "idx_tool_result_events_terminal")
}

// CheckDataVersionCompat rejects PG datasets containing rows written by a
// newer agentsview parser. PG does not have SQLite's global user_version, so
// sessions carry the parser version.
func CheckDataVersionCompat(ctx context.Context, pg *sql.DB) error {
	return checkDataVersionCompat(ctx, pg)
}

const maxDataVersionSQL = `SELECT COALESCE(MAX(data_version), 0) FROM sessions`

func checkDataVersionCompat(ctx context.Context, pg hostedQuerier) error {
	var version int
	err := pg.QueryRowContext(ctx,
		maxDataVersionSQL,
	).Scan(&version)
	if err != nil {
		if isUndefinedTable(err) || isUndefinedColumn(err) {
			return nil
		}
		return fmt.Errorf("checking PG data version: %w", err)
	}
	if version > db.CurrentDataVersion() {
		return &db.DataVersionTooNewError{DatabaseVersion: version, BinaryVersion: db.CurrentDataVersion()}
	}
	return nil
}

// errInsufficientFrictionPrivileges marks a privilege pre-check failure during
// friction reconciliation so startup fallback recognizes it alongside SQLSTATE
// 42501 / 25006 errors.
var errInsufficientFrictionPrivileges = errors.New("insufficient privileges on friction tables")

// IsReadOnlyError returns true when the error indicates a PG
// read-only or insufficient-privilege condition (SQLSTATE 25006
// or 42501), or a privilege pre-check failure on friction tables.
// Uses pgconn.PgError for reliable SQLSTATE matching.
func IsReadOnlyError(err error) bool {
	if errors.Is(err, errInsufficientFrictionPrivileges) {
		return true
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code == "25006" || pgErr.Code == "42501"
	}
	return false
}
