-- Sessions table
CREATE TABLE IF NOT EXISTS sessions (
    id          TEXT PRIMARY KEY,
    project     TEXT NOT NULL,
    machine     TEXT NOT NULL DEFAULT 'local',
    agent       TEXT NOT NULL DEFAULT 'claude',
    agent_label TEXT NOT NULL DEFAULT '',
    entrypoint  TEXT NOT NULL DEFAULT '',
    session_kind TEXT NOT NULL DEFAULT '',
    first_message TEXT,
    display_name TEXT,
    session_name TEXT,
    started_at  TEXT,
    ended_at    TEXT,
    message_count INTEGER NOT NULL DEFAULT 0,
    user_message_count INTEGER NOT NULL DEFAULT 0,
    file_path   TEXT,
    file_size   INTEGER,
    file_mtime  INTEGER,
    next_ordinal INTEGER NOT NULL DEFAULT 0,
    last_entry_uuid TEXT,
    -- SQLite-only sync bookkeeping: whether the Claude full parser fell
    -- back to linear processing for this file (NULL = unknown/legacy or
    -- non-Claude). Read by the incremental parser to skip fork
    -- detection on linear-bound transcripts. Like next_ordinal and
    -- last_entry_uuid, this is machine-local parse state deliberately
    -- not pushed to PostgreSQL or ClickHouse: parsers never run against
    -- those read-side stores, and any copy that drops it degrades to
    -- the conservative NULL verdict (full parse re-derives it).
    claude_linear_parse INTEGER,
    -- SQLite-only split of a migrated Grok summary's turn count.
    grok_legacy_turns INTEGER NOT NULL DEFAULT 0,
    file_inode  INTEGER,
    file_device INTEGER,
    file_hash   TEXT,
    local_modified_at TEXT,
    transcript_revision TEXT NOT NULL DEFAULT '0',
    usage_generation TEXT,
    parent_session_id TEXT,
    parser_parent_session_id TEXT,
    parser_relationship_type TEXT,
    -- 1 when the parser marked the session subagent only because it is a
    -- parentless headless run, not because of an explicit child marker.
    relationship_inferred INTEGER NOT NULL DEFAULT 0,
    -- 1 once a spawn edge or launcher link has given the session a parent.
    -- It survives the deletion of that parent.
    spawn_linked INTEGER NOT NULL DEFAULT 0,
    relationship_type TEXT NOT NULL DEFAULT '',
    total_output_tokens INTEGER NOT NULL DEFAULT 0,
    peak_context_tokens INTEGER NOT NULL DEFAULT 0,
    has_total_output_tokens INTEGER NOT NULL DEFAULT 0,
    has_peak_context_tokens INTEGER NOT NULL DEFAULT 0,
    is_automated INTEGER NOT NULL DEFAULT 0,
    automation_audit INTEGER NOT NULL DEFAULT 1,
    tool_failure_signal_count INTEGER NOT NULL DEFAULT 0,
    tool_retry_count INTEGER NOT NULL DEFAULT 0,
    edit_churn_count INTEGER NOT NULL DEFAULT 0,
    consecutive_failure_max INTEGER NOT NULL DEFAULT 0,
    outcome TEXT NOT NULL DEFAULT 'unknown',
    outcome_confidence TEXT NOT NULL DEFAULT 'low',
    ended_with_role TEXT NOT NULL DEFAULT '',
    final_failure_streak INTEGER NOT NULL DEFAULT 0,
    signals_pending_since TEXT,
    compaction_count INTEGER NOT NULL DEFAULT 0,
    mid_task_compaction_count INTEGER NOT NULL DEFAULT 0,
    context_pressure_max REAL,
    health_score INTEGER,
    health_grade TEXT,
    has_tool_calls INTEGER NOT NULL DEFAULT 0,
    has_context_data INTEGER NOT NULL DEFAULT 0,
    quality_signal_version INTEGER NOT NULL DEFAULT 0,
    short_prompt_count INTEGER NOT NULL DEFAULT 0,
    unstructured_start INTEGER NOT NULL DEFAULT 0,
    missing_success_criteria_count INTEGER NOT NULL DEFAULT 0,
    missing_verification_count INTEGER NOT NULL DEFAULT 0,
    duplicate_prompt_count INTEGER NOT NULL DEFAULT 0,
    no_code_context_count INTEGER NOT NULL DEFAULT 0,
    runaway_tool_loop_count INTEGER NOT NULL DEFAULT 0,
    data_version INTEGER NOT NULL DEFAULT 0,
    cwd TEXT NOT NULL DEFAULT '',
    start_cwd TEXT NOT NULL DEFAULT '',
    git_branch TEXT NOT NULL DEFAULT '',
    -- JSON array of parser-derived pull request links; '' when none.
    pr_links TEXT NOT NULL DEFAULT '',
    structured_pr_links TEXT NOT NULL DEFAULT '',
    source_session_id TEXT NOT NULL DEFAULT '',
    forked_from_session_id TEXT NOT NULL DEFAULT '',
    source_version TEXT NOT NULL DEFAULT '',
    group_key TEXT NOT NULL DEFAULT '',
    transcript_fidelity TEXT NOT NULL DEFAULT '',
    parser_malformed_lines INTEGER NOT NULL DEFAULT 0,
    is_truncated INTEGER NOT NULL DEFAULT 0,
    -- SQLite-only sync bookkeeping (like next_ordinal): TRUE when the
    -- last write to this row went through the incremental-append path
    -- rather than a full re-normalization. Consumed only by parse-diff
    -- to suppress benign incremental-vs-full skew; deliberately not
    -- pushed to replicas.
    last_write_incremental INTEGER NOT NULL DEFAULT 0,
    deleted_at  TEXT,
    -- Before revert pages had separate IDs, trash covered the whole thread.
    -- A restore ends that inherited scope; later trash actions are per-file.
    trash_includes_codex_pages INTEGER NOT NULL DEFAULT 0,
    -- Retained for compatibility with older archives and mirrors. New source
    -- availability state is stored independently in source_missing_at.
    deletion_cause TEXT,
    -- SQLite-only sync state. A missing source must not hide or trash the
    -- archived session; it only prevents freshness checks from skipping a
    -- reparse when that source returns.
    source_missing_at TEXT,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    termination_status TEXT,
    secret_leak_count INTEGER NOT NULL DEFAULT 0,
    secrets_rules_version TEXT NOT NULL DEFAULT '',
    friction_count INTEGER NOT NULL DEFAULT 0,
    friction_rules_version TEXT NOT NULL DEFAULT '',
    friction_hash TEXT NOT NULL DEFAULT '',
    sync_marker TEXT
);

-- schema batch

-- First accepted push snapshots remain reserved even after permanent deletion.
-- No session foreign key: receipts also copy before sessions during a rebuild.
CREATE TABLE IF NOT EXISTS session_push_receipts (
    session_id    TEXT PRIMARY KEY,
    source_origin TEXT NOT NULL,
    payload_hash  TEXT NOT NULL
);

-- provider_freshness stores per-component stat digests that providers
-- with multi-file on-disk layouts (currently Codebuff and Freebuff)
-- compute for the engine's stat-only freshness pre-check. The
-- (agent, file_path) composite key isolates the namespace per provider
-- so a future multi-file agent (Omnigent, Zed virtual paths, etc.)
-- can opt in without schema changes. stat_hash is INTEGER (signed
-- in SQLite but always non-negative; FNV-1a 64 outputs that fit the
-- same int64 representation).
CREATE TABLE IF NOT EXISTS provider_freshness (
    agent         TEXT NOT NULL,
    file_path     TEXT NOT NULL,
    stat_hash     INTEGER NOT NULL,
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (agent, file_path)
);
CREATE INDEX IF NOT EXISTS idx_provider_freshness_updated_at
    ON provider_freshness(updated_at);

-- Messages table with ordinal for efficient range queries
CREATE TABLE IF NOT EXISTS messages (
    id             INTEGER PRIMARY KEY,
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ordinal        INTEGER NOT NULL,
    role           TEXT NOT NULL,
    content        TEXT NOT NULL,
    thinking_text  TEXT NOT NULL DEFAULT '',
    dialogue_text  TEXT,
    dialogue_is_content INTEGER NOT NULL DEFAULT 0,
    timestamp      TEXT,
    has_thinking   INTEGER NOT NULL DEFAULT 0,
    has_tool_use   INTEGER NOT NULL DEFAULT 0,
    content_length INTEGER NOT NULL DEFAULT 0,
    is_system      INTEGER NOT NULL DEFAULT 0,
    model TEXT NOT NULL DEFAULT '',
    reasoning_effort TEXT NOT NULL DEFAULT '',
    token_usage TEXT NOT NULL DEFAULT '',
    context_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    usage_output_tokens INTEGER NOT NULL DEFAULT 0,
    usage_web_search_requests INTEGER NOT NULL DEFAULT 0,
    provider_id TEXT NOT NULL DEFAULT '',
    has_context_tokens INTEGER NOT NULL DEFAULT 0,
    has_output_tokens INTEGER NOT NULL DEFAULT 0,
    claude_message_id TEXT NOT NULL DEFAULT '',
    claude_request_id TEXT NOT NULL DEFAULT '',
    source_type TEXT NOT NULL DEFAULT '',
    source_subtype TEXT NOT NULL DEFAULT '',
    prompt_source TEXT NOT NULL DEFAULT '',
    direct_skills TEXT NOT NULL DEFAULT '',
    source_uuid TEXT NOT NULL DEFAULT '',
    source_parent_uuid TEXT NOT NULL DEFAULT '',
    is_sidechain INTEGER NOT NULL DEFAULT 0,
    is_compact_boundary INTEGER NOT NULL DEFAULT 0,
    UNIQUE(session_id, ordinal)
);

-- Durable, bounded artifact publication state. The export queue intentionally
-- has no foreign key: a deleted locally-owned session remains pending until a
-- checkpoint publishes its removal. Acknowledged rows remain as generation
-- authority, so this table is bounded by historical archive session IDs rather
-- than only the currently dirty set.
CREATE TABLE IF NOT EXISTS artifact_export_queue (
    session_id  TEXT PRIMARY KEY,
    enqueued_at TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    -- Compare-and-ack token. Repeated writes retain their FIFO timestamp but
    -- advance generation, including multiple writes in one SQLite millisecond.
    generation INTEGER NOT NULL DEFAULT 1,
    -- Acknowledgement clears pending but retains the row as durable generation
    -- authority, preventing an old claim from becoming valid after requeue.
    pending INTEGER NOT NULL DEFAULT 1,
    rejected_generation INTEGER,
    last_error TEXT NOT NULL DEFAULT '',
    rejected_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_artifact_export_queue_pending
    ON artifact_export_queue(pending, enqueued_at, session_id);

CREATE TABLE IF NOT EXISTS artifact_publications (
    origin             TEXT NOT NULL,
    session_id         TEXT NOT NULL,
    manifest_hash      TEXT NOT NULL,
    source_fingerprint TEXT NOT NULL,
    PRIMARY KEY(origin, session_id)
);

CREATE TABLE IF NOT EXISTS artifact_publication_revisions (
    origin   TEXT PRIMARY KEY,
    revision INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS artifact_checkpoint_heads (
    origin             TEXT PRIMARY KEY,
    sequence           INTEGER NOT NULL,
    publication_revision INTEGER NOT NULL,
    session_map_sha256 TEXT NOT NULL,
    checkpoint_sha256  TEXT NOT NULL,
    checkpoint_size    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS artifact_checkpoint_floors (
    origin   TEXT PRIMARY KEY,
    sequence INTEGER NOT NULL
);

INSERT INTO artifact_checkpoint_floors(origin, sequence)
SELECT origin, sequence FROM artifact_checkpoint_heads WHERE true
ON CONFLICT(origin) DO UPDATE SET
    sequence = max(artifact_checkpoint_floors.sequence, excluded.sequence);

-- Stats table maintained by triggers
CREATE TABLE IF NOT EXISTS stats (
    key   TEXT PRIMARY KEY,
    value INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO stats (key, value) VALUES ('session_count', 0);
INSERT OR IGNORE INTO stats (key, value) VALUES ('message_count', 0);

-- Triggers for stats maintenance
CREATE TRIGGER IF NOT EXISTS sessions_insert_stats AFTER INSERT ON sessions BEGIN
    UPDATE stats SET value = value + 1 WHERE key = 'session_count';
END;

-- schema batch

CREATE TRIGGER IF NOT EXISTS sessions_delete_stats AFTER DELETE ON sessions BEGIN
    UPDATE stats SET value = value - 1 WHERE key = 'session_count';
END;

CREATE TRIGGER IF NOT EXISTS messages_insert_stats AFTER INSERT ON messages BEGIN
    UPDATE stats SET value = value + 1 WHERE key = 'message_count';
END;

CREATE TRIGGER IF NOT EXISTS messages_delete_stats AFTER DELETE ON messages BEGIN
    UPDATE stats SET value = value - 1 WHERE key = 'message_count';
END;

-- Indexes
CREATE INDEX IF NOT EXISTS idx_sessions_ended
    ON sessions(ended_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_sessions_search_recency
    ON sessions(julianday(COALESCE(ended_at, started_at)) DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_sessions_project
    ON sessions(project);
CREATE INDEX IF NOT EXISTS idx_sessions_machine
    ON sessions(machine);
CREATE INDEX IF NOT EXISTS idx_messages_session_ordinal
    ON messages(session_id, ordinal);
CREATE INDEX IF NOT EXISTS idx_messages_velocity
    ON messages(session_id, ordinal, role, timestamp, content_length);
CREATE INDEX IF NOT EXISTS idx_messages_session_role
    ON messages(session_id, role);

CREATE INDEX IF NOT EXISTS idx_sessions_parent
    ON sessions(parent_session_id)
    WHERE parent_session_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_sessions_file_path
    ON sessions(file_path)
    WHERE file_path IS NOT NULL;
-- Analytics indexes
CREATE INDEX IF NOT EXISTS idx_sessions_started
    ON sessions(started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_effective_start
    ON sessions(COALESCE(NULLIF(started_at, ''), created_at));
CREATE INDEX IF NOT EXISTS idx_sessions_message_count
    ON sessions(message_count);
CREATE INDEX IF NOT EXISTS idx_sessions_user_message_count
    ON sessions(user_message_count);
CREATE INDEX IF NOT EXISTS idx_sessions_agent
    ON sessions(agent);

-- Session-level usage events. These complement message-level
-- messages.token_usage rows for agents that only expose aggregate
-- session accounting.
CREATE TABLE IF NOT EXISTS usage_events (
    id INTEGER PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    message_ordinal INTEGER,
    source TEXT NOT NULL,
    model TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cache_creation_input_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_input_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens INTEGER NOT NULL DEFAULT 0,
    cost_microdollars INTEGER,
    cost_status TEXT NOT NULL DEFAULT '',
    cost_source TEXT NOT NULL DEFAULT '',
    occurred_at TEXT,
    dedup_key TEXT NOT NULL DEFAULT '',
    -- occurred_at as UTC Unix microseconds, NULL when blank or unparseable.
    -- Its indexes are created after archives that predate it gain it.
    occurred_at_us INTEGER
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_events_dedup
    ON usage_events(session_id, source, dedup_key)
    WHERE dedup_key != '';
CREATE INDEX IF NOT EXISTS idx_usage_events_session
    ON usage_events(session_id);

-- Per-session plan usage and live-capture coverage. Codex cloud reports
-- usage as shares of plan limits and credits, not tokens, so these never
-- become usage_events. A row holds the latest plan usage report and the
-- newest outcome after it, the live-capture coverage, or both.
CREATE TABLE IF NOT EXISTS session_plan_usage (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    has_plan_usage INTEGER NOT NULL DEFAULT 0,
    data_as_of TEXT,
    data_status TEXT NOT NULL DEFAULT '',
    usage_source TEXT NOT NULL DEFAULT '',
    weekly_percent REAL,
    five_hour_percent REAL,
    credits TEXT,
    groups_json TEXT NOT NULL DEFAULT '[]',
    is_final INTEGER NOT NULL DEFAULT 0,
    outcome_kind TEXT NOT NULL DEFAULT '',
    outcome_at TEXT,
    counted_under TEXT NOT NULL DEFAULT '',
    has_coverage INTEGER NOT NULL DEFAULT 0,
    last_capture_at TEXT,
    uncaptured_turns INTEGER NOT NULL DEFAULT 0
);

-- A usage total the agent recorded for a whole session, such as Claude
-- Code's cost-state. It overlaps the session's usage rows, and with
-- subagent_scope 'included' its subagents' rows, so usage queries never read
-- it; session usage shows it next to AgentsView's totals.
CREATE TABLE IF NOT EXISTS session_usage_totals (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    source TEXT NOT NULL,
    subagent_scope TEXT NOT NULL DEFAULT '',
    cost_microdollars INTEGER,
    incomplete INTEGER NOT NULL DEFAULT 0,
    models_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE IF NOT EXISTS cursor_usage_events (
    id INTEGER PRIMARY KEY,
    cache_source_id INTEGER,
    agent TEXT NOT NULL DEFAULT 'cursor',
    occurred_at TEXT NOT NULL,
    model TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    charged_microdollars INTEGER NOT NULL DEFAULT 0,
    cursor_token_fee_microdollars INTEGER NOT NULL DEFAULT 0,
    user_id TEXT NOT NULL DEFAULT '',
    user_email TEXT NOT NULL DEFAULT '',
    account_user_id TEXT NOT NULL DEFAULT '',
    account_polled_at TEXT NOT NULL DEFAULT '',
    conversation_id TEXT NOT NULL DEFAULT '',
    is_headless INTEGER NOT NULL DEFAULT 0,
    dedup_key TEXT NOT NULL DEFAULT ''
);

-- schema batch

CREATE UNIQUE INDEX IF NOT EXISTS idx_cursor_usage_events_dedup
    ON cursor_usage_events(dedup_key)
    WHERE dedup_key != '';
CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_occurred
    ON cursor_usage_events(occurred_at);
CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_model
    ON cursor_usage_events(model);

CREATE TABLE IF NOT EXISTS cursor_account_polls (
    account_user_id TEXT NOT NULL,
    hour_start INTEGER NOT NULL,
    polled_at TEXT NOT NULL,
    PRIMARY KEY (account_user_id, hour_start)
);
CREATE INDEX IF NOT EXISTS idx_cursor_account_polls_hour ON cursor_account_polls(hour_start);

-- Tool calls table
CREATE TABLE IF NOT EXISTS tool_calls (
    id         INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL
        REFERENCES messages(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL
        REFERENCES sessions(id) ON DELETE CASCADE,
    tool_name  TEXT NOT NULL,
    category   TEXT NOT NULL,
    tool_use_id TEXT,
    input_json  TEXT,
    skill_name  TEXT,
    result_content_length INTEGER,
    result_content        TEXT,
    subagent_session_id TEXT,
    file_path  TEXT,
    call_index INTEGER,
    observed_outcome TEXT,
    observed_repeat TEXT,
    sequence_ending TEXT,
    repository_touches TEXT,
    payload_stripped INTEGER
);

CREATE INDEX IF NOT EXISTS idx_tool_calls_session
    ON tool_calls(session_id);
CREATE INDEX IF NOT EXISTS idx_tool_calls_session_tool_use
    ON tool_calls(session_id, tool_use_id)
    WHERE tool_use_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tool_calls_session_category
    ON tool_calls(session_id, category);
-- idx_tool_calls_message backs the ON DELETE CASCADE from
-- messages(id). Without it SQLite full-scans tool_calls per
-- deleted message row, which makes ReplaceSessionMessages
-- O(messages * tool_calls) and stalls sync once tool_calls
-- grows large.
CREATE INDEX IF NOT EXISTS idx_tool_calls_message
    ON tool_calls(message_id);
CREATE INDEX IF NOT EXISTS idx_tool_calls_category
    ON tool_calls(category);
CREATE INDEX IF NOT EXISTS idx_tool_calls_skill
    ON tool_calls(skill_name)
    WHERE skill_name IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tool_calls_subagent
    ON tool_calls(subagent_session_id)
    WHERE subagent_session_id IS NOT NULL;

-- Tool result events table: canonical chronological tool outputs.
CREATE TABLE IF NOT EXISTS tool_result_events (
    id                       INTEGER PRIMARY KEY,
    session_id               TEXT NOT NULL
        REFERENCES sessions(id) ON DELETE CASCADE,
    tool_call_message_ordinal INTEGER NOT NULL,
    call_index               INTEGER NOT NULL DEFAULT 0,
    tool_use_id              TEXT,
    agent_id                 TEXT,
    subagent_session_id      TEXT,
    source                   TEXT NOT NULL,
    status                   TEXT NOT NULL,
    content                  TEXT NOT NULL,
    content_length           INTEGER NOT NULL DEFAULT 0,
    timestamp                TEXT,
    event_index              INTEGER NOT NULL DEFAULT 0,
    raw_content_digest       BLOB,
    summary_participates     INTEGER
);

CREATE INDEX IF NOT EXISTS idx_tool_result_events_session
    ON tool_result_events(session_id);
CREATE INDEX IF NOT EXISTS idx_tool_result_events_call
    ON tool_result_events(
        session_id,
        tool_call_message_ordinal,
        call_index,
        event_index
    );

-- Raw identity is independent of stored display bytes, which may be blanked.
CREATE INDEX IF NOT EXISTS idx_tool_result_events_identity
    ON tool_result_events(session_id, tool_call_message_ordinal, call_index,
                          agent_id, status, raw_content_digest)
    WHERE raw_content_digest IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tool_result_events_summary
    ON tool_result_events(session_id, tool_call_message_ordinal, call_index,
                          (summary_participates IS NULL OR raw_content_digest IS NULL),
                          summary_participates, event_index);

-- Insights table for AI-generated activity insights
CREATE TABLE IF NOT EXISTS insights (
    id          INTEGER PRIMARY KEY,
    type        TEXT NOT NULL,
    date_from   TEXT NOT NULL,
    date_to     TEXT NOT NULL,
    project     TEXT,
    agent       TEXT NOT NULL,
    model       TEXT,
    prompt      TEXT,
    content     TEXT NOT NULL,
    kind        TEXT NOT NULL DEFAULT '',
    schema_version TEXT NOT NULL DEFAULT '',
    template_id TEXT NOT NULL DEFAULT '',
    template_version TEXT NOT NULL DEFAULT '',
    aggregate_hash TEXT NOT NULL DEFAULT '',
    cache_key   TEXT NOT NULL DEFAULT '',
    cache_status TEXT NOT NULL DEFAULT '',
    provenance_json TEXT NOT NULL DEFAULT '',
    structured_json TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX IF NOT EXISTS idx_insights_lookup
    ON insights(type, date_from, date_to, project);

CREATE INDEX IF NOT EXISTS idx_insights_created
    ON insights(created_at DESC);

-- schema batch

-- Recall entries: reviewed, reusable facts learned from prior sessions.
-- These are not raw transcript chunks: each row is an accepted recall entry with
-- provenance back to the session archive.
CREATE TABLE IF NOT EXISTS recall_entries (
    id                TEXT PRIMARY KEY,
    type              TEXT NOT NULL,
    scope             TEXT NOT NULL,
    status            TEXT NOT NULL DEFAULT 'accepted',
    review_state      TEXT NOT NULL DEFAULT 'unreviewed_auto',
    title             TEXT NOT NULL,
    body              TEXT NOT NULL,
    trigger           TEXT NOT NULL DEFAULT '',
    confidence        REAL,
    uncertainty       TEXT NOT NULL DEFAULT '',
    project           TEXT NOT NULL DEFAULT '',
    cwd               TEXT NOT NULL DEFAULT '',
    git_branch        TEXT NOT NULL DEFAULT '',
    agent             TEXT NOT NULL DEFAULT '',
    source_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    source_episode_id TEXT NOT NULL DEFAULT '',
    source_run_id     TEXT NOT NULL DEFAULT '',
    extractor_method  TEXT NOT NULL DEFAULT '',
    model             TEXT NOT NULL DEFAULT '',
    transferable      INTEGER NOT NULL DEFAULT 0,
    provenance_ok     INTEGER NOT NULL DEFAULT 0,
    supersedes_entry_id TEXT NOT NULL DEFAULT '',
    superseded_by_entry_id TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at        TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX IF NOT EXISTS idx_recall_entries_context
    ON recall_entries(project, cwd, git_branch, agent);
CREATE INDEX IF NOT EXISTS idx_recall_entries_type_scope
    ON recall_entries(type, scope, status);
CREATE INDEX IF NOT EXISTS idx_recall_entries_source_session
    ON recall_entries(source_session_id);
CREATE INDEX IF NOT EXISTS idx_recall_entries_source_episode
    ON recall_entries(source_episode_id);
CREATE INDEX IF NOT EXISTS idx_recall_entries_source_run
    ON recall_entries(source_run_id, source_session_id, review_state);
CREATE INDEX IF NOT EXISTS idx_recall_entries_updated
    ON recall_entries(updated_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_recall_entries_supersession
    ON recall_entries(supersedes_entry_id, superseded_by_entry_id);

-- Monotonic source revision for Recall vector freshness. Unlike timestamps,
-- this cannot collide when several corpus mutations happen in one clock tick.
CREATE TABLE IF NOT EXISTS recall_corpus_state (
    singleton INTEGER PRIMARY KEY,
    revision  INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO recall_corpus_state (singleton, revision) VALUES (1, 0);

-- Ranked Recall pagination must be invalidated by every entry or evidence
-- mutation that can change query membership, ordering, or score. This is
-- deliberately separate from recall_corpus_state: embedding freshness only
-- tracks the accepted fields sent to the embedding provider.
CREATE TABLE IF NOT EXISTS recall_query_state (
    singleton INTEGER PRIMARY KEY,
    revision  INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO recall_query_state (singleton, revision) VALUES (1, 0);

-- Compact per-entry mutation sequence for bounded Recall vector refreshes.
-- One row per identity is enough: an incremental reader needs only the latest
-- state after its completed corpus revision, not every intermediate edit.
CREATE TABLE IF NOT EXISTS recall_embedding_changes (
    entry_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_recall_embedding_changes_revision
    ON recall_embedding_changes(revision, entry_id);
INSERT OR IGNORE INTO recall_embedding_changes (entry_id, revision)
SELECT recall_entries.id, recall_corpus_state.revision
FROM recall_entries CROSS JOIN recall_corpus_state
WHERE recall_corpus_state.singleton = 1;

DROP TRIGGER IF EXISTS trg_recall_corpus_insert;
CREATE TRIGGER IF NOT EXISTS trg_recall_corpus_insert
AFTER INSERT ON recall_entries
WHEN NEW.status = 'accepted'
BEGIN
    UPDATE recall_corpus_state SET revision = revision + 1 WHERE singleton = 1;
    INSERT INTO recall_embedding_changes (entry_id, revision)
    SELECT NEW.id, revision FROM recall_corpus_state WHERE singleton = 1
    ON CONFLICT(entry_id) DO UPDATE SET revision = excluded.revision;
END;

DROP TRIGGER IF EXISTS trg_recall_corpus_update;
CREATE TRIGGER IF NOT EXISTS trg_recall_corpus_update
AFTER UPDATE ON recall_entries
WHEN (OLD.status = 'accepted') <> (NEW.status = 'accepted')
  OR (NEW.status = 'accepted' AND (
      OLD.title IS NOT NEW.title
      OR OLD.body IS NOT NEW.body
      OR OLD.trigger IS NOT NEW.trigger
  ))
BEGIN
    UPDATE recall_corpus_state SET revision = revision + 1 WHERE singleton = 1;
    INSERT INTO recall_embedding_changes (entry_id, revision)
    SELECT NEW.id, revision FROM recall_corpus_state WHERE singleton = 1
    ON CONFLICT(entry_id) DO UPDATE SET revision = excluded.revision;
END;

DROP TRIGGER IF EXISTS trg_recall_corpus_delete;
CREATE TRIGGER IF NOT EXISTS trg_recall_corpus_delete
AFTER DELETE ON recall_entries
WHEN OLD.status = 'accepted'
BEGIN
    UPDATE recall_corpus_state SET revision = revision + 1 WHERE singleton = 1;
    INSERT INTO recall_embedding_changes (entry_id, revision)
    SELECT OLD.id, revision FROM recall_corpus_state WHERE singleton = 1
    ON CONFLICT(entry_id) DO UPDATE SET revision = excluded.revision;
END;


-- schema batch

DROP TRIGGER IF EXISTS trg_recall_query_entry_insert;
DROP TRIGGER IF EXISTS trg_recall_query_entry_update;
DROP TRIGGER IF EXISTS trg_recall_query_entry_delete;
CREATE TRIGGER IF NOT EXISTS trg_recall_query_entry_insert
AFTER INSERT ON recall_entries BEGIN
    UPDATE recall_query_state SET revision = revision + 1 WHERE singleton = 1;
END;
CREATE TRIGGER IF NOT EXISTS trg_recall_query_entry_update
AFTER UPDATE ON recall_entries BEGIN
    UPDATE recall_query_state SET revision = revision + 1 WHERE singleton = 1;
END;
CREATE TRIGGER IF NOT EXISTS trg_recall_query_entry_delete
AFTER DELETE ON recall_entries BEGIN
    UPDATE recall_query_state SET revision = revision + 1 WHERE singleton = 1;
END;

-- Recall-entry deletion journal: preserves the identity of hard-deleted
-- entries long enough for an incremental vector refresh to remove their
-- disposable mirror documents without scanning the complete served corpus.
CREATE TABLE IF NOT EXISTS recall_embedding_deletions (
    entry_id   TEXT PRIMARY KEY,
    deleted_at TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX IF NOT EXISTS idx_recall_embedding_deletions_updated
    ON recall_embedding_deletions(deleted_at DESC, entry_id);

DROP TRIGGER IF EXISTS trg_recall_embedding_deletion;
CREATE TRIGGER IF NOT EXISTS trg_recall_embedding_deletion
AFTER DELETE ON recall_entries
BEGIN
    INSERT INTO recall_embedding_deletions (entry_id, deleted_at)
    VALUES (OLD.id, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
    ON CONFLICT(entry_id) DO UPDATE SET deleted_at = excluded.deleted_at;
END;

DROP TRIGGER IF EXISTS trg_recall_embedding_reinsert;
CREATE TRIGGER IF NOT EXISTS trg_recall_embedding_reinsert
AFTER INSERT ON recall_entries
WHEN EXISTS (
    SELECT 1 FROM recall_embedding_deletions WHERE entry_id = NEW.id
)
BEGIN
    DELETE FROM recall_embedding_deletions WHERE entry_id = NEW.id;
END;

CREATE TABLE IF NOT EXISTS recall_evidence (
    id                    INTEGER PRIMARY KEY,
    entry_id             TEXT NOT NULL
        REFERENCES recall_entries(id) ON DELETE CASCADE,
    session_id            TEXT NOT NULL
        REFERENCES sessions(id) ON DELETE CASCADE,
    message_start_ordinal INTEGER NOT NULL,
    message_end_ordinal   INTEGER NOT NULL,
    message_start_source_uuid TEXT NOT NULL DEFAULT '',
    message_end_source_uuid   TEXT NOT NULL DEFAULT '',
    content_digest            TEXT NOT NULL DEFAULT '',
    tool_use_id           TEXT NOT NULL DEFAULT '',
    snippet               TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_recall_evidence_entry
    ON recall_evidence(entry_id);
CREATE INDEX IF NOT EXISTS idx_recall_evidence_session
    ON recall_evidence(session_id);

DROP TRIGGER IF EXISTS trg_recall_query_evidence_insert;
DROP TRIGGER IF EXISTS trg_recall_query_evidence_update;
DROP TRIGGER IF EXISTS trg_recall_query_evidence_delete;
CREATE TRIGGER IF NOT EXISTS trg_recall_query_evidence_insert
AFTER INSERT ON recall_evidence BEGIN
    UPDATE recall_query_state SET revision = revision + 1 WHERE singleton = 1;
END;
CREATE TRIGGER IF NOT EXISTS trg_recall_query_evidence_update
AFTER UPDATE ON recall_evidence BEGIN
    UPDATE recall_query_state SET revision = revision + 1 WHERE singleton = 1;
END;
CREATE TRIGGER IF NOT EXISTS trg_recall_query_evidence_delete
AFTER DELETE ON recall_evidence BEGIN
    UPDATE recall_query_state SET revision = revision + 1 WHERE singleton = 1;
END;

-- Append-only demand and exposure snapshots. Exposures deliberately do not
-- reference recall_entries: measurements must survive recall/session deletion
-- and full resync even when an exposed entry no longer exists.
CREATE TABLE IF NOT EXISTS recall_query_events (
    id                   TEXT PRIMARY KEY,
    query_text           TEXT NOT NULL,
    surface              TEXT NOT NULL,
    filters_json         TEXT NOT NULL DEFAULT '{}',
    trusted_only         INTEGER NOT NULL DEFAULT 0,
    score_policy_version TEXT NOT NULL,
    result_count         INTEGER NOT NULL DEFAULT 0,
    packed_count         INTEGER NOT NULL DEFAULT 0,
    top_score            REAL NOT NULL DEFAULT 0,
    miss_reason          TEXT NOT NULL DEFAULT '',
    created_at           TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX IF NOT EXISTS idx_recall_query_events_created
    ON recall_query_events(created_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_recall_query_events_surface
    ON recall_query_events(surface, created_at DESC);

CREATE TABLE IF NOT EXISTS recall_query_exposures (
    query_id TEXT NOT NULL
        REFERENCES recall_query_events(id) ON DELETE CASCADE,
    rank     INTEGER NOT NULL,
    entry_id TEXT NOT NULL,
    score    REAL NOT NULL,
    packed   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (query_id, rank)
);

CREATE INDEX IF NOT EXISTS idx_recall_query_exposures_entry
    ON recall_query_exposures(entry_id);

-- schema batch

-- One extraction generation per distillation configuration: the fingerprint
-- digests everything that changes output (model, segmenter identity, prompt
-- digests, request shape). At most one generation is active at a time;
-- changing configuration creates a new generation rather than mixing corpora.
CREATE TABLE IF NOT EXISTS recall_extract_generations (
    fingerprint TEXT PRIMARY KEY,
    state       TEXT NOT NULL DEFAULT 'building',
    model       TEXT NOT NULL,
    segmenter   TEXT NOT NULL,
    params_json TEXT NOT NULL DEFAULT '{}',
    created_at  TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at  TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- Per-session extraction progress for one generation. unit_cursor counts
-- completed units of the session's deterministic unit list, so a daemon
-- restart resumes mid-session; content_digest detects sessions that grew
-- after extraction so they can be reset and topped up.
CREATE TABLE IF NOT EXISTS recall_extract_progress (
    session_id             TEXT NOT NULL
        REFERENCES sessions(id) ON DELETE CASCADE,
    generation_fingerprint TEXT NOT NULL
        REFERENCES recall_extract_generations(fingerprint) ON DELETE CASCADE,
    unit_cursor    INTEGER NOT NULL DEFAULT 0,
    units_total    INTEGER NOT NULL DEFAULT 0,
    state          TEXT NOT NULL DEFAULT 'pending',
    content_digest TEXT NOT NULL DEFAULT '',
    -- pre-read cutoff of the last coverage claim; advances on insert, digest
    -- reset, and same-digest revisits alike, so it marks the transcript
    -- snapshot the extraction was last verified against
    content_stamped_at TEXT NOT NULL DEFAULT '',
    last_error     TEXT NOT NULL DEFAULT '',
    updated_at     TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (session_id, generation_fingerprint)
);
-- The trailing updated_at bounds failed-retry discovery: without it every
-- failed row of a generation, backoff included, is fetched and filtered on
-- each scheduler pass.
CREATE INDEX IF NOT EXISTS idx_recall_extract_progress_retry
    ON recall_extract_progress(generation_fingerprint, state, updated_at);

-- Pinned messages table
CREATE TABLE IF NOT EXISTS pinned_messages (
    id          INTEGER PRIMARY KEY,
    session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    message_id  INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    ordinal     INTEGER NOT NULL,
    note        TEXT,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    UNIQUE(session_id, message_id)
);

CREATE INDEX IF NOT EXISTS idx_pinned_session
    ON pinned_messages(session_id);
-- idx_pinned_message backs the ON DELETE CASCADE from messages(id).
-- The UNIQUE(session_id, message_id) constraint creates an index
-- ordered (session_id, message_id), which the FK lookup on
-- message_id alone cannot use (leftmost-prefix rule).
CREATE INDEX IF NOT EXISTS idx_pinned_message
    ON pinned_messages(message_id);
CREATE INDEX IF NOT EXISTS idx_pinned_created
    ON pinned_messages(created_at DESC);

-- Starred sessions: persists user star/unstar decisions
CREATE TABLE IF NOT EXISTS starred_sessions (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- Session labels: user- or tool-supplied tags. Like project assignments,
-- rows are keyed by session id without a foreign key so a launcher can
-- label a session before sync imports it, and parser writes never touch
-- them.
CREATE TABLE IF NOT EXISTS session_labels (
    session_id TEXT NOT NULL,
    label      TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (session_id, label)
);

-- Keep number untyped so JSON text and numeric values compare as before.
CREATE TABLE IF NOT EXISTS session_pr_links (
    session_id TEXT NOT NULL,
    host,
    repository,
    number
);
CREATE INDEX IF NOT EXISTS idx_session_pr_links_session ON session_pr_links(session_id);
CREATE INDEX IF NOT EXISTS idx_session_pr_links_repo_number_host ON session_pr_links(repository, number, host);
CREATE INDEX IF NOT EXISTS idx_session_pr_links_number ON session_pr_links(number);

-- Launcher-supplied parent links. Linking passes recompute them from current
-- evidence: a link is the session's parent only while the transcript gives
-- none, no tool-call spawn edge claims the session, and the link's chain
-- does not lead back to the session.
CREATE TABLE IF NOT EXISTS session_external_parents (
    session_id        TEXT PRIMARY KEY,
    parent_session_id TEXT NOT NULL,
    created_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX IF NOT EXISTS idx_session_external_parents_parent
    ON session_external_parents(parent_session_id);

-- Excluded sessions: tracks session IDs that were permanently
-- deleted by the user so the sync engine does not re-import them.
CREATE TABLE IF NOT EXISTS excluded_sessions (
    id         TEXT PRIMARY KEY,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    -- Source file of the deleted session, so another file sharing its id
    -- does not take it over.
    file_path  TEXT,
    include_codex_pages INTEGER NOT NULL DEFAULT 0
);

-- schema batch

-- Local Codex diagnostics can arrive before their rollout. They survive
-- transcript replacement and source log retention, but not permanent deletion.
CREATE TABLE IF NOT EXISTS codex_retry_events (
    session_id  TEXT NOT NULL,
    event_key   TEXT NOT NULL,
    turn_id     TEXT NOT NULL,
    event_at_ns INTEGER NOT NULL,
    retries     INTEGER NOT NULL,
    max_retries INTEGER NOT NULL,
    wait_ns     INTEGER NOT NULL,
    reason      TEXT NOT NULL,
    PRIMARY KEY (session_id, event_key)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_codex_retry_time ON codex_retry_events (event_at_ns DESC);
CREATE INDEX IF NOT EXISTS idx_codex_retry_session_time ON codex_retry_events (session_id, event_at_ns DESC);
CREATE TABLE IF NOT EXISTS codex_retry_cursors (
    source_key TEXT PRIMARY KEY,
    row_id     INTEGER NOT NULL,
    ts         INTEGER NOT NULL,
    ts_nanos   INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS codex_retry_session_excluded AFTER INSERT ON excluded_sessions
BEGIN
    DELETE FROM codex_retry_events WHERE session_id = NEW.id;
END;

-- Skipped files cache: persists skip decisions for files that
-- produced no session (non-interactive, parse errors) so they
-- survive process restarts without re-parsing.
CREATE TABLE IF NOT EXISTS skipped_files (
    file_path  TEXT PRIMARY KEY,
    file_mtime INTEGER NOT NULL
);
-- Source failures cache: source files whose last parse failed for a reason
-- that will not change until the file does. Sync skips them while the recorded
-- identity still matches. missing = 1 records a source that did not exist.
CREATE TABLE IF NOT EXISTS source_failures (
    cache_key   TEXT PRIMARY KEY,
    file_mtime  INTEGER NOT NULL,
    file_size   INTEGER NOT NULL DEFAULT 0,
    fingerprint TEXT NOT NULL DEFAULT '',
    missing     INTEGER NOT NULL DEFAULT 0
);

-- Machine-local watcher proof. This deliberately stays outside the shared
-- session model: remote stores must not authorize source tombstones for paths
-- they did not observe on this machine.
CREATE TABLE IF NOT EXISTS local_session_source_baselines (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    machine    TEXT NOT NULL,
    agent      TEXT NOT NULL,
    file_path  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_local_source_baselines_ownership
    ON local_session_source_baselines(machine, agent, file_path, session_id);

-- Local provenance for archived Claude subagent messages. A missing
-- contributor must not turn a full refresh into a partial replacement.
CREATE TABLE IF NOT EXISTS claude_subagent_sources (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    file_path  TEXT NOT NULL,
    PRIMARY KEY (session_id, file_path)
);

-- Remote skip cache: tracks file mtimes per remote host
-- for remote sync incremental optimization.
CREATE TABLE IF NOT EXISTS remote_skipped_files (
    host       TEXT NOT NULL,
    path       TEXT NOT NULL,
    file_mtime INTEGER NOT NULL,
    PRIMARY KEY (host, path)
);

CREATE TABLE IF NOT EXISTS worktree_project_mappings (
    id               INTEGER PRIMARY KEY,
    machine          TEXT NOT NULL,
    path_prefix      TEXT NOT NULL,
    layout           TEXT NOT NULL DEFAULT 'explicit',
    project          TEXT NOT NULL,
    pattern          TEXT NOT NULL DEFAULT '',
    original_project TEXT NOT NULL DEFAULT '',
    enabled          INTEGER NOT NULL DEFAULT 1,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    UNIQUE(machine, path_prefix)
);

CREATE INDEX IF NOT EXISTS idx_worktree_project_mappings_match
    ON worktree_project_mappings(machine, enabled, path_prefix);

CREATE INDEX IF NOT EXISTS idx_worktree_project_mappings_project
    ON worktree_project_mappings(machine, project);

-- A user-selected project for one session. This is deliberately independent
-- of folder rules: temporary working directories often belong to a real
-- project without being useful future mapping evidence.
CREATE TABLE IF NOT EXISTS session_project_assignments (
    session_id       TEXT PRIMARY KEY,
    project          TEXT NOT NULL,
    original_project TEXT NOT NULL,
    inherited        INTEGER NOT NULL DEFAULT 0,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE TRIGGER IF NOT EXISTS trg_sessions_apply_project_assignment_insert
AFTER INSERT ON sessions
WHEN EXISTS (
    SELECT 1 FROM session_project_assignments WHERE session_id = NEW.id
)
BEGIN
    UPDATE sessions
    SET project = (
        SELECT project FROM session_project_assignments WHERE session_id = NEW.id
    )
    WHERE id = NEW.id;
END;

CREATE TRIGGER IF NOT EXISTS trg_sessions_apply_project_assignment_update
AFTER UPDATE OF project ON sessions
WHEN EXISTS (
    SELECT 1
    FROM session_project_assignments
    WHERE session_id = NEW.id AND project != NEW.project
)
BEGIN
    UPDATE sessions
    SET project = (
        SELECT project FROM session_project_assignments WHERE session_id = NEW.id
    )
    WHERE id = NEW.id;
END;

CREATE TABLE IF NOT EXISTS archive_metadata (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- schema batch

CREATE TABLE IF NOT EXISTS project_identity_observations (
    session_id         TEXT NOT NULL DEFAULT '',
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
    remote_candidate_count INTEGER NOT NULL DEFAULT 0,
    observed_at        TEXT NOT NULL,
    normalized_remote  TEXT NOT NULL DEFAULT '',
    key_source         TEXT NOT NULL DEFAULT '',
    key                TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project, machine, root_path, git_remote)
);

CREATE INDEX IF NOT EXISTS idx_project_identity_observations_project
    ON project_identity_observations(project);

-- Stable automatic names for source-recorded repositories. Parser snapshots
-- retain their original labels; explicit folder/session assignments win.
CREATE TABLE IF NOT EXISTS repository_project_names (
    normalized_remote TEXT PRIMARY KEY,
    project TEXT NOT NULL,
    reason TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS session_project_identity_snapshots (
    session_id         TEXT PRIMARY KEY,
    project            TEXT NOT NULL,
    machine            TEXT NOT NULL,
    root_path          TEXT NOT NULL DEFAULT '',
    git_remote         TEXT NOT NULL DEFAULT '',
    git_remote_name    TEXT NOT NULL DEFAULT '',
    recorded_git_remote TEXT NOT NULL DEFAULT '',
    repository_path    TEXT NOT NULL DEFAULT '',
    worktree_name      TEXT NOT NULL DEFAULT '',
    worktree_root_path TEXT NOT NULL DEFAULT '',
    worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
    checkout_state     TEXT NOT NULL DEFAULT 'unknown',
    git_branch         TEXT NOT NULL DEFAULT '',
    remote_resolution  TEXT NOT NULL DEFAULT 'unknown',
    remote_candidate_count INTEGER NOT NULL DEFAULT 0,
    observed_at        TEXT NOT NULL,
    normalized_remote  TEXT NOT NULL DEFAULT '',
    key_source         TEXT NOT NULL DEFAULT '',
    key                TEXT NOT NULL DEFAULT '',
    path_exact         INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_evidence
    ON session_project_identity_snapshots(
        machine, root_path, git_remote, observed_at DESC, session_id
    );

CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_root_obs
    ON session_project_identity_snapshots(
        machine, root_path, observed_at DESC
    ) WHERE root_path != '';

CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_repo
    ON session_project_identity_snapshots(
        machine, repository_path, observed_at DESC
    ) WHERE repository_path != '';

CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_remote
    ON session_project_identity_snapshots(normalized_remote);

CREATE TABLE IF NOT EXISTS background_migrations (
    name            TEXT PRIMARY KEY,
    state           TEXT NOT NULL,
    total_items     INTEGER NOT NULL DEFAULT 0,
    completed_items INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    started_at      TEXT,
    updated_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    completed_at    TEXT
);

-- Compact publication journals retain the latest change for each identity
-- key. They let mirror pushes publish bounded deltas while preserving
-- tombstones for targets that have been offline.
CREATE TABLE IF NOT EXISTS project_identity_observation_changes (
    project     TEXT NOT NULL,
    machine     TEXT NOT NULL,
    root_path   TEXT NOT NULL DEFAULT '',
    git_remote  TEXT NOT NULL DEFAULT '',
    revision    INTEGER NOT NULL,
    deleted     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project, machine, root_path, git_remote)
);

CREATE INDEX IF NOT EXISTS idx_project_identity_observation_changes_revision
    ON project_identity_observation_changes(revision);

CREATE TABLE IF NOT EXISTS session_project_identity_snapshot_changes (
    session_id  TEXT NOT NULL,
    project     TEXT NOT NULL,
    revision    INTEGER NOT NULL,
    deleted     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (session_id, project)
);

CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshot_changes_revision
    ON session_project_identity_snapshot_changes(revision);

DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_insert;
DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_update;
DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_delete;
DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_insert;
DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_update;
DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_delete;

-- schema batch

CREATE TRIGGER IF NOT EXISTS trg_project_identity_observations_revision_insert
AFTER INSERT ON project_identity_observations BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        NEW.project, NEW.machine, NEW.root_path, NEW.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;

CREATE TRIGGER IF NOT EXISTS trg_project_identity_observations_revision_update
AFTER UPDATE ON project_identity_observations BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        OLD.project, OLD.machine, OLD.root_path, OLD.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        NEW.project, NEW.machine, NEW.root_path, NEW.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;

CREATE TRIGGER IF NOT EXISTS trg_project_identity_observations_revision_delete
AFTER DELETE ON project_identity_observations BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        OLD.project, OLD.machine, OLD.root_path, OLD.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
END;

CREATE TRIGGER IF NOT EXISTS trg_session_project_identity_snapshots_revision_insert
AFTER INSERT ON session_project_identity_snapshots BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        NEW.session_id, NEW.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;

CREATE TRIGGER IF NOT EXISTS trg_session_project_identity_snapshots_revision_update
AFTER UPDATE ON session_project_identity_snapshots BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        OLD.session_id, OLD.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        NEW.session_id, NEW.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;

-- schema batch

CREATE TRIGGER IF NOT EXISTS trg_session_project_identity_snapshots_revision_delete
AFTER DELETE ON session_project_identity_snapshots BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        OLD.session_id, OLD.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
END;

CREATE TRIGGER IF NOT EXISTS trg_sessions_create_project_identity_snapshot
AFTER INSERT ON sessions BEGIN
    INSERT INTO session_project_identity_snapshots (
        session_id, project, machine, root_path, worktree_relationship,
        checkout_state, git_branch, remote_resolution, observed_at
    ) VALUES (
        NEW.id, NEW.project, NEW.machine, NEW.cwd, 'unknown',
        CASE WHEN NEW.git_branch != '' THEN 'branch' ELSE 'unknown' END,
        NEW.git_branch, 'unknown', strftime('%Y-%m-%dT%H:%M:%fZ','now')
    ) ON CONFLICT(session_id) DO NOTHING;
END;

-- sync_marker's index and trigger-maintenance DDL live in
-- syncMarkerSchemaSQL (internal/db/db.go), executed post-migration in
-- migrateColumns rather than here. schema.sql runs unconditionally on every
-- Open() before schemaColumnMigrations adds columns to legacy archives, so a
-- trigger body referencing sync_marker here would fail to create against a
-- pre-migration sessions table that doesn't have the column yet.

-- Latest usage-affecting change per session, including hard deletions.
CREATE TABLE IF NOT EXISTS usage_session_changes (
    session_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_session_changes_revision
    ON usage_session_changes(revision);

-- Session-deletion journal: a compact publication journal recording hard
-- session deletions so mirror pushes can apply bounded tombstone deltas
-- instead of enumerating the whole archive. Unlike sync_marker, this only
-- references columns (sessions.id, sessions.project) that have existed
-- forever, so it is safe to define directly here.
CREATE TABLE IF NOT EXISTS session_deletion_changes (
    session_id TEXT PRIMARY KEY,
    project    TEXT NOT NULL,
    revision   INTEGER NOT NULL,
    deleted    INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_session_deletion_changes_revision
    ON session_deletion_changes(revision);

DROP TRIGGER IF EXISTS trg_sessions_deletion_journal_delete;
CREATE TRIGGER IF NOT EXISTS trg_sessions_deletion_journal_delete
AFTER DELETE ON sessions
BEGIN
    INSERT INTO archive_metadata (key, value)
        VALUES ('session_deletion_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET
        value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_deletion_changes (session_id, project, revision, deleted)
        SELECT OLD.id, OLD.project,
               CAST(value AS INTEGER), 1
        FROM archive_metadata WHERE key = 'session_deletion_publication_revision'
    ON CONFLICT(session_id) DO UPDATE SET
        project = excluded.project, revision = excluded.revision, deleted = 1;
END;

DROP TRIGGER IF EXISTS trg_sessions_deletion_journal_insert;
CREATE TRIGGER IF NOT EXISTS trg_sessions_deletion_journal_insert
AFTER INSERT ON sessions
WHEN EXISTS (SELECT 1 FROM session_deletion_changes WHERE session_id = NEW.id)
BEGIN
    INSERT INTO archive_metadata (key, value)
        VALUES ('session_deletion_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET
        value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_deletion_changes (session_id, project, revision, deleted)
        SELECT NEW.id, NEW.project,
               CAST(value AS INTEGER), 0
        FROM archive_metadata WHERE key = 'session_deletion_publication_revision'
    ON CONFLICT(session_id) DO UPDATE SET
        project = excluded.project, revision = excluded.revision, deleted = 0;
END;

-- Compact publication journal for worktree project mappings, mirroring the
-- project identity publication journal above. It retains the latest change
-- per (machine, path_prefix) key so mirror pushes can publish bounded deltas
-- while preserving tombstones for targets that have been offline.
CREATE TABLE IF NOT EXISTS worktree_project_mapping_changes (
    machine     TEXT NOT NULL,
    path_prefix TEXT NOT NULL,
    revision    INTEGER NOT NULL,
    deleted     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (machine, path_prefix)
);

CREATE INDEX IF NOT EXISTS idx_worktree_project_mapping_changes_revision
    ON worktree_project_mapping_changes(revision);

DROP TRIGGER IF EXISTS trg_worktree_project_mappings_revision_insert;
DROP TRIGGER IF EXISTS trg_worktree_project_mappings_revision_update;
DROP TRIGGER IF EXISTS trg_worktree_project_mappings_revision_delete;

-- schema batch

CREATE TRIGGER IF NOT EXISTS trg_worktree_project_mappings_revision_insert
AFTER INSERT ON worktree_project_mappings
BEGIN
    INSERT INTO archive_metadata (key, value)
    VALUES ('worktree_mapping_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET
        value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO worktree_project_mapping_changes
        (machine, path_prefix, revision, deleted)
    VALUES (NEW.machine, NEW.path_prefix,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'worktree_mapping_publication_revision'), 0)
    ON CONFLICT(machine, path_prefix) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;

CREATE TRIGGER IF NOT EXISTS trg_worktree_project_mappings_revision_update
AFTER UPDATE ON worktree_project_mappings
BEGIN
    INSERT INTO archive_metadata (key, value)
    VALUES ('worktree_mapping_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET
        value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO worktree_project_mapping_changes
        (machine, path_prefix, revision, deleted)
    VALUES (OLD.machine, OLD.path_prefix,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'worktree_mapping_publication_revision'), 1)
    ON CONFLICT(machine, path_prefix) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
    INSERT INTO worktree_project_mapping_changes
        (machine, path_prefix, revision, deleted)
    VALUES (NEW.machine, NEW.path_prefix,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'worktree_mapping_publication_revision'), 0)
    ON CONFLICT(machine, path_prefix) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;

CREATE TRIGGER IF NOT EXISTS trg_worktree_project_mappings_revision_delete
AFTER DELETE ON worktree_project_mappings
BEGIN
    INSERT INTO archive_metadata (key, value)
    VALUES ('worktree_mapping_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET
        value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO worktree_project_mapping_changes
        (machine, path_prefix, revision, deleted)
    VALUES (OLD.machine, OLD.path_prefix,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'worktree_mapping_publication_revision'), 1)
    ON CONFLICT(machine, path_prefix) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
END;

-- PG sync state: stores watermarks for push sync
CREATE TABLE IF NOT EXISTS pg_sync_state (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- Durable child IDs awaiting spawn-edge hierarchy reconciliation. One row per
-- child keeps queue additions O(changed children) instead of rewriting an
-- accumulated JSON value on every source processed by bulk sync.
CREATE TABLE IF NOT EXISTS subagent_parent_repair_queue (
    session_id TEXT PRIMARY KEY
) WITHOUT ROWID;

-- Subset of queued hierarchy repairs whose pre-write spawn edge may have been
-- removed. Only these captured former children are eligible for destructive
-- dangling-parent cleanup; ordinary changed-session seeds are relink-only.
CREATE TABLE IF NOT EXISTS subagent_parent_cleanup_queue (
    session_id TEXT PRIMARY KEY
) WITHOUT ROWID;

-- Model pricing for cost calculation
CREATE TABLE IF NOT EXISTS model_pricing (
    model_pattern    TEXT PRIMARY KEY,
    input_microdollars_per_mtok   INTEGER NOT NULL DEFAULT 0,
    output_microdollars_per_mtok  INTEGER NOT NULL DEFAULT 0,
    cache_creation_microdollars_per_mtok INTEGER NOT NULL DEFAULT 0,
    -- 1-hour-TTL cache-write rate; 0 means none published and 1h writes
    -- bill at cache_creation_microdollars_per_mtok.
    cache_creation_1h_microdollars_per_mtok INTEGER NOT NULL DEFAULT 0,
    cache_read_microdollars_per_mtok     INTEGER NOT NULL DEFAULT 0,
    updated_at       TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE TABLE IF NOT EXISTS model_pricing_bands (
    model_pattern TEXT NOT NULL
        REFERENCES model_pricing(model_pattern) ON DELETE CASCADE,
    above_input_tokens INTEGER NOT NULL,
    input_microdollars_per_mtok INTEGER NOT NULL,
    output_microdollars_per_mtok INTEGER NOT NULL,
    cache_creation_microdollars_per_mtok INTEGER NOT NULL,
    cache_creation_1h_microdollars_per_mtok INTEGER NOT NULL DEFAULT 0,
    cache_read_microdollars_per_mtok INTEGER NOT NULL,
    updated_at TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (model_pattern, above_input_tokens)
);

CREATE TABLE IF NOT EXISTS genai_pricing (
    singleton INTEGER PRIMARY KEY,
    version TEXT NOT NULL,
    source_ref TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL,
    data_json BLOB NOT NULL,
    updated_at TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- Values the price refresh keeps between runs, such as the embedded catalog
-- version and the model patterns OpenRouter supplied.
CREATE TABLE IF NOT EXISTS pricing_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) WITHOUT ROWID;

-- schema batch

-- Git aggregation TTL cache: memoizes `git log --numstat` and
-- `gh pr list` results per (repo, author, window) tuple so
-- repeated `agentsview stats` invocations don't re-shell out.
CREATE TABLE IF NOT EXISTS git_cache (
    cache_key   TEXT PRIMARY KEY,          -- sha256(repo|author|since|until|kind)
    kind        TEXT NOT NULL,             -- 'log' | 'pr'
    payload     TEXT NOT NULL,             -- JSON-encoded result
    computed_at TEXT NOT NULL              -- RFC3339
);

-- Secret findings: persisted detections from internal/secrets.
-- Located by natural coordinates (no row IDs) so findings survive the
-- full-resync orphan copy. Only redacted values are stored.
CREATE TABLE IF NOT EXISTS secret_findings (
    id              INTEGER PRIMARY KEY,
    session_id      TEXT NOT NULL
        REFERENCES sessions(id) ON DELETE CASCADE,
    rule_name       TEXT NOT NULL,
    confidence      TEXT NOT NULL,
    location_kind   TEXT NOT NULL,
    message_ordinal INTEGER NOT NULL,
    call_index      INTEGER,
    event_index     INTEGER,
    match_start     INTEGER NOT NULL,
    match_end       INTEGER NOT NULL,
    match_index     INTEGER NOT NULL,
    redacted_match  TEXT NOT NULL,
    rules_version   TEXT NOT NULL,
    created_at      TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX IF NOT EXISTS idx_secret_findings_session
    ON secret_findings(session_id);
CREATE INDEX IF NOT EXISTS idx_secret_findings_rule
    ON secret_findings(rule_name);

-- Friction findings: per-occurrence detections from internal/friction.
-- Derived from stored messages at sync time and replaced per session.
-- Natural coordinates let findings survive the full-resync orphan copy.
CREATE TABLE IF NOT EXISTS friction_findings (
    id              INTEGER PRIMARY KEY,
    session_id      TEXT NOT NULL
        REFERENCES sessions(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL,
    detector        TEXT NOT NULL,
    message_ordinal INTEGER,
    call_index      INTEGER,
    tool_name       TEXT NOT NULL DEFAULT '',
    label           TEXT NOT NULL DEFAULT '',
    text            TEXT NOT NULL DEFAULT '',
    evidence        TEXT NOT NULL DEFAULT '',
    title           TEXT NOT NULL,
    fingerprint     TEXT NOT NULL,
    error_group_key TEXT,
    occurred_at     TEXT,
    seq             INTEGER NOT NULL,
    rules_version   TEXT NOT NULL,
    created_at      TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX IF NOT EXISTS idx_friction_findings_session
    ON friction_findings(session_id);

CREATE TABLE IF NOT EXISTS diagnostic_events (
    id TEXT PRIMARY KEY,
    source TEXT NOT NULL,
    message TEXT NOT NULL,
    occurred_at TEXT NOT NULL,
    accepted_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_diagnostic_events_occurred ON diagnostic_events (occurred_at);

-- Friction Log review state is built independently by each store.
-- One digest is kept for each completed local date.
CREATE TABLE IF NOT EXISTS friction_digests (
    date             TEXT PRIMARY KEY,
    timezone         TEXT NOT NULL,
    rules_version    TEXT NOT NULL,
    built_at         TEXT NOT NULL,
    revision         INTEGER NOT NULL DEFAULT 1,
    sessions_scanned INTEGER NOT NULL,
    snapshot_json    TEXT NOT NULL,
    summary_json     TEXT NOT NULL,
    markdown         TEXT NOT NULL,
    markdown_sha256  TEXT NOT NULL,
    run_id           TEXT NOT NULL
);

-- A subject enters one digest only, even if the session resumes later.
CREATE TABLE IF NOT EXISTS friction_digest_sessions (
    subject_id   TEXT PRIMARY KEY,
    date         TEXT NOT NULL,
    subject_kind TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_friction_digest_sessions_date
    ON friction_digest_sessions(date);

-- Over-budget sessions skipped by a digest, indexed by subject_id so Trash,
-- Delete, and startup reconciliation find affected digests without scanning
-- friction_digests.snapshot_json.
CREATE TABLE IF NOT EXISTS friction_digest_skipped_sessions (
    subject_id TEXT NOT NULL,
    date       TEXT NOT NULL,
    PRIMARY KEY (subject_id, date)
);

CREATE INDEX IF NOT EXISTS idx_friction_digest_skipped_sessions_date
    ON friction_digest_skipped_sessions(date);

-- Local recurrence per fingerprint across digests.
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
    ON friction_patterns(last_seen_date);
CREATE INDEX IF NOT EXISTS idx_friction_patterns_last_subject
    ON friction_patterns(last_subject_id);

-- The Kata issue filed or linked for a Friction Log pattern. Kata owns the
-- issue's state; this keeps only enough to find and show it, and survives a
-- full resync with the other friction tables.
CREATE TABLE IF NOT EXISTS friction_issue_links (
    fingerprint       TEXT PRIMARY KEY,
    kata_instance_uid TEXT NOT NULL,
    kata_project_uid  TEXT NOT NULL,
    issue_uid         TEXT NOT NULL,
    qualified_id      TEXT NOT NULL,
    web_url           TEXT NOT NULL DEFAULT '',
    source            TEXT NOT NULL,
    linked_at         TEXT NOT NULL
);

-- Why automatic filing has not linked a pattern: a failure to retry, a case
-- a person must settle, or a link a person removed. Linking clears the row.
CREATE TABLE IF NOT EXISTS friction_filing_state (
    fingerprint     TEXT PRIMARY KEY,
    state           TEXT NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    first_failed_at TEXT,
    next_attempt_at TEXT,
    last_error      TEXT NOT NULL DEFAULT '',
    updated_at      TEXT NOT NULL
);

-- schema batch

-- Durable normalized-artifact import claims. Artifact kinds evolve
-- independently, so each claim retains a separate version gate.
CREATE TABLE IF NOT EXISTS artifact_import_queue (
    origin                      TEXT NOT NULL,
    kind                        TEXT NOT NULL,
    name                        TEXT NOT NULL,
    sha256                      TEXT NOT NULL,
    size                        INTEGER NOT NULL,
    required_checkpoint_version INTEGER NOT NULL,
    required_manifest_version   INTEGER NOT NULL,
    required_segment_version    INTEGER NOT NULL,
    attempt_generation          INTEGER NOT NULL DEFAULT 0,
    quarantine_pending          INTEGER NOT NULL DEFAULT 0,
    enqueued_at                 TEXT NOT NULL DEFAULT (
        strftime('%Y-%m-%dT%H:%M:%fZ','now')
    ),
    PRIMARY KEY (origin, kind, name)
);

CREATE INDEX IF NOT EXISTS idx_artifact_import_queue_pending
ON artifact_import_queue (
    required_checkpoint_version,
    required_manifest_version,
    required_segment_version,
    attempt_generation,
    enqueued_at,
    origin,
    kind,
    name
);

CREATE TABLE IF NOT EXISTS artifact_import_attempt_generations (
    singleton  INTEGER PRIMARY KEY,
    generation INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS artifact_peer_checkpoint_heads (
    origin            TEXT PRIMARY KEY,
    sequence          INTEGER NOT NULL,
    checkpoint_sha256 TEXT NOT NULL,
    checkpoint_size   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS artifact_checkpoint_landings (
    origin            TEXT PRIMARY KEY,
    sequence          INTEGER NOT NULL,
    checkpoint_sha256 TEXT NOT NULL,
    checkpoint_size   INTEGER NOT NULL
);

-- Unused; kept because builds up to v0.44 require it for read-only opens.
CREATE TABLE IF NOT EXISTS artifact_checkpoint_landing_sessions (
    origin        TEXT NOT NULL,
    gid           TEXT NOT NULL,
    manifest_hash TEXT NOT NULL,
    PRIMARY KEY (origin, gid),
    FOREIGN KEY (origin) REFERENCES artifact_checkpoint_landings(origin)
        ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS artifact_checkpoint_stages (
    origin            TEXT NOT NULL,
    sequence          INTEGER NOT NULL,
    checkpoint_sha256 TEXT NOT NULL,
    checkpoint_size   INTEGER NOT NULL,
    complete          INTEGER NOT NULL DEFAULT 0,
    session_count     INTEGER NOT NULL DEFAULT 0,
    pending_count     INTEGER NOT NULL DEFAULT 0,
    decoded_count     INTEGER NOT NULL DEFAULT 0,
    decode_offset     INTEGER NOT NULL DEFAULT 0,
    decoder_version   INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY (origin, sequence)
);

CREATE TABLE IF NOT EXISTS artifact_checkpoint_stage_sessions (
    origin             TEXT NOT NULL,
    sequence           INTEGER NOT NULL,
    gid                TEXT NOT NULL,
    manifest_hash      TEXT NOT NULL,
    attempt_generation INTEGER NOT NULL DEFAULT 0,
    satisfied         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (origin, sequence, gid),
    FOREIGN KEY (origin, sequence)
        REFERENCES artifact_checkpoint_stages(origin, sequence)
        ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_artifact_checkpoint_stage_ready
ON artifact_checkpoint_stage_sessions (
    origin, sequence, satisfied, attempt_generation, gid, manifest_hash
);

CREATE TABLE IF NOT EXISTS artifact_imported_sessions (
    origin              TEXT NOT NULL,
    gid                 TEXT NOT NULL,
    manifest_hash       TEXT NOT NULL,
    imported_session_id TEXT NOT NULL,
    imported_at         TEXT NOT NULL DEFAULT (
        strftime('%Y-%m-%dT%H:%M:%fZ','now')
    ),
    PRIMARY KEY (origin, gid)
);

-- Machine-local per-call-occurrence agent content state for incremental
-- summary recomputation: the latest contributing event per agent in first-write
-- order. Provider call IDs are not unique, so the natural stored coordinates
-- (message ordinal, call index) are the authoritative key. A late result
-- update reads only this table (O(distinct agents)) instead of rescanning the
-- call's full event history. Never pushed to replicas.
CREATE TABLE IF NOT EXISTS tool_call_occurrence_agent_state (
    session_id         TEXT NOT NULL,
    message_ordinal    INTEGER NOT NULL,
    call_index         INTEGER NOT NULL,
    agent_id           TEXT NOT NULL,
    first_event_index  INTEGER NOT NULL,
    latest_event_index INTEGER NOT NULL,
    latest_evidence_event_index INTEGER DEFAULT -1,
    PRIMARY KEY (session_id, message_ordinal, call_index, agent_id)
);

-- Machine-local parse checkpoints. SQLite-only, never mirrored to
-- replicas: parsers never run against those read-side stores,
-- and a copy that drops this table degrades to the conservative no-checkpoint
-- behavior (full parse / prefix rescan), never to a wrong resume.
CREATE TABLE IF NOT EXISTS parser_checkpoints (
    session_id         TEXT PRIMARY KEY,
    agent              TEXT NOT NULL,
    file_path          TEXT NOT NULL,
    file_inode         INTEGER NOT NULL,
    file_device        INTEGER NOT NULL,
    file_mtime         INTEGER NOT NULL,
    file_change_time   INTEGER NOT NULL DEFAULT 0,
    offset             INTEGER NOT NULL,
    tail_anchor_digest TEXT NOT NULL,
    hash               TEXT NOT NULL,
    next_ordinal       INTEGER NOT NULL,
    checkpoint_version INTEGER NOT NULL,
    updated_at         TEXT NOT NULL
);

-- schema batch

-- Lazy-loaded checkpoint payload: the provider cursor and the resumable
-- hash state. Kept out of parser_checkpoints so the stat-only freshness
-- gate reads the small metadata row without touching the blobs.
CREATE TABLE IF NOT EXISTS parser_checkpoint_blobs (
    session_id TEXT PRIMARY KEY,
    cursor     BLOB NOT NULL,
    hash_state BLOB
);

-- Compact per-session signal/secret maintenance state. SQLite-only: the
-- state is machine-local sync bookkeeping and is never mirrored to
-- replicas. The state row carries a verification token
-- (transcript revision + signal version); a row whose token disagrees with
-- the stored session must never be folded into an incremental delta.
CREATE TABLE IF NOT EXISTS session_signal_state (
    session_id          TEXT PRIMARY KEY,
    state               BLOB NOT NULL,
    transcript_revision TEXT NOT NULL,
    signal_version      INTEGER NOT NULL,
    updated_at          TEXT NOT NULL
);

-- SQLite-only derived counts; these rows are never mirrored.
CREATE TABLE IF NOT EXISTS session_frustration_markers (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    transcript_key TEXT NOT NULL,
    marker_version INTEGER NOT NULL,
    count INTEGER NOT NULL
);

-- SQLite-only parser-proven conversation projection and compact latest changes.
-- Text lives in messages and is read back by ordinal; body is retired and
-- stays NULL. Removed rows retain metadata, not old text.
CREATE TABLE IF NOT EXISTS conversation_messages (
    session_id TEXT NOT NULL, message_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL, role TEXT NOT NULL, timestamp TEXT NOT NULL DEFAULT '',
    source_id TEXT NOT NULL DEFAULT '', body TEXT, digest TEXT NOT NULL DEFAULT '',
    text_bytes INTEGER NOT NULL DEFAULT 0,
    visible_digest TEXT NOT NULL DEFAULT '',
    visible_text_bytes INTEGER NOT NULL DEFAULT 0,
    visible_gap TEXT NOT NULL DEFAULT 'visible_text_unavailable', gap TEXT NOT NULL DEFAULT '',
    deleted INTEGER NOT NULL DEFAULT 0, removed INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(session_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_conversation_messages_revision ON conversation_messages(revision);
CREATE INDEX IF NOT EXISTS idx_conversation_messages_source ON conversation_messages(session_id, source_id);
CREATE INDEX IF NOT EXISTS idx_conversation_messages_ordinal
    ON conversation_messages(session_id, ordinal) WHERE removed = 0;
CREATE TABLE IF NOT EXISTS conversation_session_changes (
    session_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL,
    deleted INTEGER NOT NULL DEFAULT 0,
    gap TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_conversation_session_changes_revision ON conversation_session_changes(revision);
-- The tool revision at which each session's tool calls last changed.
-- The summary itself is computed from tool_calls when it is exported.
CREATE TABLE IF NOT EXISTS conversation_tool_changes (
    session_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_conversation_tool_changes_revision ON conversation_tool_changes(revision);

-- Durable local raw archive identity, inventory and accepted generations.
CREATE TABLE IF NOT EXISTS raw_archive_roots (
    id TEXT PRIMARY KEY, device_id TEXT NOT NULL, machine TEXT NOT NULL,
    provider TEXT NOT NULL, original_path TEXT NOT NULL, configured_root_id TEXT NOT NULL,
    UNIQUE(device_id,provider,configured_root_id)
);
CREATE TABLE IF NOT EXISTS raw_archive_files (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    root_id TEXT NOT NULL REFERENCES raw_archive_roots(id), path TEXT NOT NULL,
    sha256 TEXT NOT NULL, size INTEGER NOT NULL, mod_time_ns INTEGER NOT NULL,
    covered INTEGER NOT NULL DEFAULT 0,
    UNIQUE(root_id,path,sha256)
);
CREATE TABLE IF NOT EXISTS raw_archive_sources (
    manifest_id TEXT PRIMARY KEY, root_id TEXT NOT NULL REFERENCES raw_archive_roots(id),
    source_key TEXT NOT NULL, original_path TEXT NOT NULL, canonical_json BLOB NOT NULL,
    parse_error TEXT NOT NULL DEFAULT '', processing_version TEXT NOT NULL DEFAULT '',
    UNIQUE(root_id,source_key)
);

-- Source deletion policy is frozen with the first imported capture. These
-- records and mappings survive a projection rebuild independently of sessions.
CREATE TABLE IF NOT EXISTS raw_archive_devices (
    device_id TEXT PRIMARY KEY, suppressions BLOB NOT NULL
);
-- Other spellings of a root's original path, verified at capture time, that
-- seeded sessions may store for the same transcripts.
CREATE TABLE IF NOT EXISTS raw_archive_root_aliases (
    root_id TEXT NOT NULL REFERENCES raw_archive_roots(id), alias TEXT NOT NULL,
    PRIMARY KEY(root_id,alias)
);
CREATE TABLE IF NOT EXISTS raw_archive_sessions (
    device_id TEXT NOT NULL, provider TEXT NOT NULL, parser_id TEXT NOT NULL,
    session_id TEXT NOT NULL UNIQUE,
    root_id TEXT NOT NULL REFERENCES raw_archive_roots(id), source_key TEXT NOT NULL,
    PRIMARY KEY(device_id,provider,parser_id)
);

-- Attached history remains in an external archive. These rows own the local
-- projection independently of disposable source indexes and mount paths.
CREATE TABLE IF NOT EXISTS archive_attachments (
    repository_id TEXT NOT NULL, snapshot_id TEXT NOT NULL, archive_id TEXT NOT NULL,
    target TEXT NOT NULL DEFAULT '', pending_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(repository_id,snapshot_id)
);

-- schema batch

CREATE TABLE IF NOT EXISTS archive_source_bindings (
    archive_id TEXT NOT NULL, device_id TEXT NOT NULL, root_id TEXT NOT NULL,
    source_key TEXT NOT NULL, manifest_id TEXT NOT NULL,
    PRIMARY KEY(archive_id,device_id,root_id,source_key)
);
CREATE TABLE IF NOT EXISTS archive_attachment_sources (
    repository_id TEXT NOT NULL, snapshot_id TEXT NOT NULL,
    archive_id TEXT NOT NULL, device_id TEXT NOT NULL, root_id TEXT NOT NULL, source_key TEXT NOT NULL,
    target TEXT NOT NULL, completed_target TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(repository_id,snapshot_id,archive_id,device_id,root_id,source_key),
    FOREIGN KEY(repository_id,snapshot_id) REFERENCES archive_attachments(repository_id,snapshot_id),
    FOREIGN KEY(archive_id,device_id,root_id,source_key) REFERENCES archive_source_bindings(archive_id,device_id,root_id,source_key)
);
CREATE INDEX IF NOT EXISTS idx_archive_attachment_pending
    ON archive_attachment_sources(repository_id,snapshot_id,root_id,source_key)
    WHERE completed_target != target;

CREATE TABLE IF NOT EXISTS archive_session_provenance (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    archive_id TEXT NOT NULL, device_id TEXT NOT NULL, root_id TEXT NOT NULL, source_key TEXT NOT NULL,
    manifest_id TEXT NOT NULL, native_session_id TEXT NOT NULL,
    FOREIGN KEY(archive_id,device_id,root_id,source_key) REFERENCES archive_source_bindings(archive_id,device_id,root_id,source_key)
);
CREATE INDEX IF NOT EXISTS idx_archive_session_source
    ON archive_session_provenance(archive_id,device_id,root_id,source_key);

-- Transcript evidence survives permanent session deletion.
CREATE TABLE IF NOT EXISTS commit_links (
    session_id TEXT NOT NULL,
    sha TEXT NOT NULL,
    branch TEXT NOT NULL,
    subject TEXT NOT NULL,
    repository TEXT NOT NULL,
    message_ordinal INTEGER NOT NULL,
    call_index INTEGER NOT NULL,
    tool_use_id TEXT NOT NULL,
    committed_at TEXT NOT NULL,
    project TEXT NOT NULL,
    PRIMARY KEY (session_id, sha)
);
CREATE INDEX IF NOT EXISTS idx_commit_links_sha ON commit_links(sha);

-- Capture moves since the last transcript write before losing the session row.
CREATE TRIGGER IF NOT EXISTS trg_commit_links_deletion_project
BEFORE DELETE ON sessions
BEGIN
    UPDATE commit_links SET project=OLD.project WHERE session_id=OLD.id;
END;

-- Git trailer evidence survives transcript rewrites and checkout removal.
CREATE TABLE IF NOT EXISTS commit_trailers (
    session_id TEXT NOT NULL,
    sha TEXT NOT NULL,
    branch TEXT NOT NULL,
    subject TEXT NOT NULL,
    repository TEXT NOT NULL,
    origin TEXT NOT NULL DEFAULT '',
    committed_at TEXT NOT NULL,
    project TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (session_id, sha)
);
CREATE INDEX IF NOT EXISTS idx_commit_trailers_sha ON commit_trailers(sha);

-- Local replay evidence commits with fork messages and survives archive rebuilds.
CREATE TABLE IF NOT EXISTS codex_fork_state (
 session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 state_json TEXT NOT NULL
);

-- The Codex cloud account key of a chat imported from another computer's
-- artifacts. Import clears the source path, which names the key for chats
-- fetched on this computer, so reporting exports read it here instead.
CREATE TABLE IF NOT EXISTS codex_cloud_accounts (
 session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 account_key TEXT NOT NULL
);

-- OCR text is shared by all occurrences of the same image and processor.
CREATE TABLE IF NOT EXISTS image_text_cache (
    id INTEGER PRIMARY KEY,
    image_hash TEXT NOT NULL,
    processor TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    revision TEXT NOT NULL,
    text TEXT NOT NULL DEFAULT '',
    succeeded INTEGER NOT NULL DEFAULT 0,
    failures INTEGER NOT NULL DEFAULT 0,
    retry_at TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    UNIQUE (image_hash, processor)
);

CREATE TABLE IF NOT EXISTS image_text_occurrences (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    -- Source rows can be replaced before the session refreshes this projection.
    call_id INTEGER,
    event_id INTEGER,
    message_id INTEGER,
    image_index INTEGER NOT NULL,
    image_hash TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_image_text_occurrences_call ON image_text_occurrences(call_id, image_index) WHERE call_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_image_text_occurrences_event ON image_text_occurrences(event_id, image_index) WHERE event_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_image_text_occurrences_session ON image_text_occurrences(session_id);
CREATE INDEX IF NOT EXISTS idx_image_text_occurrences_hash ON image_text_occurrences(image_hash);

CREATE TRIGGER IF NOT EXISTS image_text_session_delete BEFORE DELETE ON sessions BEGIN
    DELETE FROM image_text_cache WHERE image_hash IN (SELECT image_hash FROM image_text_occurrences WHERE session_id=old.id)
    AND NOT EXISTS (SELECT 1 FROM image_text_occurrences o WHERE o.image_hash=image_text_cache.image_hash AND o.session_id<>old.id);
END;

CREATE TABLE IF NOT EXISTS branch_pushes (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    repo TEXT NOT NULL,
    branch TEXT NOT NULL,
    call_at TEXT NOT NULL,
    pr_links TEXT,
    attempted_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (session_id, repo, branch, call_at)
);
CREATE INDEX IF NOT EXISTS idx_branch_pushes_pending ON branch_pushes(repo, branch) WHERE pr_links IS NULL;
